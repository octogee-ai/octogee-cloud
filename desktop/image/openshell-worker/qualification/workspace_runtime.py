"""Workspace-only TEST adapter for a private, compute-disabled OpenShell gateway."""

import concurrent.futures
import contextlib
import datetime as dt
import re
import os
import stat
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
from workspace_driver import InventoryPin, start_driver, verify_inventory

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


def public_method(method, channel, pin, database, identity):
    rpc = channel.unary_unary(PREFIX + method)
    message = getattr(api, method + "Request")

    def invoke(req, ctx):
        certs = ctx.auth_context().get("x509_pem_cert", [])
        if (
            len(certs) != 1
            or x509.load_pem_x509_certificate(certs[0]).fingerprint(hashes.SHA256()).hex() != pin
        ):
            ctx.abort(grpc.StatusCode.PERMISSION_DENIED, "client identity mismatch")
        if not allowed(method, req):
            ctx.abort(grpc.StatusCode.PERMISSION_DENIED, "outside workspace scope")
        # Re-encode parsed messages, forward neither unknown fields nor
        # caller-supplied credentials, headers, scopes or method strings.
        req.DiscardUnknownFields()
        try:
            if verify_inventory(database) != identity:
                raise ValueError("inventory changed")
            remaining = ctx.time_remaining()
            if not ctx.is_active() or (remaining is not None and remaining <= 0):
                ctx.abort(grpc.StatusCode.DEADLINE_EXCEEDED, "deadline exceeded")
            call = rpc.future(req.SerializeToString(), timeout=min(8, remaining or 8))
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
            ctx.abort(grpc.StatusCode.UNAVAILABLE, "inventory unavailable")

    return grpc.unary_unary_rpc_method_handler(invoke, request_deserializer=message.FromString)


def expose(address, bundle, channel, database, identity):
    pin = bundle["controllerSHA256"]
    if not re.fullmatch("[a-f0-9]{64}", pin):
        raise ValueError("invalid controller pin")
    if address != "127.0.0.1:36547":
        raise ValueError("qualification is loopback only")
    if verify_inventory(database) != identity:
        raise ValueError("workspace store replaced before exposure")
    methods = {k: public_method(k, channel, pin, database, identity) for k in METHODS}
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
        env=env, pass_fds=inherited, stdout=subprocess.DEVNULL,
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


def wait_ready(channel, check):
    ready = grpc.channel_ready_future(channel)
    deadline = time.monotonic() + 15
    try:
        while True:
            check()
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("gateway failed to become ready")
            try:
                ready.result(timeout=min(0.1, remaining))
                check()
                return
            except grpc.FutureTimeoutError:
                continue
    finally:
        ready.cancel()


def has_sidecar(database):
    return any(os.path.lexists(str(database) + ext) for ext in ("-wal", "-shm", "-journal"))


def pristine(database, info):
    # A private, exclusively held volume may contain an empty reservation
    # from an interrupted first boot. Never reset initialized SQLite state.
    return (
        stat.S_ISREG(info.st_mode) and info.st_size == 0 and info.st_nlink == 1
        and info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o600
        and not has_sidecar(database)
    )


rollback_ops = runpy.run_path(str(Path(__file__).resolve().parents[1] / "rollback.py"))


def rollback_store(database, identity):
    def matches(info):
        return (info.st_dev, info.st_ino) == identity and pristine(database, info)

    parent = os.open(database.parent, os.O_RDONLY | os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        rollback_ops["discard"](parent, database.name, matches, os.unlink)
    finally:
        os.close(parent)


def prepare_store(database, provision, rollback=None, lifetime=None):
    pin = InventoryPin()
    if not provision:
        if lifetime is not None:
            fd = os.open(database, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            lifetime.callback(os.close, fd)
            info = os.fstat(fd)
            pin.identity = info.st_dev, info.st_ino
        pin.verify(database)
        return pin
    if has_sidecar(database):
        raise FileExistsError("existing SQLite sidecar")
    flags = os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK
    created = False
    try:
        fd = os.open(database, flags | os.O_CREAT | os.O_EXCL, 0o600)
        created = True
    except FileExistsError:
        if not pristine(database, database.lstat()):
            raise
        fd = os.open(database, flags)
    try:
        info = os.fstat(fd)
        if not pristine(database, info) or not os.path.samestat(info, database.lstat()):
            raise FileExistsError("not an empty private gateway store")
        pin.identity = info.st_dev, info.st_ino
        if created and rollback is not None:
            rollback.callback(rollback_store, database, pin.identity)
    finally:
        if lifetime is None:
            os.close(fd)
        else:
            lifetime.callback(os.close, fd)
    return pin


@contextlib.contextmanager
def gateway(binary, private, state, worker, *, provision=False, check=lambda: None, inherited=()):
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
        rollback = stack.enter_context(contextlib.ExitStack())
        store = prepare_store(database, provision, rollback, lifetime)
        driver = start_driver(socket, database, pin=store)
        stack.callback(lambda: driver.stop(0).wait())
        check()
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
        )
        stack.callback(stop_gateway, proc)
        rollback.pop_all()
        channel = grpc.secure_channel("127.0.0.1:36546", credentials, options=OPTIONS)
        stack.callback(channel.close)
        wait_ready(channel, check)
        identity = channel.unary_unary(
            PREFIX + "GetCurrentUser", response_deserializer=api.GetCurrentUserResponse.FromString
        )(b"", timeout=5)
        if (
            identity.subject != subject
            or "operator" not in identity.roles
            or identity.identity_provider != "mtls"
        ):
            raise ValueError("incorrect local operator")
        store_identity = store.verify(database)
        check()
        yield channel, proc, store_identity
