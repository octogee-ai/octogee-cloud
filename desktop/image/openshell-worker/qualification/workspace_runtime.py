"""Workspace-only TEST adapter for a private, compute-disabled OpenShell gateway."""

import concurrent.futures
import contextlib
import datetime as dt
import fcntl
from ipaddress import IPv4Address, IPv4Network
import re
import os
import stat
import sqlite3
import runpy
from pathlib import Path
import subprocess
import time
from urllib.parse import quote

import grpc
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

import openshell_pb2 as api
from workspace_driver import InventoryPin, private_file, private_store, sidecars, start_driver, verify_inventory

METHODS = (
    "GetCurrentUser",
    "GetWorkspace",
    "ListWorkspaces",
    "ListWorkspaceMembers",
    "ListSandboxes",
    "CreateWorkspace",
    "DeleteWorkspace",
    "AddWorkspaceMember",
    "RemoveWorkspaceMember",
)
MANAGED = re.compile(r"ocw-[a-f0-9]{15}")
PREFIX = "/openshell.v1.OpenShell/"
OPTIONS = (
    ("grpc.max_receive_message_length", 1 << 20),
    ("grpc.max_send_message_length", 1 << 20),
    ("grpc.so_reuseport", 0),
)


def allowed(method, req):
    if method in ("GetCurrentUser", "ListWorkspaces", "GetWorkspace", "ListWorkspaceMembers"):
        return True
    if method == "CreateWorkspace":
        labels = dict(req.labels)
        return bool(
            MANAGED.fullmatch(req.name)
            and set(labels) == {"owner", "gateway", "placement", "epoch"}
            and labels["owner"] == req.name
            and re.fullmatch(r"shared-[a-z0-9]{1,56}", labels["gateway"])
            and re.fullmatch(r"[1-9][0-9]{0,19}", labels["epoch"])
            and re.fullmatch(r"[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?", labels["placement"])
        )
    if method == "DeleteWorkspace":
        return bool(MANAGED.fullmatch(req.name))
    if method not in ("ListSandboxes", "AddWorkspaceMember", "RemoveWorkspaceMember"):
        return False
    if not MANAGED.fullmatch(req.workspace_scope.workspace):
        return False
    if method == "ListSandboxes":
        return not req.label_selector
    return bool(
        re.fullmatch(r"octo-session-[0-9a-f]{40}", req.principal_subject)
        and (method == "RemoveWorkspaceMember" or req.role == api.WORKSPACE_ROLE_USER)
    )


def public_method(method, channel, pin, database, identity, *, sentinel=None, validity=None, check=None):
    rpc = channel.unary_unary(PREFIX + method)
    message = getattr(api, method + "Request")

    def invoke(req, ctx):
        certs = ctx.auth_context().get("x509_pem_cert", [])
        if len(certs) != 1:
            ctx.abort(grpc.StatusCode.PERMISSION_DENIED, "client identity mismatch")
        leaf = x509.load_pem_x509_certificate(certs[0])
        if leaf.fingerprint(hashes.SHA256()).hex() != pin:
            ctx.abort(grpc.StatusCode.PERMISSION_DENIED, "client identity mismatch")
        if validity is not None:
            start = max(validity[0], leaf.not_valid_before_utc)
            end = min(validity[1], leaf.not_valid_after_utc)

        def check_credentials():
            if validity is not None and not start <= dt.datetime.now(dt.timezone.utc) < end:
                ctx.abort(grpc.StatusCode.PERMISSION_DENIED, "expired identity")

        check_credentials()
        if not allowed(method, req):
            ctx.abort(grpc.StatusCode.PERMISSION_DENIED, "outside workspace scope")
        # Re-encode parsed messages, forward neither unknown fields nor
        # caller-supplied credentials, headers, scopes or method strings.
        req.DiscardUnknownFields()
        def budget():
            remaining = ctx.time_remaining()
            if not ctx.is_active() or (remaining is not None and remaining <= 0):
                ctx.abort(grpc.StatusCode.DEADLINE_EXCEEDED, "deadline exceeded")
            # The main thread may be asleep in wait_for_termination.
            # Recheck the signal flag here and again at dispatch, after
            # inventory reads and encoding, before a mutation can start.
            if check is not None:
                try:
                    check()
                except InterruptedError:
                    ctx.abort(grpc.StatusCode.UNAVAILABLE, "worker stopping")
            return remaining

        budget()
        try:
            if verify_inventory(database, context=ctx, sentinel=sentinel) != identity:
                raise ValueError("inventory changed")
            raw = req.SerializeToString()
            # Refresh both checks after all blocking work. Sample cancellation
            # last so a shutdown during the clock check also fences dispatch.
            check_credentials()
            remaining = budget()
            call = rpc.future(raw, timeout=min(8, remaining or 8))
            # The controller can disconnect between dispatch and registration.
            # Cancellation cannot roll back an already committed mutation.
            if not ctx.add_callback(call.cancel):
                call.cancel()
                ctx.abort(grpc.StatusCode.CANCELLED, "controller cancelled")
            return call.result()
        except grpc.FutureCancelledError:
            ctx.abort(grpc.StatusCode.CANCELLED, "controller cancelled")
        except grpc.RpcError as err:
            ctx.abort(err.code(), "workspace operation failed")
        except ValueError:
            budget()
            ctx.abort(grpc.StatusCode.UNAVAILABLE, "inventory unavailable")

    return grpc.unary_unary_rpc_method_handler(invoke, request_deserializer=message.FromString)


def require_worker_route(ip, address):
    subnet = IPv4Network("10.128.0.0/20")
    if address != ip + ":17670" or not subnet[2] <= IPv4Address(ip) <= subnet[-3]:
        raise ValueError("worker address mismatch")


def expose(address, bundle, channel, database, identity, *, validity=None, check=None):
    pin = bundle["controllerSHA256"]
    if not re.fullmatch("[a-f0-9]{64}", pin):
        raise ValueError("invalid controller pin")
    sentinel = None
    if validity is not None or "sentinelId" in bundle:
        sentinel = (bundle["sentinelName"], bundle["sentinelId"])
    if validity is None and address != "127.0.0.1:36547":
        raise ValueError("qualification is loopback only")
    if validity is not None:
        require_worker_route(bundle["address"], address)
        if check is None:
            raise ValueError("worker listener requires a shutdown guard")
        check()
    if verify_inventory(database, sentinel=sentinel) != identity:
        raise ValueError("workspace store replaced before exposure")
    methods = {k: public_method(k, channel, pin, database, identity, sentinel=sentinel, validity=validity, check=check)
               for k in METHODS}
    server = grpc.server(
        concurrent.futures.ThreadPoolExecutor(max_workers=3), options=OPTIONS, maximum_concurrent_rpcs=3
    )
    try:
        server.add_generic_rpc_handlers(
            (grpc.method_handlers_generic_handler("openshell.v1.OpenShell", methods),)
        )
        creds = grpc.ssl_server_credentials(
            ((bundle["serverKey"].encode(), bundle["serverCert"].encode()),),
            root_certificates=bundle["clientCA"].encode(),
            require_client_auth=True,
        )
        if not server.add_secure_port(address, creds):
            raise RuntimeError("listener unavailable")
        server.start()
    except BaseException:
        server.stop(0).wait()
        raise
    return server


def local_credentials(tls, subject):
    # The internal CA exists for one process lifetime on the private temporary directory.
    ca = (tls / "ca.crt").read_bytes()
    issuer = x509.load_pem_x509_certificate(ca)
    signing = serialization.load_pem_private_key((tls / "ca.key").read_bytes(), password=None)
    key = ec.generate_private_key(ec.SECP256R1())
    now = dt.datetime.now(dt.timezone.utc)
    cert = (
        x509.CertificateBuilder()
        .subject_name(
            x509.Name(
                [
                    x509.NameAttribute(NameOID.COMMON_NAME, subject),
                    x509.NameAttribute(NameOID.ORGANIZATIONAL_UNIT_NAME, "operator"),
                ]
            )
        )
        .issuer_name(issuer.subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - dt.timedelta(minutes=1))
        .not_valid_after(issuer.not_valid_after_utc)
        .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True)
        .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.CLIENT_AUTH]), critical=False)
        .sign(signing, hashes.SHA256())
    )
    return grpc.ssl_channel_credentials(
        ca,
        key.private_bytes(
            serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()
        ),
        cert.public_bytes(serialization.Encoding.PEM),
    )


def generate_certs(binary, tls, env, inherited, check):
    check()
    deadline = time.monotonic() + 15
    proc = subprocess.Popen(
        [binary, "generate-certs", "--output-dir", tls, "--server-san", "127.0.0.1"],
        env=env, pass_fds=inherited, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )
    try:
        while proc.poll() is None:
            check()
            if time.monotonic() >= deadline:
                raise subprocess.TimeoutExpired(proc.args, 15)
            time.sleep(0.05)
        check()
        if proc.returncode:
            raise subprocess.CalledProcessError(proc.returncode, proc.args)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=2)


def stop_gateway(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            proc.kill()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired as exc:
                raise TimeoutError("gateway failed to stop") from exc


def wait_checked(future, check, timeout, failure):
    deadline = time.monotonic() + timeout
    try:
        while True:
            check()
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(failure)
            try:
                result = future.result(timeout=min(0.1, remaining))
            except grpc.FutureTimeoutError:
                continue
            check()
            return result
    finally:
        future.cancel()


def wait_ready(channel, check):
    wait_checked(grpc.channel_ready_future(channel), check, 15, "gateway failed to become ready")


def pending_path(database, identity):
    # The device number can change on reattachment. The marker shares
    # the database directory and must be on the same current filesystem.
    return database.with_name(f".{database.name}.initializing-{identity[1]}")


def pending_identity(marker, device):
    try:
        info = marker.lstat()
    except FileNotFoundError:
        return None
    if info.st_dev != device or not private_file(info) or info.st_size:
        raise FileExistsError("invalid provisioning marker")
    return info.st_dev, info.st_ino


def recover_store(database, identity):
    # Recover hot rollback journals under the exclusive volume lease before
    # opening a read-only snapshot. Never create a missing store.
    info, files = private_store(database)
    if (info.st_dev, info.st_ino) != identity:
        raise ValueError("gateway store changed before recovery")
    if "-journal" not in files:
        return
    try:
        with contextlib.closing(sqlite3.connect(database.as_uri() + "?mode=rw", uri=True, timeout=0.25)) as db:
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA schema_version").fetchone()
    except sqlite3.Error as exc:
        raise ValueError("gateway recovery failed") from exc
    after, _ = private_store(database)
    if not os.path.samestat(info, after):
        raise ValueError("gateway store changed during recovery")


def interrupted(database, identity):
    # Resume migrations only for our own unfinished bootstrap, never an inventory.
    if pending_identity(pending_path(database, identity), identity[0]) is None:
        return False
    try:
        recover_store(database, identity)
        with contextlib.closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=0.25)) as db:
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA query_only=ON")
            db.execute("BEGIN")
            objects = db.execute("SELECT type FROM sqlite_schema WHERE name='objects' COLLATE NOCASE").fetchone()
            if objects is None:
                # SQLite may have created only the header or migration ledger.
                return not db.execute("""SELECT 1 FROM sqlite_schema WHERE name NOT IN
                    ('_sqlx_migrations','sqlite_sequence','sqlite_autoindex__sqlx_migrations_1') LIMIT 1""").fetchone()
            columns = {row[1] for row in db.execute("PRAGMA table_xinfo(objects)")}
            return (objects == ("table",) and {"id", "object_type", "name", "payload"} <= columns
                    and not db.execute("SELECT 1 FROM objects LIMIT 1").fetchone())
    except (ValueError, sqlite3.Error):
        return False


if Path(__file__).parent.parent == Path("/proc/self/fd"):
    from worker import rollback_ops
else:
    rollback_ops = runpy.run_path(str(Path(__file__).resolve().parents[1] / "rollback.py"))


def rollback_store(database, identity, parent=None, private=None):
    def matches(info):
        # A failed fchmod can leave a newly created reservation with
        # owner bits masked. Never discard data or a replacement inode.
        return ((info.st_dev, info.st_ino) == identity and stat.S_ISREG(info.st_mode)
                and info.st_size == 0 and info.st_nlink == 1 and info.st_uid == os.geteuid()
                and not stat.S_IMODE(info.st_mode) & ~0o600 and not any(sidecars(database)))

    if parent is not None:
        return rollback_ops["discard"](parent, database.name, matches, os.unlink, private, database.name)
    parent = os.open(database.parent, os.O_RDONLY | os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        with rollback_ops["workspace"](parent, adjust_mask=False) as (scratch, _):
            return rollback_ops["discard"](parent, database.name, matches, os.unlink, scratch)
    finally:
        os.close(parent)


def sync_parent(path):
    fd = os.open(path.parent, os.O_RDONLY | os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def reserve(database, rollback, lifetime=None):
    fd = os.open(database, os.O_RDWR | os.O_NOFOLLOW | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        info = os.fstat(fd)
        if rollback is not None:
            rollback(database, (info.st_dev, info.st_ino))
        os.fchmod(fd, 0o600)
        return fd
    except BaseException:
        if lifetime is None:
            os.close(fd)
        else:
            lifetime.callback(os.close, fd)
        raise


def prepare_store(database, provision, rollback=None, lifetime=None):
    pin = InventoryPin()
    created = False
    if provision:
        if not os.path.lexists(database) and any(sidecars(database)):
            raise FileExistsError("existing SQLite sidecar")
        try:
            fd = reserve(database, rollback, lifetime)
            created = True
        except FileExistsError:
            if not private_file(database.lstat()):
                raise
            fd = os.open(database, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)
    else:
        try:
            fd = os.open(database, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        except OSError as exc:
            raise ValueError("workspace inventory unavailable") from exc
    try:
        info = os.fstat(fd)
        if not private_file(info) or not os.path.samestat(info, database.lstat()):
            raise ValueError("invalid private gateway store")
        pin.identity = info.st_dev, info.st_ino
        if not provision:
            recover_store(database, pin.identity)
            pin.verify(database)
        elif info.st_size or any(sidecars(database)):
            if created or not interrupted(database, pin.identity):
                raise FileExistsError("gateway store is not an interrupted bootstrap")
        return pin
    finally:
        if lifetime is None:
            os.close(fd)
        else:
            lifetime.callback(os.close, fd)


def begin_bootstrap(database, identity, rollback, lifetime=None):
    info = database.lstat()
    if (info.st_dev, info.st_ino) != identity or not private_file(info):
        raise ValueError("gateway store changed during bootstrap")
    marker = pending_path(database, identity)
    if pending_identity(marker, identity[0]) is None:
        fd = reserve(marker, rollback, lifetime)
        try:
            os.fsync(fd)
        finally:
            if lifetime is None:
                os.close(fd)
            else:
                lifetime.callback(os.close, fd)
    sync_parent(marker)


def finish_bootstrap(database, identity):
    marker = pending_path(database, identity)
    current = pending_identity(marker, identity[0])
    if current is not None:
        if not rollback_store(marker, current):
            raise ValueError("provisioning marker changed")
        sync_parent(marker)


@contextlib.contextmanager
def gateway(binary, private, state, worker, *, provision=False, check=lambda: None, inherited=(), sentinel=None):
    with contextlib.ExitStack() as stack:
        tls = private / "tls"
        socket = private / "driver.sock"
        database = state / "gateway.db"
        env = dict(
            HOME=str(private),
            XDG_CONFIG_HOME=str(private / "xdg"),
            TMPDIR=str(private),
            OPENSHELL_STATE_DIR=str(private),
            OPENSHELL_LOCAL_TLS_DIR=str(tls),
            OPENSHELL_ENABLE_MTLS_AUTH="true",
            OPENSHELL_ENABLE_OPERATOR_AUTH="true",
        )
        generate_certs(binary, tls, env, inherited, check)
        check()
        subject = "openshell-pool-" + worker
        credentials = local_credentials(tls, subject)
        # Hold the inode even if its name disappears. Close after rollback
        # or, once launched, after the driver and gateway have exited.
        lifetime = stack.enter_context(contextlib.ExitStack())
        # Serialize cooperating launchers for the whole gateway lifetime.
        # SQLite opens by name and needs its sidecars next to the database.
        parent = os.open(state, os.O_RDONLY | os.O_NOFOLLOW | os.O_DIRECTORY)
        lifetime.callback(os.close, parent)
        fcntl.flock(parent, fcntl.LOCK_EX | fcntl.LOCK_NB)
        staging = stack.enter_context(contextlib.ExitStack())
        scratch = None
        if provision:
            # Reserve cleanup capacity before either file can consume the
            # last descriptor. Release the empty scratch space after spawn.
            scratch, _ = staging.enter_context(rollback_ops["workspace"](parent, adjust_mask=False))
        rollback = stack.enter_context(contextlib.ExitStack())

        def register(path, identity):
            rollback.callback(rollback_store, path, identity, parent, scratch)

        store = prepare_store(database, provision, register, lifetime)
        if sentinel is not None and verify_inventory(database, sentinel=sentinel) != store.identity:
            raise ValueError("sentinel store replaced before restart")
        driver = start_driver(socket, database, pin=store)
        stack.callback(lambda: driver.stop(0).wait())
        check()
        if provision:
            begin_bootstrap(database, store.identity, register, lifetime)
            check()
        # Driver setup can take time. Reject a changed path before the
        # gateway gets an opportunity to migrate or initialize a new file.
        current, _ = private_store(database)
        if (not os.path.samestat(os.fstat(parent), state.lstat())
                or (current.st_dev, current.st_ino) != store.identity):
            raise ValueError("gateway store changed before launch")
        proc = subprocess.Popen(
            [
                binary,
                "--bind-address",
                "127.0.0.1",
                "--port",
                "36546",
                "--health-port",
                "0",
                "--metrics-port",
                "0",
                "--compute-driver",
                "workspaces",
                "--compute-driver-socket",
                socket,
                "--db-url",
                f"sqlite:{quote(str(database), safe='/')}?mode=rw",
            ],
            env=env,
            pass_fds=inherited,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        stack.callback(stop_gateway, proc)
        rollback.pop_all()
        staging.close()
        channel = grpc.secure_channel("127.0.0.1:36546", credentials, options=OPTIONS)
        stack.callback(channel.close)
        wait_ready(channel, check)
        identify = channel.unary_unary(
            PREFIX + "GetCurrentUser", response_deserializer=api.GetCurrentUserResponse.FromString
        )
        check()
        identity = wait_checked(identify.future(b"", timeout=5), check, 5, "gateway identity timed out")
        if (
            identity.subject != subject
            or "operator" not in identity.roles
            or identity.identity_provider != "mtls"
        ):
            raise ValueError("incorrect local operator")
        store_identity = store.verify(database)
        finish_bootstrap(database, store.identity)
        check()
        yield channel, proc, store_identity
