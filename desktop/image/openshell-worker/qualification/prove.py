"""Run the actual controller and pinned CLI through a loopback mTLS worker."""

from contextlib import closing, contextmanager
import errno
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import sqlite3
import subprocess
from lifetime import lease
import tempfile
import time
import unittest

import grpc
from cryptography import x509
from cryptography.hazmat.primitives import hashes

import workspace_runtime as worker
from workspace_runtime import api

ADDRESS = "127.0.0.1:36547"
GUARD = ("127.0.0.1", 36545)


@contextmanager
def proof_guard():
    # Never raise from a signal handler during Popen, cleanup registration
    # or reaping. Exit at safe points and keep the guard through shutdown.
    interrupted = None

    def stop(signum, frame):
        nonlocal interrupted
        interrupted = signum

    def check():
        if interrupted is not None:
            raise SystemExit(128 + interrupted)

    previous = {sig: signal.signal(sig, stop) for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP)}
    try:
        # Serialize both gateway stages, including the restart gap. No listen,
        # address reuse, filesystem race or persistent lock after owner exit.
        with socket.socket() as guard:
            deadline = time.monotonic() + 300
            while True:
                check()
                try:
                    guard.bind(GUARD)
                    break
                except OSError as exc:
                    if exc.errno != errno.EADDRINUSE or time.monotonic() >= deadline:
                        raise
                    time.sleep(0.1)
            yield check
            check()
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)


def group_running(pgid):
    # A zombie cannot issue requests, but Unix still reserves its group ID.
    # Read only group IDs and status flags, never arguments or environment.
    rows = subprocess.check_output(["/bin/ps", "-axo", "pgid=,stat="], timeout=3)
    return any(
        int(group) == pgid and not state.startswith(b"Z")
        for group, state in (row.split() for row in rows.splitlines())
    )


def stop_controller(proc):
    deadline = time.monotonic() + 5
    # The session leader is still our unreaped child. Keep its ID reserved
    # through the last group signal and until all descendants have stopped.
    try:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except (PermissionError, ProcessLookupError):
            # Darwin returns EPERM for a group containing only a zombie.
            if group_running(proc.pid):
                raise
        while group_running(proc.pid):
            if time.monotonic() >= deadline:
                raise TimeoutError("controller group survived shutdown")
            time.sleep(0.02)
    finally:
        try:
            proc.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired as exc:
            raise TimeoutError("controller survived shutdown") from exc


def run_controller(root, stage, check, inherited=()):
    check()
    proc = subprocess.Popen([root / "cycle", stage], start_new_session=True, pass_fds=inherited)
    try:
        deadline = time.monotonic() + 90
        # poll() and wait() reap the leader and can release its numeric ID.
        while os.waitid(os.P_PID, proc.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is None:
            check()
            if time.monotonic() >= deadline:
                raise subprocess.TimeoutExpired(proc.args, 90)
            time.sleep(0.1)
    finally:
        stop_controller(proc)
    if proc.returncode:
        raise subprocess.CalledProcessError(proc.returncode, proc.args)


def records(database):
    worker.verify_inventory(database)
    with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=0.25)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        return db.execute("SELECT * FROM objects ORDER BY id").fetchall()


class Qualification(unittest.TestCase):
    def test_lifecycle(self):
        with proof_guard() as check, lease("lifetime.lock") as inherited:
            self.lifecycle(check, inherited)

    def lifecycle(self, check, inherited):
        root = Path.cwd()
        binary = root / "openshell-gateway"
        state = root / "state"
        state.mkdir()
        server = root / "server"
        client = root / "client"
        for folder in (server, client):
            check()
            subprocess.run(
                [binary, "generate-certs", "--output-dir", folder, "--server-san", "127.0.0.1"],
                check=True,
                timeout=15,
                env={"HOME": str(root)},
                pass_fds=inherited,
                stdout=subprocess.DEVNULL,
            )
        xdg = root / "xdg/openshell/gateways/openshell/mtls"
        shutil.copytree(client / "client", xdg)
        shutil.copyfile(server / "ca.crt", xdg / "ca.crt")
        leaf = x509.load_pem_x509_certificate((xdg / "tls.crt").read_bytes())
        bundle = dict(
            serverKey=(server / "server/tls.key").read_text(),
            serverCert=(server / "server/tls.crt").read_text(),
            clientCA=(client / "ca.crt").read_text(),
            controllerSHA256=leaf.fingerprint(hashes.SHA256()).hex(),
        )
        creds = grpc.ssl_channel_credentials(
            (xdg / "ca.crt").read_bytes(),
            (xdg / "tls.key").read_bytes(),
            (xdg / "tls.crt").read_bytes(),
        )
        for stage in ("keep", "release"):
            check()
            private = tempfile.mkdtemp(dir=root)  # Removed by the shell only after every child exits.
            with worker.gateway(
                binary, Path(private), state, "alpha", provision=(stage == "keep"), check=check, inherited=inherited
            ) as (channel, proc, identity):
                check()
                if stage == "keep":
                    startup = identity
                    # Provision the memberless sentinel once via private bootstrap.
                    create = channel.unary_unary(
                        worker.PREFIX + "CreateWorkspace",
                        response_deserializer=api.CreateWorkspaceResponse.FromString,
                    )
                    marker = create(
                        api.CreateWorkspaceRequest(name="inventory-marker").SerializeToString(), timeout=5
                    ).workspace.metadata.id
                    self.assertTrue(marker)
                    baseline = records(state / "gateway.db")
                    (root / "marker").write_text(json.dumps({"id": marker}))
                    wrong = bundle | {"controllerSHA256": "0" * 64}
                    listener = worker.expose(ADDRESS, wrong, channel, state / "gateway.db", startup)
                    try:
                        self.denied(creds, "GetCurrentUser", grpc.StatusCode.PERMISSION_DENIED)
                    finally:
                        listener.stop(0).wait()
                else:
                    # Compare persisted IDs, payloads and grants before any repair.
                    self.assertTrue(records(state / "gateway.db") == active, "restart changed the active inventory")
                self.assertEqual(identity, startup)
                listener = worker.expose(ADDRESS, bundle, channel, state / "gateway.db", startup)
                try:
                    self.denied(creds, "CreateSandbox", grpc.StatusCode.UNIMPLEMENTED)
                    self.denied(creds, "CreateWorkspace", grpc.StatusCode.PERMISSION_DENIED)
                    run_controller(root, stage, check, inherited)
                    self.assertIsNone(proc.poll())
                    if stage == "keep":
                        active = records(state / "gateway.db")
                        self.assertEqual(len(active), len(baseline) + 2)
                finally:
                    listener.stop(0).wait()
        self.assertEqual(worker.verify_inventory(state / "gateway.db"), startup)
        self.assertTrue(records(state / "gateway.db") == baseline, "persisted workspace inventory diverged")

    def denied(self, creds, method, code):
        with grpc.secure_channel(ADDRESS, creds) as channel:
            with self.assertRaises(grpc.RpcError) as failure:
                channel.unary_unary(worker.PREFIX + method)(b"", timeout=5)
            self.assertEqual(failure.exception.code(), code)


if __name__ == "__main__":
    unittest.main()
