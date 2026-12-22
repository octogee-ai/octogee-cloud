"""Host-local proof coordination and persistent cleanup checks."""

from contextlib import closing
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

import prove
from test_workspace_driver import SCHEMA


def active_proof(root, port):
    # Real children and ExitStack, with RPC setup stubbed out. Neither helper
    # contacts a gateway. Keep the state in place until both have been reaped.
    worker = prove.worker
    prove.GUARD = ("127.0.0.1", port)
    channel = mock.Mock()
    identity = channel.unary_unary.return_value.return_value
    identity.subject = "openshell-pool-alpha"
    identity.roles = ["operator"]
    identity.identity_provider = "mtls"
    (root / "waiting").touch()
    with prove.proof_guard() as check:
        with (
            mock.patch.object(worker, "start_driver"),
            mock.patch.object(worker, "local_credentials"),
            mock.patch.object(worker, "verify_inventory"),
            mock.patch.object(worker.grpc, "secure_channel", return_value=channel),
            mock.patch.object(worker.grpc, "channel_ready_future"),
            tempfile.TemporaryDirectory(dir=root) as private,
        ):
            try:
                with worker.gateway(root / "gateway", Path(private), root, "alpha"):
                    prove.run_controller(root, "keep", check)
            finally:
                for child in ("cycle", "gateway"):
                    pid = int((root / (child + ".pid")).read_text())
                    try:
                        os.kill(pid, 0)
                    except ProcessLookupError:
                        continue
                    raise AssertionError(f"{child} survived shutdown")
                (root / "reaped").touch()


class Proof(unittest.TestCase):
    def test_termination_reaps_children_before_next_proof(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]

        def launch():
            root = Path(self.enterContext(tempfile.TemporaryDirectory()))
            for name in ("gateway", "cycle"):
                binary = root / name
                binary.write_text(
                    '#!/bin/sh\n[ "$1" = generate-certs ] && exit 0\n'
                    'echo $$ > "$0.pid"\nexec /bin/sleep 20\n'
                )
                binary.chmod(0o700)
            proc = subprocess.Popen(
                [
                    sys.executable,
                    "-B",
                    "-c",
                    "from test_qualification import *; active_proof(Path(sys.argv[1]), int(sys.argv[2]))",
                    root,
                    str(port),
                ],
                cwd=Path(__file__).parent,
                stderr=subprocess.PIPE,
                text=True,
            )
            self.addCleanup(proc.stderr.close)
            self.addCleanup(prove.worker.stop_gateway, proc)
            return root, proc

        def wait_for(root, proc, *files):
            deadline = time.monotonic() + 5
            while not all((root / name).exists() for name in files):
                if proc.poll() is not None:
                    self.fail(proc.stderr.read())
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.02)

        first, one = launch()
        wait_for(first, one, "cycle.pid", "gateway.pid")
        second, two = launch()
        wait_for(second, two, "waiting")
        with self.assertRaises(subprocess.TimeoutExpired):
            two.wait(timeout=0.25)
        self.assertFalse((second / "gateway.pid").exists())
        for root, proc in ((first, one), (second, two)):
            wait_for(root, proc, "cycle.pid", "gateway.pid")
            proc.terminate()
            self.assertNotEqual(proc.wait(timeout=5), 0)
            self.assertTrue((root / "reaped").exists(), proc.stderr.read())

    def test_persisted_records_detect_leftover_workspace_or_member(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        with closing(sqlite3.connect(database, isolation_level=None)) as db:
            db.execute("PRAGMA journal_mode=WAL")
            db.executescript(SCHEMA)
            db.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                       VALUES ('marker','workspace','inventory-marker',X'01',0,0)""")
            baseline = prove.records(database)
            for kind in ("workspace", "workspace_member"):
                db.execute(
                    """INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                           VALUES ('managed',?,'extra',X'02',1,1)""",
                    (kind,),
                )
                self.assertNotEqual(prove.records(database), baseline)
                db.execute("DELETE FROM objects WHERE id='managed'")
                self.assertEqual(prove.records(database), baseline)
            db.execute("UPDATE objects SET payload=X'03' WHERE id='marker'")
            self.assertNotEqual(prove.records(database), baseline)
