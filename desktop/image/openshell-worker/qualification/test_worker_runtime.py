"""Exercise the real bootstrap boundary without metadata or deployment."""
from contextlib import closing, contextmanager, redirect_stdout
from concurrent.futures import ThreadPoolExecutor
import datetime as dt
import fcntl
import io
import json
import os
from pathlib import Path
import runpy
import select
import signal
import sqlite3
import subprocess
import sys
import tempfile
from threading import Timer
import time
from unittest import TestCase, mock, skipUnless

from cryptography.hazmat.primitives import hashes
import grpc
import datamodel_pb2 as model
import workspace_driver
import workspace_runtime as runtime
import worker_runtime
from test_worker import certificate, pem
from test_workspace_driver import SCHEMA


def workspace(label, identifier):
    row = model.Workspace()
    row.metadata.name, row.metadata.id = label, identifier
    row.status.phase = model.WORKSPACE_PHASE_ACTIVE
    return row


def seed_default(db):
    db.executescript(SCHEMA)
    db.execute("UPDATE objects SET payload=?", (workspace("default", "default-id").SerializeToString(),))


def seed_marker(db):
    marker = workspace("inventory-marker", "stable-id")
    db.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                  VALUES('stable-id','workspace','inventory-marker',?,0,0)""", (marker.SerializeToString(),))


def check_fixture_runtime():
    expected = Path(__file__).parent
    if os.environ.get("PACKAGE_FIXTURE") == "1":
        expected = Path.cwd() / "runtime"
    for module in (worker_runtime, runtime, workspace_driver):
        if Path(module.__file__).resolve().parent != expected.resolve():
            raise AssertionError(f"unexpected fixture module {module.__file__}")


def hold_marker(database):
    check_fixture_runtime()
    # The gateway stays alive until the test closes its pipe, including
    # after an abrupt initializer exit. Bound its lifetime if a test dies.
    signal.alarm(20)
    with closing(sqlite3.connect(database, isolation_level=None)) as db:
        seed_default(db)
        seed_marker(db)
        while True:
            os.write(1, b"R")
            if not os.read(0, 1):
                return


def launch_initializer(root):
    check_fixture_runtime()

    def gateway(binary, private, state, worker_id, *, provision, check, inherited=()):
        database = state / "gateway.db"
        runtime.prepare_store(database, provision)
        subprocess.run([sys.executable, "-BP", "-c",
                        "from test_worker_runtime import hold_marker, sys; hold_marker(sys.argv[1])", database],
                       pass_fds=inherited, check=True, timeout=25)
        raise RuntimeError("gateway exited before initializer was killed")

    worker_runtime.worker.STATE = root
    worker_runtime.binding = lambda data: {"worker": "alpha"}
    runtime.gateway = gateway
    worker_runtime.initialize(root, "alpha", "inventory-marker", check=lambda: None)


class OfflineInitialization(TestCase):
    def test_signal_during_publication_sync_preserves_success(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        data = root / "data"
        staging = data / ".preparing-inventory-marker"
        staging.mkdir(mode=0o700, parents=True)
        database = staging / "gateway.db"
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database, isolation_level=None)) as db:
            seed_default(db)
            seed_marker(db)
        self.enterContext(mock.patch.object(worker_runtime.worker, "STATE", root))
        self.enterContext(mock.patch.object(worker_runtime, "binding", return_value={"worker": "alpha"}))
        published = data / "realm-stable-id"
        sync = os.fsync

        def interrupt(fd):
            if published.exists() and os.path.samestat(os.fstat(fd), data.stat()):
                signal.raise_signal(signal.SIGTERM)
            sync(fd)

        with (worker_runtime.cancellation() as check, mock.patch.object(os, "fsync", interrupt),
              redirect_stdout(io.StringIO()) as output):
            worker_runtime.initialize(root, "alpha", "inventory-marker", check=check, recover=True)
            with self.assertRaises(worker_runtime.Stopping):
                check()
        self.assertEqual(os.listdir(data), [published.name])
        self.assertEqual(json.loads(output.getvalue()), {"sentinelName": "inventory-marker", "sentinelId": "stable-id"})

    def test_orphan_gateway_keeps_recovery_fenced(self):
        check_fixture_runtime()
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        data = root / "data"
        data.mkdir(mode=0o700)
        self.enterContext(mock.patch.object(worker_runtime.worker, "STATE", root))
        self.enterContext(mock.patch.object(worker_runtime, "binding", return_value={"worker": "alpha"}))
        args = (root, "alpha", "inventory-marker")
        # Keep the package-first PYTHONPATH and the fixture working directory
        # through both execs. -P drops discovery's implicit worker directory.
        tests = Path(__file__).resolve().parent
        paths = [os.environ.get("PYTHONPATH"), str(tests), str(tests.parent)]
        proc = subprocess.Popen(
            [sys.executable, "-BP", "-c",
             "from test_worker_runtime import launch_initializer, Path, sys; launch_initializer(Path(sys.argv[1]))", root],
            env=dict(os.environ, PYTHONPATH=os.pathsep.join(filter(None, paths))),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0)

        def ready():
            self.assertTrue(select.select([proc.stdout], [], [], 5)[0])
            self.assertEqual(proc.stdout.read(1), b"R")

        try:
            ready()
            proc.kill()
            self.assertEqual(proc.wait(timeout=5), -signal.SIGKILL)
            proc.stdin.write(b"?")
            ready()
            with self.assertRaises(BlockingIOError):
                worker_runtime.initialize(*args, check=lambda: None, recover=True)
            self.assertEqual(os.listdir(data), [".preparing-inventory-marker"])
        finally:
            proc.stdin.close()
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)
            with proc.stdout:
                self.assertTrue(select.select([proc.stdout], [], [], 5)[0])
                self.assertEqual(proc.stdout.read(1), b"")
        # Kernel teardown can close stdout before releasing the directory.
        deadline = time.monotonic() + 3
        with worker_runtime.worker.directory(data) as fd:
            while True:
                try:
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    break
                except BlockingIOError:
                    self.assertLess(time.monotonic(), deadline, "orphan still holds the directory")
                    time.sleep(0.01)
        with redirect_stdout(io.StringIO()) as output:
            worker_runtime.initialize(*args, check=lambda: None, recover=True)
        self.assertEqual(json.loads(output.getvalue())["sentinelId"], "stable-id")

    def test_interrupted_marker_creation_only_recovers_an_initial_inventory(self):
        name = "inventory-marker"

        @contextmanager
        def gateway(binary, private, state, worker_id, *, provision, check, inherited=()):
            database = state / "gateway.db"
            pin = runtime.prepare_store(database, provision)
            with closing(sqlite3.connect(database, isolation_level=None)) as db:
                if provision:
                    seed_default(db)

                def response(timeout):
                    if fault.endswith("after") or fault in ("teardown", ""):
                        seed_marker(db)
                    if fault.startswith("timeout"):
                        raise TimeoutError
                    if fault.startswith("cancel"):
                        signal.raise_signal(signal.SIGTERM)
                    return runtime.api.CreateWorkspaceResponse(workspace=workspace(name, "stable-id"))

                channel, proc = mock.Mock(), mock.Mock()
                channel.unary_unary.return_value.future.return_value.result.side_effect = response
                proc.poll.return_value = None
                yield channel, proc, pin.identity
                if fault == "teardown":
                    signal.raise_signal(signal.SIGTERM)

        self.enterContext(mock.patch.object(runtime, "gateway", gateway))
        self.enterContext(mock.patch.object(worker_runtime, "binding", return_value={"worker": "alpha"}))
        for case in ("timeout-before", "cancel-before", "timeout-after", "cancel-after", "teardown"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as tmp, \
                    mock.patch.object(worker_runtime.worker, "STATE", Path(tmp)):
                data = Path(tmp) / "data"
                data.mkdir(mode=0o700)
                args = (Path(tmp), "alpha", name)
                fault = case
                with worker_runtime.cancellation() as check, redirect_stdout(io.StringIO()) as output, self.assertRaises(
                    TimeoutError if case.startswith("timeout") else worker_runtime.Stopping
                ):
                    worker_runtime.initialize(*args, check=check)
                # Failures leave no published database and preserve the staged inode.
                self.assertEqual(os.listdir(data), [".preparing-" + name])
                self.assertEqual(output.getvalue(), "")
                pending = data / (".preparing-" + name) / "gateway.db"
                original = pending.stat()
                fault = ""
                if case.endswith("after"):
                    # A committed marker needs no RPC on recovery. Cancel on
                    # the last directory sync before it would become visible.
                    sync = os.fsync
                    staging = pending.parent.stat()

                    def interrupt(fd):
                        sync(fd)
                        if os.path.samestat(os.fstat(fd), staging):
                            signal.raise_signal(signal.SIGTERM)

                    with (worker_runtime.cancellation() as check, mock.patch.object(os, "fsync", interrupt),
                          redirect_stdout(io.StringIO()) as output, self.assertRaises(worker_runtime.Stopping)):
                        worker_runtime.initialize(*args, check=check, recover=True)
                    self.assertEqual(os.listdir(data), [pending.parent.name])
                    self.assertEqual(output.getvalue(), "")
                    self.assertTrue(os.path.samestat(original, pending.stat()))
                with self.assertRaises(ValueError):
                    worker_runtime.initialize(Path(tmp), "alpha", "other-marker", check=lambda: None, recover=True)
                with closing(sqlite3.connect(pending, isolation_level=None)) as db:
                    db.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                                   VALUES('unknown','workspace','unexpected',X'00',0,0)""")
                    with self.assertRaises(ValueError):
                        worker_runtime.initialize(*args, check=lambda: None, recover=True)
                    self.assertEqual(db.execute("DELETE FROM objects WHERE id='unknown'").rowcount, 1)
                for attempt in range(2):
                    with redirect_stdout(io.StringIO()) as output:
                        worker_runtime.initialize(*args, check=lambda: None, recover=True)
                    self.assertEqual(json.loads(output.getvalue()), {"sentinelName": name, "sentinelId": "stable-id"})
                published = data / "realm-stable-id/gateway.db"
                self.assertTrue(os.path.samestat(original, published.stat()))
                with closing(sqlite3.connect(published, isolation_level=None)) as db:
                    db.execute("DELETE FROM objects WHERE id='stable-id'")
                    with self.assertRaises(ValueError):
                        worker_runtime.initialize(*args, check=lambda: None, recover=True)
                    self.assertEqual(db.execute("SELECT id FROM objects").fetchall(), [("default-id",)])


class Inventory(TestCase):
    def mutation(self):
        leaf, _ = certificate("pinned")
        channel = mock.Mock()
        database = Path(self.enterContext(tempfile.TemporaryDirectory())) / "gateway.db"
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database)) as db:
            db.executescript(SCHEMA)
        identity = runtime.verify_inventory(database)
        ctx = mock.Mock(spec=grpc.ServicerContext)
        ctx.time_remaining.return_value = 5
        ctx.auth_context.return_value = {"x509_pem_cert": [pem(leaf).encode()]}
        ctx.abort.side_effect = PermissionError
        req = runtime.api.DeleteWorkspaceRequest(name="ocw-123456789abcdef")
        return channel, leaf, database, identity, ctx, req

    def test_shutdown_fences_mutations_before_supervisor_wakes(self):
        channel, leaf, database, identity, ctx, req = self.mutation()
        with worker_runtime.cancellation() as check:
            rpc = runtime.public_method("DeleteWorkspace", channel, leaf.fingerprint(hashes.SHA256()).hex(),
                                        database, identity, check=check)
            forward = channel.unary_unary.return_value.future
            rpc.unary_unary(req, ctx)
            forward.assert_called_once_with(req.SerializeToString(), timeout=5)
            # Simulate the main thread waiting on listener termination. No
            # supervision poll can withdraw this listener before the call.
            signal.raise_signal(signal.SIGTERM)
            with self.assertRaises(PermissionError):
                rpc.unary_unary(req, ctx)
        ctx.abort.assert_called_once_with(grpc.StatusCode.UNAVAILABLE, "worker stopping")
        forward.assert_called_once()

    def test_sigterm_after_listener_ready_exits_cleanly_only_if_teardown_succeeds(self):
        _, _, database, identity, _, _ = self.mutation()
        for failure in (None, OSError("listener teardown failed")):
            with self.subTest(failure=failure), worker_runtime.cancellation() as check:
                listener = mock.Mock()

                def stop_while_waiting(timeout):
                    self.assertEqual(listener.wait_for_termination.call_count, 1)
                    signal.raise_signal(signal.SIGTERM)
                    return True

                listener.wait_for_termination.side_effect = stop_while_waiting
                listener.stop.return_value.wait.side_effect = failure
                if failure:
                    with self.assertRaisesRegex(OSError, "listener teardown failed"):
                        worker_runtime.supervise(listener, check, database, identity, None)
                else:
                    self.assertIsNone(worker_runtime.supervise(listener, check, database, identity, None))
                listener.stop.assert_called_once_with(0)
                listener.stop.return_value.wait.assert_called_once()

    def test_cancellation_during_credential_recheck(self):
        for cause in ("shutdown", "disconnect", "deadline"):
            with self.subTest(cause=cause), worker_runtime.cancellation() as check:
                channel, leaf, database, identity, ctx, req = self.mutation()
                validity = leaf.not_valid_before_utc, leaf.not_valid_after_utc
                rpc = runtime.public_method("DeleteWorkspace", channel, leaf.fingerprint(hashes.SHA256()).hex(),
                                            database, identity, validity=validity, check=check)
                now = dt.datetime.now(dt.timezone.utc)
                with mock.patch.object(runtime.dt, "datetime", wraps=dt.datetime) as clock:
                    def interrupt(*_):
                        if clock.now.call_count == 2:
                            if cause == "shutdown":
                                signal.raise_signal(signal.SIGTERM)
                            elif cause == "disconnect":
                                ctx.is_active.return_value = False
                            else:
                                ctx.time_remaining.return_value = 0
                        return now

                    clock.now.side_effect = interrupt
                    with self.assertRaises(PermissionError):
                        rpc.unary_unary(req, ctx)
                expected = grpc.StatusCode.UNAVAILABLE if cause == "shutdown" else grpc.StatusCode.DEADLINE_EXCEEDED
                ctx.abort.assert_called_once_with(expected, mock.ANY)
                channel.unary_unary.return_value.future.assert_not_called()

    def test_expiry_during_inventory_stops_dispatch(self):
        verify = runtime.verify_inventory
        for expires in ("controller", "chain"):
            with self.subTest(expires=expires):
                channel, leaf, database, identity, ctx, req = self.mutation()
                # Only the selected credential reaches its exclusive expiry
                # while the request is waiting on the SQLite snapshot.
                leaf_end = leaf.not_valid_after_utc
                delta = dt.timedelta(seconds=10)
                chain_end = leaf_end + delta if expires == "controller" else leaf_end - delta
                cutoff = min(leaf_end, chain_end)
                validity = (leaf.not_valid_before_utc, chain_end)
                rpc = runtime.public_method("DeleteWorkspace", channel, leaf.fingerprint(hashes.SHA256()).hex(),
                                            database, identity, validity=validity)
                with mock.patch.object(runtime.dt, "datetime", wraps=dt.datetime) as clock:
                    clock.now.return_value = cutoff - dt.timedelta(milliseconds=1)

                    def delayed(*args, **kwargs):
                        result = verify(*args, **kwargs)
                        clock.now.return_value = cutoff
                        return result

                    with mock.patch.object(runtime, "verify_inventory", side_effect=delayed) as snapshot:
                        with self.assertRaises(PermissionError):
                            rpc.unary_unary(req, ctx)
                        snapshot.assert_called_once()
                ctx.abort.assert_called_once_with(grpc.StatusCode.PERMISSION_DENIED, "expired identity")
                channel.unary_unary.return_value.future.assert_not_called()

    def test_listener_rejects_non_worker_routes_before_opening_storage(self):
        now = dt.datetime.now(dt.timezone.utc)
        validity = now, now + dt.timedelta(hours=1)
        bundle = dict(controllerSHA256="a" * 64, sentinelName="inventory-marker", sentinelId="expected-id")
        for ip in ("0.0.0.0", "127.0.0.1", "10.128.0.1", "10.128.15.254", "10.128.16.0", "worker.invalid"):
            with self.subTest(ip=ip), self.assertRaises(ValueError):
                runtime.expose(ip + ":17670", bundle | {"address": ip}, None, None, None,
                               validity=validity, check=lambda: None)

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
                # A broken indefinite wait must fail this test, never wedge it.
                watchdog = Timer(4, server.stop, args=(0,))
                watchdog.start()
                try:
                    ticks = 0

                    def drift():
                        nonlocal ticks
                        ticks += 1
                        if ticks == 1:
                            return
                        result = conn.execute("DELETE FROM objects WHERE id=?", (sentinel[1],))
                        self.assertEqual(result.rowcount, 1, "lost sentinel did not withdraw listener")

                    with self.assertRaisesRegex(ValueError, "sentinel"):
                        worker_runtime.supervise(server, drift, db, identity, sentinel)
                    self.assertEqual(ticks, 2)
                    self.assertFalse(server.wait_for_termination(timeout=1))
                finally:
                    watchdog.cancel()
                    watchdog.join(1)
                    server.stop(0).wait()


@skipUnless(hasattr(os, "memfd_create"), "Linux sealed bootstrap")
class Handoff(TestCase):
    @skipUnless(sys.platform == "linux", "Linux descriptor paths")
    def test_gateway_keeps_verified_directory_after_rename(self):
        base = Path(self.enterContext(tempfile.TemporaryDirectory()))
        runtime = base / "runtime"
        runtime.mkdir()
        (runtime / "worker_runtime.py").write_bytes(Path(worker_runtime.__file__).read_bytes())
        (runtime / "openshell-gateway").write_text("print('verified')")
        package = os.open(runtime, os.O_RDONLY | os.O_DIRECTORY)
        self.addCleanup(os.close, package)
        loaded = runpy.run_path(f"/proc/self/fd/{package}/worker_runtime.py")
        runtime.rename(base / "retired")
        runtime.mkdir()
        (runtime / "openshell-gateway").write_text("print('replacement')")
        with tempfile.TemporaryFile() as data:
            output = subprocess.check_output(
                [sys.executable, "-IBS", loaded["BINARY"]],
                pass_fds=loaded["gateway_fds"](data.fileno()), timeout=10,
            )
        self.assertEqual(output, b"verified\n")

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
