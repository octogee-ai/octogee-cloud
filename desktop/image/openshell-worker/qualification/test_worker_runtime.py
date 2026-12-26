"""Exercise the real bootstrap boundary without metadata or deployment."""
from contextlib import closing
from concurrent.futures import ThreadPoolExecutor
import datetime as dt
import fcntl
import json
import os
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest import mock

from cryptography.hazmat.primitives import hashes
import grpc
import datamodel_pb2 as model
import workspace_runtime as runtime
import worker_runtime
from test_worker import certificate, pem
from test_workspace_driver import SCHEMA


class Inventory(unittest.TestCase):
    def test_listener_rejects_non_worker_routes_before_opening_storage(self):
        now = dt.datetime.now(dt.timezone.utc)
        validity = now, now + dt.timedelta(hours=1)
        bundle = dict(controllerSHA256="a" * 64, sentinelName="inventory-marker", sentinelId="expected-id")
        for ip in ("0.0.0.0", "127.0.0.1", "10.128.0.1", "10.128.15.254", "10.128.16.0", "worker.invalid"):
            with self.subTest(ip=ip), self.assertRaises(ValueError):
                runtime.expose(ip + ":17670", bundle | {"address": ip}, None, None, None, validity=validity)

    def test_long_lived_connection_cannot_outlast_server_credentials(self):
        leaf, _ = certificate("pinned")
        now = dt.datetime.now(dt.timezone.utc)
        channel = mock.Mock()
        rpc = runtime.public_method("GetCurrentUser", channel, leaf.fingerprint(hashes.SHA256()).hex(),
                                    None, None, validity=(now - dt.timedelta(hours=1), now))
        ctx = mock.Mock(spec=grpc.ServicerContext)
        ctx.auth_context.return_value = {"x509_pem_cert": [pem(leaf).encode()]}
        ctx.abort.side_effect = PermissionError
        with self.assertRaises(PermissionError):
            rpc.unary_unary(runtime.api.GetCurrentUserRequest(), ctx)
        ctx.abort.assert_called_once_with(grpc.StatusCode.PERMISSION_DENIED, "expired identity")
        channel.unary_unary.return_value.future.assert_not_called()

    def test_pinned_memberless_marker_required_before_and_after_bind(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory(dir="/tmp")))
        db = root / "gateway.db"
        db.touch(mode=0o600)
        sentinel = ("inventory-marker", "expected-id")
        bundle = dict(controllerSHA256="a" * 64, sentinelName=sentinel[0], sentinelId=sentinel[1])
        with closing(sqlite3.connect(db, isolation_level=None)) as conn:
            conn.executescript(SCHEMA)
            identity = runtime.verify_inventory(db)

            def reject():
                with self.assertRaisesRegex(ValueError, "sentinel"):
                    runtime.expose("127.0.0.1:36547", bundle, None, db, identity)

            reject()
            marker = model.Workspace()
            marker.metadata.name, marker.metadata.id = sentinel
            marker.status.phase = model.WORKSPACE_PHASE_ACTIVE
            conn.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                           VALUES('wrong-id','workspace',?,?,0,0)""", (sentinel[0], marker.SerializeToString()))
            reject()
            conn.execute("UPDATE objects SET id=? WHERE id='wrong-id'", (sentinel[1],))
            self.assertEqual(runtime.verify_inventory(db, sentinel=sentinel), identity)
            for field, wrong in (("name", "changed"), ("id", "changed")):
                changed = model.Workspace()
                changed.CopyFrom(marker)
                setattr(changed.metadata, field, wrong)
                conn.execute("UPDATE objects SET payload=? WHERE id=?", (changed.SerializeToString(), sentinel[1]))
                reject()
            marker.status.phase = model.WORKSPACE_PHASE_TERMINATING
            conn.execute("UPDATE objects SET payload=? WHERE id=?", (marker.SerializeToString(), sentinel[1]))
            reject()
            marker.status.phase = model.WORKSPACE_PHASE_ACTIVE
            conn.execute("UPDATE objects SET payload=? WHERE id=?", (marker.SerializeToString(), sentinel[1]))
            conn.execute("""INSERT INTO objects(id,object_type,name,workspace,payload,created_at_ms,updated_at_ms)
                           VALUES('member','workspace_member','stranger',?,X'00',0,0)""", (sentinel[0],))
            reject()
            conn.execute("DELETE FROM objects WHERE id='member'")
            # The same store can change *after* bind with no incoming calls.
            with ThreadPoolExecutor(max_workers=1) as pool:
                server = grpc.server(pool)
                self.assertTrue(server.add_insecure_port("unix:" + str(root / "private.sock")))
                server.start()
                try:
                    def drift():
                        result = conn.execute("DELETE FROM objects WHERE id=?", (sentinel[1],))
                        self.assertEqual(result.rowcount, 1, "lost sentinel did not withdraw listener")

                    with self.assertRaisesRegex(ValueError, "sentinel"):
                        worker_runtime.supervise(server, drift, db, identity, sentinel)
                    self.assertFalse(server.wait_for_termination(timeout=1))
                finally:
                    server.stop(0).wait()


@unittest.skipUnless(hasattr(os, "memfd_create"), "Linux sealed bootstrap")
class Handoff(unittest.TestCase):
    def test_rejects_unsealed_partial_seals_and_oversize_payloads(self):
        def handoff(data, seal):
            fd = os.memfd_create("bootstrap", os.MFD_ALLOW_SEALING)
            os.write(fd, data)
            fcntl.fcntl(fd, fcntl.F_ADD_SEALS, seal)
            try:
                return worker_runtime.consume(fd)
            finally:
                with self.assertRaises(OSError):
                    os.fstat(fd)

        seals = fcntl.F_SEAL_WRITE | fcntl.F_SEAL_SEAL | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK
        raw = json.dumps({"worker": "alpha"}).encode()
        self.assertEqual(handoff(raw, seals), {"worker": "alpha"})
        for seal in (0, fcntl.F_SEAL_SEAL, seals ^ fcntl.F_SEAL_WRITE):
            with self.assertRaises(ValueError):
                handoff(raw, seal)
        for bad in (raw + b" " * 131072, b'{"worker":"a","worker":"b"}', b"[]", b"{}{}"):
            with self.assertRaises(ValueError):
                handoff(bad, seals)
