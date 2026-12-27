"""One-shot verifier for an evacuated, offline workspace-only realm."""
from contextlib import closing
import datetime as dt
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import sqlite3
import ssl
import sys

if __name__ == "__main__":
    if not sys.flags.isolated or sys.platform != "linux" or not sys.flags.dont_write_bytecode:
        sys.exit("Use isolated Linux Python with -IB.")
    source = Path(__file__).resolve().parent
    sys.path[:0] = [str(source), str(source.parent)]

import worker
import worker_runtime as runtime
from workspace_driver import private_store

HOST = "openshell-pool.octogee-openshell-test.svc"
PORT = 9443
ROLE = Path("/run/openshell-verifier")


def unique(pairs):
    result = dict(pairs)
    worker.require(len(result) == len(pairs))
    return result


def client(pin):
    worker.require(re.fullmatch("[0-9a-f]{64}", pin))
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    context.hostname_checks_common_name = False
    context.load_verify_locations(cafile=ROLE / "ca.crt")
    context.load_cert_chain(ROLE / "tls.crt", ROLE / "tls.key", password=b"")

    def post(path, value):
        with closing(http.client.HTTPSConnection(HOST, PORT, timeout=10, context=context)) as conn:
            conn.connect()
            worker.require(hashlib.sha256(conn.sock.getpeercert(binary_form=True)).hexdigest() == pin)
            conn.request("POST", path, json.dumps(value).encode(), {"Content-Type": "application/json"})
            with conn.getresponse() as reply:
                worker.require(reply.status == 200 and reply.headers.get_content_type() == "application/json")
                raw = reply.read(65537)
                worker.require(len(raw) <= 65536)
                return json.loads(raw, object_pairs_hook=unique)
    return post


def audit_store(database, marker, absent):
    # No partial CLI lists. Accept only the two permanent memberless objects
    # and the local SQLite store on a workspace-only disk. Never repair it.
    def check_files():
        info, sidecars = private_store(database)
        worker.require("-journal" not in sidecars)
        worker.require(info.st_dev == database.parent.stat().st_dev)
        files = {database.name} | {database.name + ext for ext in sidecars}
        worker.require(set(os.listdir(database.parent)) == files)
        return info.st_dev, info.st_ino

    identity = check_files()
    name, identifier = marker
    worker.require(runtime.initial_marker(database, name) == (identifier, identity))
    with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=0.25)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        worker.require(db.execute("PRAGMA integrity_check(1)").fetchone() == ("ok",))
        # Even the two permanent rows must not claim the placement's
        # provider ID. Unconfirmed removals only have a workspace name.
        worker.require(db.execute("SELECT 1 FROM objects WHERE name=? OR id=? LIMIT 1", absent).fetchone() is None)
    worker.require(check_files() == identity)
    return identity


def verify(disk, marker, placement, post, *, epoch, generation, removed_at):
    worker.validate_sentinel(*marker)
    worker.require(re.fullmatch("[A-Za-z0-9][A-Za-z0-9_.-]{0,127}", placement))
    worker.require(type(epoch) is int and 0 < epoch < 2**64)
    worker.require(type(generation) is int and 0 <= generation < 2**63)
    worker.require(isinstance(removed_at, str) and removed_at)
    entry = "realm-" + marker[1]
    state = worker.STATE / "data"
    database = state / entry / "gateway.db"
    with worker.directory(state) as data:
        fcntl.flock(data, fcntl.LOCK_EX | fcntl.LOCK_NB)
        worker.require(runtime.binding(data) == disk and os.listdir(data) == [entry])
        with runtime.realm_directory(data, entry) as child:
            fcntl.flock(child, fcntl.LOCK_EX | fcntl.LOCK_NB)
            request = {"placementId": placement}
            status = post("/v1/inspect", request)
            p = status["placement"]
            worker.require(p["workerId"] == disk["worker"] and p["realm"] == disk["realm"])
            # Independent pins survive a lost response followed by another
            # removal that fences the placement and clears its old receipt.
            worker.require(p["placementId"] == placement and status.get("removedAt") == removed_at)
            worker.require(type(p["epoch"]) is int and p["epoch"] == epoch)
            current = p.get("removalGeneration", 0)
            worker.require(type(current) is int and current == generation)
            workspace = "ocw-" + hashlib.sha256(p["agentId"].encode()).hexdigest()[:15]
            worker.require(p["workspaceName"] == workspace)
            binding = {key: p[key] for key in ("placementId", "epoch", "workerId", "realm", "workspaceName")}
            provider = p.get("workspaceId", "")
            worker.require(provider == "" and not p.get("confirmedAt")
                           or re.fullmatch("[A-Za-z0-9][A-Za-z0-9_.-]{0,127}", provider))
            binding.update(workspaceId=provider, removalGeneration=generation)
            absent = (workspace, provider)
            # Bind a retry to this exact disk, removal and generation, even
            # after the previous response was lost.
            scope = json.dumps([disk, marker, status["removedAt"], binding], sort_keys=True).encode()
            identifier = "maintenance-" + hashlib.sha256(scope).hexdigest()
            retry = p["phase"] == "verified"
            if retry:
                worker.require(p["receipt"]["id"] == identifier)
            else:
                worker.require(p["phase"] == "fenced" and not p.get("receipt"))
            identity = audit_store(database, marker, absent)
            worker.require(post("/v1/inspect", request) == status)
            worker.require(runtime.binding(data) == disk and os.listdir(data) == [entry])
            runtime.check_realm(data, child, entry)
            worker.require(audit_store(database, marker, absent) == identity)
            now = dt.datetime.now(dt.timezone.utc)
            worker.require(dt.datetime.fromisoformat(status["removedAt"]) <= now)
            expected = binding | dict(id=identifier, adminScope=True, complete=True, absent=True, quiesced=True)
            accepted = p if retry else post("/v1/verify", expected | dict(verifiedAt=now.isoformat()))["placement"]
            receipt = accepted["receipt"]
            worker.require(accepted == p | dict(phase="verified", receipt=receipt))
            # The Go API omits an empty workspace ID and generation zero.
            normalized = dict(workspaceId="", removalGeneration=0) | receipt
            verified_at = dt.datetime.fromisoformat(normalized.pop("verifiedAt"))
            worker.require(normalized == expected and dt.datetime.fromisoformat(removed_at) <= verified_at <= now)
            worker.require(retry or verified_at == now)
            # An earlier receipt can be superseded during either the audit
            # or delivery. Report only the state at this final inspection.
            worker.require(post("/v1/inspect", request) == status | dict(placement=accepted))
            return identifier


def main():
    worker.require(os.getuid() == os.geteuid() == worker.UID and os.getgid() == os.getegid() == worker.UID)
    cfg = json.loads((ROLE / "binding.json").read_bytes(), object_pairs_hook=unique)
    disk = cfg["disk"]
    worker.identity(disk["project"], disk["worker"], disk["realm"])
    worker.require(set(disk) == {"project", "worker", "realm", "stateUUID", "stateDiskID"})
    marker = (cfg["sentinelName"], cfg["sentinelId"])
    _, placement, epoch, generation, removed_at = sys.argv
    worker.require(re.fullmatch("[1-9][0-9]{0,19}", epoch))
    worker.require(re.fullmatch("0|[1-9][0-9]{0,18}", generation))
    print(verify(disk, marker, placement, client(cfg["serverSHA256"]),
                 epoch=int(epoch), generation=int(generation), removed_at=removed_at))


if __name__ == "__main__":
    os.umask(0o077)
    try:
        main()
    except Exception:
        sys.exit("Offline verification failed or delivery uncertain. Keep the realm fenced.")
