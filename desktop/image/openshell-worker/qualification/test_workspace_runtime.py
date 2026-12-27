"""Check the public worker surface against the pinned OpenShell messages."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing
from functools import partial
from pathlib import Path
import os
import resource
import time
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock

import grpc
import openshell_pb2 as api
import workspace_runtime as runtime
from test_workspace_driver import SCHEMA


class Filter(unittest.TestCase):
    def test_stuck_gateway_has_bounded_shutdown(self):
        proc = mock.Mock()
        proc.poll.return_value = None
        proc.wait.side_effect = runtime.subprocess.TimeoutExpired("gateway", 2)
        with self.assertRaisesRegex(TimeoutError, "gateway failed to stop"):
            runtime.stop_gateway(proc)
        proc.terminate.assert_called_once()
        proc.kill.assert_called_once()
        self.assertEqual(proc.wait.call_args_list, [mock.call(timeout=2)] * 2)

    def test_store_requires_explicit_provision_and_pins_before_launch(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        with self.assertRaises(ValueError):
            runtime.prepare_store(database, False)
        wal = root / "gateway.db-wal"
        wal.touch()
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)
        self.assertFalse(database.exists())
        wal.unlink()
        original = runtime.prepare_store(database, True)
        self.assertEqual(runtime.prepare_store(database, True).identity, original.identity)
        journal = root / "gateway.db-journal"
        journal.touch()
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)
        journal.unlink()
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)
        pin = runtime.prepare_store(database, False)
        self.assertEqual(pin.identity, original.identity)
        database.rename(root / "old")
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        with self.assertRaises(ValueError):
            pin.verify(database)
        database.unlink()
        with self.assertRaises(ValueError):
            runtime.prepare_store(database, False)

    def test_restart_between_migration_and_default_workspace(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        schema, default = SCHEMA.split("INSERT INTO", 1)

        def launch(*args, **kwargs):
            with closing(sqlite3.connect(database)) as db:
                db.executescript(schema if not database.stat().st_size else "INSERT INTO" + default)
            return mock.Mock()

        with (
            mock.patch.object(runtime, "generate_certs"),
            mock.patch.object(runtime, "local_credentials"),
            mock.patch.object(runtime, "start_driver"),
            mock.patch.object(runtime.subprocess, "Popen", side_effect=launch),
            mock.patch.object(runtime, "stop_gateway"),
            mock.patch.object(runtime.grpc, "secure_channel") as channel,
            mock.patch.object(runtime, "wait_ready", side_effect=[InterruptedError, None]),
        ):
            channel.return_value.unary_unary.return_value.future.return_value.result.return_value = api.GetCurrentUserResponse(
                subject="openshell-pool-alpha", roles=["operator"], identity_provider="mtls"
            )
            with self.assertRaises(InterruptedError):
                with runtime.gateway("gateway", root, root, "alpha", provision=True):
                    self.fail("unfinished gateway exposed")
            before = database.stat()
            with self.assertRaises(ValueError):
                runtime.prepare_store(database, False)
            with runtime.gateway("gateway", root, root, "alpha", provision=True):
                self.assertTrue(os.path.samestat(before, database.stat()))
        self.assertEqual(runtime.prepare_store(database, False).identity, (before.st_dev, before.st_ino))
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)
        with closing(sqlite3.connect(database)) as db:
            db.executescript("DELETE FROM objects")
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)

    def test_interrupted_bootstrap_recovers_hot_journal_in_place(self):
        self.check_hot_journal(provision=True)

    def test_established_store_recovers_hot_journal_in_place(self):
        self.check_hot_journal(provision=False)

    def check_hot_journal(self, provision):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        if provision:
            runtime.begin_bootstrap(database, pin.identity, None)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA.split("INSERT INTO", 1)[0] if provision else SCHEMA)
        # Spill dirty pages before an abrupt exit that bypasses sqlite3_close.
        writer = """
import signal, sqlite3, sys
db = sqlite3.connect(sys.argv[1], isolation_level=None)
db.execute("PRAGMA journal_mode=DELETE")
db.execute("PRAGMA synchronous=FULL")
db.execute("PRAGMA cache_size=2")
db.execute("BEGIN IMMEDIATE")
db.execute("DELETE FROM objects")
db.execute("INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms) "
           "VALUES ('id','workspace','default',zeroblob(1048576),0,0)")
signal.raise_signal(signal.SIGKILL)
"""
        result = subprocess.run([sys.executable, "-IB", "-c", writer, database], timeout=10)
        self.assertEqual(result.returncode, -signal.SIGKILL)
        journal = root / "gateway.db-journal"
        self.assertGreater(journal.stat().st_size, 512)
        journal.chmod(0o644)
        with self.assertRaises(FileExistsError if provision else ValueError):
            runtime.prepare_store(database, provision)
        journal.chmod(0o600)
        with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True)) as db:
            with self.assertRaises(sqlite3.OperationalError):
                db.execute("SELECT count(*) FROM objects").fetchone()
        self.assertEqual(runtime.prepare_store(database, provision).identity, pin.identity)
        self.assertFalse(journal.exists())
        with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True)) as db:
            self.assertEqual(db.execute("SELECT id FROM objects").fetchall(), [] if provision else [("default-id",)])

    def test_bootstrap_marker_survives_new_device_number(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        previous = pin.identity[0] + 1, pin.identity[1]
        marker = runtime.pending_path(database, previous)
        marker.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA.split("INSERT INTO", 1)[0])
        self.assertEqual(runtime.prepare_store(database, True).identity, pin.identity)
        runtime.finish_bootstrap(database, pin.identity)
        self.assertFalse(marker.exists())

    def test_marker_is_pinned_through_rollback(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        marker = runtime.pending_path(database, pin.identity)
        reserve = runtime.reserve
        held = []

        def capture(*args):
            held.append(reserve(*args))
            return held[-1]

        with ExitStack() as lifetime, ExitStack() as rollback:
            with mock.patch.object(runtime, "reserve", side_effect=capture):
                runtime.begin_bootstrap(database, pin.identity, partial(rollback.callback, runtime.rollback_store), lifetime)
            marker.unlink()
            marker.touch(mode=0o600)
            self.assertFalse(os.path.samestat(os.fstat(held[0]), marker.stat()))
        with self.assertRaises(OSError):
            os.fstat(held[0])
        self.assertTrue(marker.exists())

    def test_public_wal_blocks_normal_startup(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        with closing(sqlite3.connect(database)) as db:
            db.execute("PRAGMA journal_mode=WAL")
            db.executescript(SCHEMA)
            wal = root / "gateway.db-wal"
            wal.chmod(0o644)
            with self.assertRaises(ValueError):
                runtime.prepare_store(database, False)
            wal.chmod(0o600)
            self.assertEqual(runtime.prepare_store(database, False).identity, pin.identity)

    def test_initialized_inventory_with_pending_marker_is_never_reprovisioned(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        runtime.begin_bootstrap(database, pin.identity, None)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)
        self.assertEqual(runtime.prepare_store(database, False).identity, pin.identity)

    def test_bootstrap_marker_does_not_authorize_a_replacement(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        runtime.begin_bootstrap(database, pin.identity, None)
        database.rename(root / "original")
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA.split("INSERT INTO", 1)[0])
        with self.assertRaises(FileExistsError):
            runtime.prepare_store(database, True)

    def test_private_store_checks_on_normal_start(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        database.chmod(0o644)
        with self.assertRaises(ValueError):
            runtime.prepare_store(database, False)
        database.chmod(0o600)
        with mock.patch.object(runtime.os, "geteuid", return_value=os.geteuid() + 1), self.assertRaises(ValueError):
            runtime.prepare_store(database, False)
        os.link(database, root / "alias")
        with self.assertRaises(ValueError):
            runtime.prepare_store(database, False)

    def test_reservation_repairs_restrictive_umask_before_validation(self):
        for mask in (0o177, 0o477, 0o777):
            with self.subTest(mask=oct(mask)):
                root = Path(self.enterContext(tempfile.TemporaryDirectory()))
                database = root / "gateway.db"
                previous = os.umask(mask)
                try:
                    with mock.patch.object(os, "umask", side_effect=AssertionError("umask mutated")):
                        with ExitStack() as lifetime, ExitStack() as rollback:
                            runtime.prepare_store(
                                database, True, partial(rollback.callback, runtime.rollback_store), lifetime
                            )
                            self.assertEqual(database.stat().st_mode & 0o777, 0o600)
                finally:
                    observed = os.umask(previous)
                self.assertEqual(observed, mask)
                self.assertEqual(list(root.iterdir()), [])

    def test_gateway_provisioning_and_rollback_under_restrictive_umask(self):
        for mask in (0o177, 0o477, 0o777):
            with self.subTest(mask=oct(mask)):
                root = Path(self.enterContext(tempfile.TemporaryDirectory()))
                database = root / "gateway.db"

                def launch(*args, **kwargs):
                    with closing(sqlite3.connect(database)) as db:
                        db.executescript(SCHEMA)
                    return mock.Mock()

                previous = os.umask(mask)
                try:
                    with (
                        mock.patch.object(os, "umask", side_effect=AssertionError("umask mutated")),
                        mock.patch.object(runtime, "generate_certs"),
                        mock.patch.object(runtime, "local_credentials"),
                        mock.patch.object(runtime, "start_driver"),
                        mock.patch.object(runtime, "stop_gateway"),
                        mock.patch.object(runtime.grpc, "secure_channel") as channel,
                        mock.patch.object(runtime, "wait_ready"),
                    ):
                        channel.return_value.unary_unary.return_value.future.return_value.result.return_value = (
                            api.GetCurrentUserResponse(
                                subject="openshell-pool-alpha", roles=["operator"], identity_provider="mtls"
                            )
                        )
                        with (
                            mock.patch.object(runtime.subprocess, "Popen", side_effect=OSError("spawn")),
                            self.assertRaisesRegex(OSError, "spawn"),
                            runtime.gateway("gateway", root, root, "alpha", provision=True),
                        ):
                            self.fail("failed gateway should not yield")
                        self.assertEqual(list(root.iterdir()), [])

                        with (
                            mock.patch.object(runtime.subprocess, "Popen", side_effect=launch),
                            runtime.gateway("gateway", root, root, "alpha", provision=True) as (_, _, identity),
                        ):
                            self.assertEqual(database.stat().st_mode & 0o777, 0o600)
                            self.assertEqual(list(root.iterdir()), [database])
                            self.assertEqual(identity, (database.stat().st_dev, database.stat().st_ino))
                finally:
                    observed = os.umask(previous)
                self.assertEqual(observed, mask)
                self.assertEqual(list(root.iterdir()), [database])

    def test_failed_reservation_mode_change_rolls_back(self):
        database = Path(self.enterContext(tempfile.TemporaryDirectory())) / "gateway.db"
        with self.assertRaises(OSError), ExitStack() as lifetime, ExitStack() as rollback:
            with mock.patch.object(runtime.os, "fchmod", side_effect=OSError):
                runtime.prepare_store(database, True, partial(rollback.callback, runtime.rollback_store), lifetime)
        self.assertFalse(database.exists())

    def test_cancel_certificate_process(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        marker = root / "started"
        script = root / "generate"
        script.write_text('#!/bin/sh\necho $$ > "$HOME/started"\nexec sleep 30\n')
        script.chmod(0o700)

        def check():
            if marker.exists() and marker.stat().st_size:
                raise InterruptedError

        with self.assertRaises(InterruptedError):
            runtime.generate_certs(script, root, {"HOME": str(root)}, (), check)
        with self.assertRaises(ChildProcessError):
            runtime.os.waitpid(int(marker.read_text()), runtime.os.WNOHANG)
        with mock.patch.object(runtime.subprocess, "Popen") as spawn, self.assertRaises(InterruptedError):
            runtime.generate_certs(script, root, {}, (), check)
        spawn.assert_not_called()

    def test_cancel_during_gateway_setup(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        for stage in ("generate", "bind", "sync"):
            canceled = False

            def check():
                if canceled:
                    raise InterruptedError()

            def cancel(*args, **kwargs):
                nonlocal canceled
                canceled = True
                return mock.Mock()

            with (
                mock.patch.object(runtime, "generate_certs", side_effect=cancel if stage == "generate" else None),
                mock.patch.object(runtime, "local_credentials"),
                mock.patch.object(runtime, "start_driver", side_effect=cancel if stage == "bind" else None) as start,
                mock.patch.object(runtime, "sync_parent", side_effect=cancel) as sync,
                mock.patch.object(runtime.subprocess, "Popen") as launch,
                self.assertRaises(InterruptedError),
            ):
                with runtime.gateway("gateway", root, root, "alpha", provision=True, check=check):
                    self.fail("unexpected gateway")
            launch.assert_not_called()
            self.assertEqual(start.call_count, int(stage != "generate"))
            self.assertEqual(sync.call_count, int(stage == "sync"))
            self.assertEqual(list(root.iterdir()), [])

    def test_cancel_during_identity(self):
        for stalled in (False, True):
            with self.subTest(stalled=stalled):
                self.check_cancel_identity(stalled)

    def check_cancel_identity(self, stalled):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        canceled = threading.Event()

        def check():
            if canceled.is_set():
                raise InterruptedError

        def identify(timeout):
            self.assertLessEqual(timeout, 0.1)
            canceled.set()
            if stalled:
                raise grpc.FutureTimeoutError()
            return runtime.api.GetCurrentUserResponse(subject="openshell-pool-alpha", roles=["operator"], identity_provider="mtls")

        with (
            mock.patch.object(runtime, "generate_certs"),
            mock.patch.object(runtime, "local_credentials"),
            mock.patch.object(runtime, "start_driver") as driver,
            mock.patch.object(runtime.subprocess, "Popen") as launch,
            mock.patch.object(runtime, "stop_gateway") as stop,
            mock.patch.object(runtime.grpc, "secure_channel") as channel,
            mock.patch.object(runtime, "wait_ready"),
            mock.patch.object(runtime.InventoryPin, "verify"),
            self.assertRaises(InterruptedError),
        ):
            call = channel.return_value.unary_unary.return_value.future.return_value
            call.result.side_effect = identify
            with runtime.gateway("gateway", root, root, "alpha", provision=True, check=check):
                self.fail("canceled gateway was yielded")
        call.cancel.assert_called_once_with()
        call.result.assert_called_once()
        channel.return_value.close.assert_called_once()
        stop.assert_called_once_with(launch.return_value)
        driver.return_value.stop.assert_called_once_with(0)

    def test_parallel_gateway_cannot_open_reserved_directory(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))

        def competing_start(*args, **kwargs):
            with self.assertRaises(BlockingIOError), runtime.gateway("gateway", root, root, "alpha", provision=True):
                self.fail()
            raise InterruptedError

        with (
            mock.patch.object(runtime, "generate_certs"),
            mock.patch.object(runtime, "local_credentials"),
            mock.patch.object(runtime, "start_driver", side_effect=competing_start) as start,
            self.assertRaises(InterruptedError),
            runtime.gateway("gateway", root, root, "alpha", provision=True),
        ):
            self.fail()
        start.assert_called_once()
        self.assertEqual(list(root.iterdir()), [])

    def test_replaced_before_gateway_launch(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        runtime.prepare_store(database, True)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)

        def replace(*args, **kwargs):
            database.rename(root / "original")
            database.touch(mode=0o600)
            return mock.Mock()

        with (
            mock.patch.object(runtime, "generate_certs"),
            mock.patch.object(runtime, "local_credentials"),
            mock.patch.object(runtime, "start_driver", side_effect=replace),
            mock.patch.object(runtime.subprocess, "Popen", side_effect=AssertionError("launched")) as launch,
            self.assertRaises(ValueError),
        ):
            with runtime.gateway("gateway", root, root, "alpha"):
                self.fail()
        launch.assert_not_called()
        self.assertEqual(database.read_bytes(), b"")

    def test_descriptor_exhaustion_never_strands_reservations(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        limits = resource.getrlimit(resource.RLIMIT_NOFILE)
        for available in (2, 3, 4):
            with (
                self.subTest(available=available),
                mock.patch.object(runtime, "generate_certs"),
                mock.patch.object(runtime, "local_credentials"),
                mock.patch.object(runtime, "start_driver"),
                mock.patch.object(runtime.subprocess, "Popen", side_effect=OSError("no descriptors")),
            ):
                held = []
                try:
                    resource.setrlimit(resource.RLIMIT_NOFILE, (min(128, limits[0]), limits[1]))
                    while True:
                        try:
                            held.append(os.open(os.devnull, os.O_RDONLY))
                        except OSError:
                            break
                    for _ in range(available):
                        os.close(held.pop())
                    with self.assertRaises(OSError), runtime.gateway("gateway", root, root, "alpha", provision=True):
                        self.fail()
                finally:
                    resource.setrlimit(resource.RLIMIT_NOFILE, limits)
                    for fd in held:
                        os.close(fd)
                self.assertEqual(list(root.iterdir()), [])

    def test_retry_driver_bind_and_escape_store_url(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())) / "store?#%"
        root.mkdir()
        database = root / "gateway.db"
        with (
            mock.patch.object(runtime, "generate_certs"),
            mock.patch.object(runtime, "local_credentials"),
            mock.patch.object(runtime, "start_driver", side_effect=[OSError("bind"), mock.Mock()]),
            mock.patch.object(runtime.subprocess, "Popen", side_effect=OSError("spawn")) as launch,
        ):
            for error in ("bind", "spawn"):
                with self.assertRaisesRegex(OSError, error):
                    with runtime.gateway("gateway", root, root, "alpha", provision=True):
                        self.fail("gateway unexpectedly running")
                self.assertFalse(database.exists())
            self.assertTrue(launch.call_args.args[0][-1].endswith("store%3F%23%25/gateway.db?mode=rw"))

    def test_reservation_prevents_inode_reuse_through_rollback(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        db = root / "gateway.db"
        with ExitStack() as lifetime, ExitStack() as rollback:
            pin = runtime.prepare_store(db, True, partial(rollback.callback, runtime.rollback_store), lifetime)
            db.unlink()
            db.touch(mode=0o600)
            self.assertNotEqual(pin.identity, (db.stat().st_dev, db.stat().st_ino))
        self.assertTrue(db.exists())

    def test_database_replaced_at_rollback_claim(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        ops = runtime.rollback_ops["discard"].__globals__
        move = ops["move"]
        def replace(base, name, dest, target):
            if name == database.name:
                database.rename(root / "original")
                database.write_bytes(b"initialized")
            move(base, name, dest, target)
        with mock.patch.dict(ops, move=replace):
            runtime.rollback_store(database,pin.identity)
        self.assertEqual(database.read_bytes(), b"initialized")

    def test_rollback_preserves_replacement_and_started_database(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        pin = runtime.prepare_store(database, True)
        database.rename(root / "original")
        database.touch(mode=0o600)
        runtime.rollback_store(database, pin.identity)
        self.assertTrue(database.exists())
        pin = runtime.prepare_store(database, True)
        database.write_bytes(b"initialized")
        runtime.rollback_store(database, pin.identity)
        self.assertEqual(database.read_bytes(), b"initialized")

    def test_private_leaf_uses_issuer_lifetime(self):
        tls = Path(self.enterContext(tempfile.TemporaryDirectory()))
        now = runtime.dt.datetime.now(runtime.dt.timezone.utc)
        key = runtime.ec.generate_private_key(runtime.ec.SECP256R1())
        name = runtime.x509.Name([runtime.x509.NameAttribute(runtime.NameOID.COMMON_NAME, "test")])
        ca = (runtime.x509.CertificateBuilder().issuer_name(name).subject_name(name).public_key(key.public_key())
              .serial_number(1).not_valid_before(now).not_valid_after(now + runtime.dt.timedelta(days=10))
              .sign(key, runtime.hashes.SHA256()))
        enc = runtime.serialization
        (tls / "ca.crt").write_bytes(ca.public_bytes(enc.Encoding.PEM))
        (tls / "ca.key").write_bytes(key.private_bytes(enc.Encoding.PEM, enc.PrivateFormat.PKCS8, enc.NoEncryption()))
        with mock.patch.object(runtime.grpc, "ssl_channel_credentials") as credentials:
            runtime.local_credentials(tls, "subject")
        leaf = runtime.x509.load_pem_x509_certificate(credentials.call_args.args[2])
        self.assertEqual(leaf.not_valid_after_utc, ca.not_valid_after_utc)


    def test_only_empty_workspaces(self):
        name = "ocw-123456789abcdef"
        labels = {"owner": name, "gateway": "shared-1", "epoch": "1", "placement": "a1"}
        create = api.CreateWorkspaceRequest(name=name, labels=labels)
        self.assertTrue(runtime.allowed("CreateWorkspace", create))
        create.labels["extra"] = "not-owned"
        self.assertFalse(runtime.allowed("CreateWorkspace", create))
        self.assertFalse(runtime.allowed("DeleteWorkspace", api.DeleteWorkspaceRequest(name="default")))
        self.assertFalse(
            runtime.allowed("DeleteWorkspace", api.DeleteWorkspaceRequest(name="inventory-marker"))
        )
        grant = api.AddWorkspaceMemberRequest(
            principal_subject="octo-session-" + "a" * 40, role=api.WORKSPACE_ROLE_USER
        )
        grant.workspace_scope.workspace = name
        self.assertTrue(runtime.allowed("AddWorkspaceMember", grant))
        grant.role = api.WORKSPACE_ROLE_ADMIN
        self.assertFalse(runtime.allowed("AddWorkspaceMember", grant))
        for method in (
            "CreateSandbox",
            "StartSandbox",
            "RevealSecret",
            "CreateProvider",
            "Exec",
            "CreateSandboxTemplate",
        ):
            self.assertNotIn(method, runtime.METHODS)
        self.assertEqual(len(runtime.METHODS), 9)

    def delete_handler(self, channel):
        handler = runtime.public_method("DeleteWorkspace", channel, "pin", "db", "identity")
        self.enterContext(mock.patch.object(runtime, "verify_inventory", return_value="identity"))
        cert = self.enterContext(mock.patch.object(runtime.x509, "load_pem_x509_certificate"))
        cert.return_value.fingerprint.return_value.hex.return_value = "pin"
        return handler

    def test_inventory_wait_honors_short_deadlines(self):
        database = Path(self.enterContext(tempfile.TemporaryDirectory())) / "gateway.db"
        runtime.prepare_store(database, True)
        db = self.enterContext(closing(sqlite3.connect(database)))
        db.executescript(SCHEMA)
        db.execute("BEGIN EXCLUSIVE")
        channel = mock.Mock()
        rpc = runtime.public_method("DeleteWorkspace", channel, "pin", database, None)
        req = api.DeleteWorkspaceRequest(name="ocw-123456789abcdef")
        cert = self.enterContext(mock.patch.object(runtime.x509, "load_pem_x509_certificate"))
        cert.return_value.fingerprint.return_value.hex.return_value = "pin"

        def attempt(active):
            ctx = mock.Mock(spec=grpc.ServicerContext)
            ctx.auth_context.return_value = {"x509_pem_cert": [b"cert"]}
            ctx.is_active.return_value = active
            expires = time.monotonic() + 0.005
            ctx.time_remaining.side_effect = lambda: max(0, expires - time.monotonic())
            ctx.abort.side_effect = RuntimeError
            with self.assertRaises(RuntimeError):
                rpc.unary_unary(req, ctx)

        with mock.patch.object(runtime, "verify_inventory", wraps=runtime.verify_inventory) as verify:
            attempt(False)
            verify.assert_not_called()
        with ThreadPoolExecutor(max_workers=3) as pool:
            calls = [pool.submit(attempt, True) for _ in range(3)]
            for call in calls:
                call.result(timeout=0.15)
        channel.unary_unary.return_value.future.assert_not_called()

    def test_cancel_before_callback_registration(self):
        channel = mock.Mock()
        call = channel.unary_unary.return_value.future.return_value
        ctx = mock.Mock(spec=grpc.ServicerContext)
        ctx.auth_context.return_value = {"x509_pem_cert": [b"cert"]}
        ctx.time_remaining.return_value = 3
        ctx.is_active.return_value = True
        ctx.add_callback.return_value = False
        ctx.abort.side_effect = RuntimeError
        req = api.DeleteWorkspaceRequest(name="ocw-123456789abcdef")
        with self.assertRaises(RuntimeError):
            self.delete_handler(channel).unary_unary(req, ctx)
        call.cancel.assert_called_once_with()
        call.result.assert_not_called()
        self.assertEqual(ctx.abort.call_args.args[0], grpc.StatusCode.CANCELLED)

    def test_cancel_in_flight_workspace_mutation(self):
        # Exercise real cancellation in both directions on private Unix sockets.
        path = self.enterContext(tempfile.TemporaryDirectory(dir="/tmp"))
        executor = self.enterContext(ThreadPoolExecutor(max_workers=2))
        started, cancelled, released = threading.Event(), threading.Event(), threading.Event()

        def listen(name, handler):
            server = grpc.server(executor)
            methods = {"DeleteWorkspace": grpc.unary_unary_rpc_method_handler(handler)}
            server.add_generic_rpc_handlers(
                (grpc.method_handlers_generic_handler("openshell.v1.OpenShell", methods),)
            )
            address = f"unix:{path}/{name}.sock"
            self.assertTrue(server.add_insecure_port(address))
            server.start()
            self.addCleanup(lambda: server.stop(0).wait(3))
            return self.enterContext(grpc.insecure_channel(address))

        def mutation(raw, ctx):
            ctx.add_callback(cancelled.set)
            started.set()
            cancelled.wait(6)
            return b""

        channel = listen("gateway", mutation)
        handler = self.delete_handler(channel)

        def forward(raw, ctx):
            with mock.patch.object(ctx, "auth_context", return_value={"x509_pem_cert": [b"cert"]}):
                try:
                    return handler.unary_unary(handler.request_deserializer(raw), ctx)
                finally:
                    released.set()

        controller = listen("controller", forward)
        req = api.DeleteWorkspaceRequest(name="ocw-123456789abcdef")
        call = controller.unary_unary(runtime.PREFIX + "DeleteWorkspace").future(
            req.SerializeToString(), timeout=10
        )
        self.assertTrue(started.wait(2))
        self.assertTrue(call.cancel())
        self.assertTrue(cancelled.wait(2), "gateway RPC survived controller cancellation")
        self.assertTrue(released.wait(2), "worker handler still blocked")

    def test_replacement_before_exposure_rejected(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        identity = runtime.verify_inventory(database)
        database.rename(root / "original.db")
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        self.assertNotEqual(runtime.verify_inventory(database), identity)
        with mock.patch.object(grpc, "server") as factory:
            with self.assertRaises(ValueError):
                runtime.expose(
                    "127.0.0.1:36547", {"controllerSHA256": "a" * 64}, mock.Mock(), database, identity
                )
            factory.assert_not_called()

    def test_secure_start_failure_waits_for_shutdown(self):
        bundle = dict(controllerSHA256="a" * 64, serverKey="key", serverCert="cert", clientCA="ca")
        with mock.patch.object(grpc, "server") as factory, mock.patch.object(
            grpc, "ssl_server_credentials"
        ), mock.patch.object(runtime, "verify_inventory", return_value="identity"):
            server = factory.return_value
            failure = RuntimeError("failure after secure bind")
            server.start.side_effect = failure
            with self.assertRaises(RuntimeError) as caught:
                runtime.expose("127.0.0.1:36547", bundle, mock.Mock(), "db", "identity")
            self.assertIs(caught.exception, failure)
            server.add_secure_port.assert_called_once()
            server.stop.assert_called_once_with(0)
            server.stop.return_value.wait.assert_called_once_with()
