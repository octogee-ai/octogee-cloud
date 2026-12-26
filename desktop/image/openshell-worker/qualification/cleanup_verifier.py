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
from worker import require
import worker_runtime as runtime
from workspace_driver import private_store

HOST = "openshell-pool.octogee-openshell-test.svc"
PORT = 9443
ROLE = Path("/run/openshell-verifier")


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def client(pin):
    require(re.fullmatch("[0-9a-f]{64}", pin))
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    context.hostname_checks_common_name = False
    context.load_verify_locations(cafile=ROLE / "ca.crt")
    context.load_cert_chain(ROLE / "tls.crt", ROLE / "tls.key", password=b"")

    def post(path, value):
        with closing(http.client.HTTPSConnection(HOST, PORT, timeout=10, context=context)) as conn:
            conn.connect()
            require(hashlib.sha256(conn.sock.getpeercert(binary_form=True)).hexdigest() == pin)
            conn.request("POST", path, json.dumps(value).encode(), {"Content-Type": "application/json"})
            with conn.getresponse() as reply:
                require(reply.status == 200 and reply.headers.get_content_type() == "application/json")
                raw = reply.read(65537)
                require(len(raw) <= 65536)
                return json.loads(raw, object_pairs_hook=unique)
    return post


def audit_store(database, marker):
    # No partial CLI lists. Accept only the two permanent memberless objects
    # and the local SQLite store on a workspace-only disk. Never repair it.
    def check_files():
        info, sidecars = private_store(database)
        require("-journal" not in sidecars)
        require(info.st_dev == database.parent.stat().st_dev)
        files = {database.name} | {database.name + ext for ext in sidecars}
        require(set(os.listdir(database.parent)) == files)
        return info.st_dev, info.st_ino

    identity = check_files()
    name, identifier = marker
    require(runtime.initial_marker(database, name) == (identifier, identity))
    with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=0.25)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        db.execute("PRAGMA query_only=ON")
        require(db.execute("PRAGMA integrity_check(1)").fetchone() == ("ok",))
    require(check_files() == identity)
    return identity


def verify(disk, marker, placement, post):
    worker.validate_sentinel(*marker)
    require(re.fullmatch("[A-Za-z0-9][A-Za-z0-9_.-]{0,62}", placement))
    entry = "realm-" + marker[1]
    state = worker.STATE / "data"
    database = state / entry / "gateway.db"
    with worker.directory(state) as data:
        fcntl.flock(data, fcntl.LOCK_EX | fcntl.LOCK_NB)
        require(runtime.binding(data) == disk and os.listdir(data) == [entry])
        with runtime.realm_directory(data, entry) as child:
            fcntl.flock(child, fcntl.LOCK_EX | fcntl.LOCK_NB)
            request = {"placementId": placement}
            status = post("/v1/inspect", request)
            p = status["placement"]
            require(p["workerId"] == disk["worker"] and p["realm"] == disk["realm"])
            require(p["placementId"] == placement and p["epoch"] > 0 and status.get("removedAt"))
            workspace = "ocw-" + hashlib.sha256(p["agentId"].encode()).hexdigest()[:15]
            require(p["workspaceName"] == workspace)
            binding = {key: p[key] for key in ("placementId", "epoch", "workerId", "realm", "workspaceName")}
            binding.update(workspaceId=p.get("workspaceId", ""), removalGeneration=p.get("removalGeneration", 0))
            # Bind a retry to this exact disk, removal and generation, even
            # after the previous response was lost.
            scope = json.dumps([disk, marker, status["removedAt"], binding], sort_keys=True).encode()
            identifier = "maintenance-" + hashlib.sha256(scope).hexdigest()
            if p["phase"] == "verified":
                receipt = p["receipt"]
                require(receipt["id"] == identifier)
                return identifier
            require(p["phase"] == "fenced" and not p.get("receipt"))
            identity = audit_store(database, marker)
            require(post("/v1/inspect", request) == status)
            require(runtime.binding(data) == disk and os.listdir(data) == [entry])
            runtime.check_realm(data, child, entry)
            require(audit_store(database, marker) == identity)
            now = dt.datetime.now(dt.timezone.utc)
            require(dt.datetime.fromisoformat(status["removedAt"]) <= now)
            proof = binding | dict(id=identifier, verifiedAt=now.isoformat(), adminScope=True,
                                   complete=True, absent=True, quiesced=True)
            accepted = post("/v1/verify", proof)["placement"]
            require(accepted["phase"] == "verified" and accepted["receipt"]["id"] == identifier
                    and accepted["placementId"] == placement and accepted["epoch"] == p["epoch"])
            return identifier


def main():
    require(os.getuid() == os.geteuid() == worker.UID and os.getgid() == os.getegid() == worker.UID)
    cfg = json.loads((ROLE / "binding.json").read_bytes(), object_pairs_hook=unique)
    disk = cfg["disk"]
    worker.identity(disk["project"], disk["worker"], disk["realm"])
    require(set(disk) == {"project", "worker", "realm", "stateUUID", "stateDiskID"})
    marker = (cfg["sentinelName"], cfg["sentinelId"])
    _, placement = sys.argv
    print(verify(disk, marker, placement, client(cfg["serverSHA256"])))


if __name__ == "__main__":
    os.umask(0o077)
    try:
        main()
    except Exception:
        sys.exit("Offline verification failed or delivery uncertain. Keep the realm fenced.")
