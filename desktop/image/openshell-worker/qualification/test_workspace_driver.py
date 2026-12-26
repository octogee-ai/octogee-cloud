"""Exercise actual generated v0.1.12 RPCs over an isolated Unix socket."""

import sqlite3
import threading
import stat
import tempfile
import unittest
from unittest import mock
from pathlib import Path

import grpc
from google.protobuf.message_factory import GetMessageClass
import compute_driver_pb2 as pb
import compute_driver_pb2_grpc as rpc
import extension_pb2 as ext

import workspace_driver
from workspace_driver import InventoryPin, start_driver, verify_inventory

SCHEMA = """
CREATE TABLE objects (
 id TEXT PRIMARY KEY, object_type TEXT NOT NULL, name TEXT, scope TEXT,
 version INTEGER, status TEXT, dedup_key TEXT, hit_count INTEGER NOT NULL DEFAULT 0,
 payload BLOB NOT NULL, created_at_ms INTEGER NOT NULL, updated_at_ms INTEGER NOT NULL,
 labels TEXT, resource_version INTEGER NOT NULL DEFAULT 1, workspace TEXT NOT NULL DEFAULT ''
);
INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
 VALUES('default-id','workspace','default',X'00',0,0);
"""


def peer():
    return ext.PeerMetadata(
        protocol_version=ext.ProtocolVersion(major=1),
        implementation_name="openshell/gateway",
        implementation_version="0.1.12",
        supported_capabilities=["openshell.compute.contract"],
        required_capabilities=["openshell.compute.contract"],
    )


class DriverTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name)
        self.db = self.path / "worker #1.db"
        self.sock = self.path / "driver.sock"
        self.pin = InventoryPin()
        server = start_driver(self.sock, self.db, pin=self.pin)
        self.addCleanup(lambda: self.assertTrue(server.stop(0).wait(3)))
        channel = grpc.insecure_channel("unix:" + str(self.sock))
        self.addCleanup(channel.close)
        self.stub = rpc.ComputeDriverStub(channel)

    def store(self):
        self.db.touch(mode=0o600)
        db = sqlite3.connect(self.db, isolation_level=None)
        self.addCleanup(db.close)
        db.execute("PRAGMA journal_mode=WAL")
        db.executescript(SCHEMA)
        return db

    def test_socket_and_negotiation(self):
        self.assertEqual(stat.S_IMODE(self.sock.stat().st_mode), 0o600)
        with self.assertRaises(ValueError):
            start_driver(self.sock, self.db)
        self.path.chmod(0o755)
        try:
            with self.assertRaises(ValueError):
                start_driver(self.path / "other.sock", self.db)
        finally:
            self.path.chmod(0o700)
        gateway = peer()
        result = self.stub.GetCapabilities(pb.GetCapabilitiesRequest(gateway=gateway), timeout=2)
        self.assertEqual(result.driver_name, "workspaces")
        self.assertFalse(result.default_image)
        self.assertFalse(result.supports_sandbox_authentication)
        self.assertEqual(list(result.extension.supported_capabilities), ["openshell.compute.contract"])
        gateway.required_capabilities.append("openshell.compute.suspend-resume")
        with self.assertRaises(grpc.RpcError) as e:
            self.stub.GetCapabilities(pb.GetCapabilitiesRequest(gateway=gateway), timeout=2)
        self.assertEqual(e.exception.code(), grpc.StatusCode.FAILED_PRECONDITION)

    def test_compute_methods_unimplemented(self):
        for method in pb.DESCRIPTOR.services_by_name["ComputeDriver"].methods:
            if method.name in {
                "GetCapabilities",
                "EnsureWorkspace",
                "DeleteWorkspace",
                "ListSandboxes",
                "WatchSandboxes",
            }:
                continue
            with self.subTest(method=method.name), self.assertRaises(grpc.RpcError) as e:
                getattr(self.stub, method.name)(GetMessageClass(method.input_type)(), timeout=2)
            self.assertEqual(e.exception.code(), grpc.StatusCode.UNIMPLEMENTED)
        self.assertFalse(self.db.exists())

    def test_workspace_only(self):
        db = self.store()
        db.execute("""INSERT INTO objects(id,object_type,name,workspace,payload,created_at_ms,updated_at_ms)
         VALUES('ws','workspace','ws','',X'01',1,1),
               ('member','workspace_member','user','ws',X'01',2,2)""")
        before = db.execute("SELECT * FROM objects").fetchall()
        self.stub.EnsureWorkspace(pb.EnsureWorkspaceRequest(workspace="ws"), timeout=2)
        self.stub.DeleteWorkspace(pb.DeleteWorkspaceRequest(workspace="ws"), timeout=2)
        self.assertFalse(self.stub.ListSandboxes(pb.ListSandboxesRequest(), timeout=2).sandboxes)
        self.assertEqual(db.execute("SELECT * FROM objects").fetchall(), before)
        with self.assertRaises(grpc.RpcError):
            self.stub.DeleteWorkspace(pb.DeleteWorkspaceRequest(workspace="default"), timeout=2)

    def assert_unavailable(self):
        for call, req in [
            (self.stub.ListSandboxes, pb.ListSandboxesRequest()),
            (self.stub.EnsureWorkspace, pb.EnsureWorkspaceRequest(workspace="worker")),
            (self.stub.DeleteWorkspace, pb.DeleteWorkspaceRequest(workspace="worker")),
        ]:
            with self.assertRaises(grpc.RpcError) as e:
                call(req, timeout=2)
            self.assertEqual(e.exception.code(), grpc.StatusCode.FAILED_PRECONDITION)
        with self.assertRaises(grpc.RpcError) as e:
            next(self.stub.WatchSandboxes(pb.WatchSandboxesRequest(), timeout=3))
        self.assertEqual(e.exception.code(), grpc.StatusCode.FAILED_PRECONDITION)

    def test_missing_corrupt_replaced_and_extra_records(self):
        self.assert_unavailable()
        self.assertFalse(self.db.exists())
        self.db.touch(mode=0o600)
        self.db.write_bytes(b"unreadable SQLite fixture")
        self.assert_unavailable()
        self.db.unlink()
        db = self.store()
        self.stub.ListSandboxes(pb.ListSandboxesRequest(), timeout=2)
        for kind in ["sandbox", "provider", "sandbox_template", "unexpected"]:
            db.execute(
                "INSERT INTO objects(id,object_type,payload,created_at_ms,updated_at_ms) VALUES ('other',?,X'02',0,0)",
                (kind,),
            )
            self.assert_unavailable()
            db.execute("DELETE FROM objects WHERE id='other'")
        db.execute("DELETE FROM objects")
        self.assert_unavailable()
        db.execute("ALTER TABLE objects RENAME TO previous")
        self.assert_unavailable()
        db.close()
        self.db.rename(self.path / "old.db")
        self.store()
        self.assert_unavailable()

    def test_watch_leaves_three_workspace_slots(self):
        self.store()
        stream = self.stub.WatchSandboxes(pb.WatchSandboxesRequest(), timeout=5)
        self.addCleanup(stream.cancel)
        stream.initial_metadata()
        barrier = threading.Barrier(3)
        original = workspace_driver._Driver._namespace

        def simultaneous(driver, request, context):
            barrier.wait(timeout=2)
            return original(driver, request, context)

        with mock.patch.object(workspace_driver._Driver, "_namespace", simultaneous):
            calls = [self.stub.EnsureWorkspace.future(pb.EnsureWorkspaceRequest(workspace=f"ws{i}"), timeout=3)
                     for i in range(3)]
            for call in calls:
                call.result()
        self.assertTrue(stream.is_active())

    def test_watch_reports_wal_drift(self):
        db = self.store()
        stream = self.stub.WatchSandboxes(pb.WatchSandboxesRequest(), timeout=5)
        stream.initial_metadata()
        self.assertTrue(stream.is_active())
        db.execute(
            "INSERT INTO objects(id,object_type,payload,created_at_ms,updated_at_ms) VALUES ('late','sandbox',X'03',3,3)"
        )
        with self.assertRaises(grpc.RpcError) as e:
            next(stream)
        self.assertEqual(e.exception.code(), grpc.StatusCode.FAILED_PRECONDITION)

    def test_live_store_must_remain_private(self):
        self.store()
        identity = self.pin.verify(self.db)
        self.db.chmod(0o644)
        self.assert_unavailable()
        self.db.chmod(0o600)
        self.assertEqual(self.pin.verify(self.db), identity)
        with mock.patch.object(workspace_driver.os, "geteuid", return_value=self.db.stat().st_uid + 1):
            self.assert_unavailable()
        (self.path / "alias").hardlink_to(self.db)
        self.assert_unavailable()

    def test_live_sidecars_must_remain_private(self):
        self.store()
        self.pin.verify(self.db)
        for suffix in ("-wal", "-shm"):
            path = Path(str(self.db) + suffix)
            path.chmod(0o644)
            self.assert_unavailable()
            path.chmod(0o600)
            alias = self.path / "alias"
            alias.hardlink_to(path)
            self.assert_unavailable()
            alias.unlink()
            self.pin.verify(self.db)
        Path(str(self.db) + "-journal").symlink_to(self.db)
        self.assert_unavailable()

    def test_schema_drift(self):
        db = self.store()
        verify_inventory(self.db)
        db.execute("ALTER TABLE objects ADD COLUMN unknown text")
        with self.assertRaises(ValueError):
            verify_inventory(self.db)

    def test_startup_errors_wait_for_shutdown(self):
        for step in ("chmod", "start"):
            with self.subTest(step=step), mock.patch(
                "workspace_driver.grpc.server"
            ) as factory, mock.patch.object(Path, "chmod") as chmod:
                server = factory.return_value
                fail = chmod if step == "chmod" else server.start
                failure = OSError(step)
                fail.side_effect = failure
                with self.assertRaises(OSError) as caught:
                    start_driver(self.path / "other.sock", self.db)
                self.assertIs(caught.exception, failure)
                server.add_insecure_port.assert_called_once()
                server.stop.assert_called_once_with(0)
                server.stop.return_value.wait.assert_called_once_with()

    def test_start_failure_unlinks_socket_for_retry(self):
        sock = self.path / "retry.sock"
        real_server = workspace_driver.grpc.server
        fail_once = True

        def make_server(*args, **kwargs):
            nonlocal fail_once
            srv = real_server(*args, **kwargs)
            if fail_once:
                fail_once = False
                srv.start = mock.Mock(side_effect=RuntimeError("start failed"))
            return srv

        with mock.patch("workspace_driver.grpc.server", side_effect=make_server):
            with self.assertRaisesRegex(RuntimeError, "start failed"):
                start_driver(sock, self.db)
        self.assertFalse(workspace_driver.os.path.lexists(sock))
        retried = start_driver(sock, self.db)
        try:
            self.assertTrue(sock.is_socket())
        finally:
            retried.stop(0).wait()
            sock.unlink(missing_ok=True)

    def test_startup_identity_applies_before_first_driver_read(self):
        self.store().close()
        self.pin.verify(self.db)
        self.db.rename(self.path / "old.db")
        self.store()
        self.assert_unavailable()
