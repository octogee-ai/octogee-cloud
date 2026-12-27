"""OpenShell 0.1.12 namespace-only compute endpoint. Never owns workloads.

The gateway persists workspace and membership records. There is no external
namespace to allocate or destroy. All other compute methods retain the pinned
generated servicer's UNIMPLEMENTED responses, including create validation.
"""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import threading

import grpc
from google.protobuf.message import DecodeError
import compute_driver_pb2 as pb
import compute_driver_pb2_grpc as rpc
import datamodel_pb2 as model
import extension_pb2 as ext

_CONTRACT = "openshell.compute.contract"
_COLUMNS = (
    "id object_type name scope version status dedup_key hit_count payload "
    "created_at_ms updated_at_ms labels resource_version workspace"
).split()
_POLICY = {
    "allow_driver_config": False,
    "resource_admission": {
        "enabled": True,
        "required_labels": {
            "openshell.ai/sandbox-attachable": "true",
            "openshell.ai/sandbox-attachable-workspace": "${workspace}",
        },
    },
}


def private_file(info):
    return (stat.S_ISREG(info.st_mode) and info.st_nlink == 1
            and info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o600)


def sidecars(database):
    for ext in ("-wal", "-shm", "-journal"):
        path = Path(str(database) + ext)
        try:
            info = path.lstat()
        except FileNotFoundError:
            continue
        yield ext, info


def private_store(database):
    info = database.lstat()
    if not database.is_absolute() or not private_file(info):
        raise ValueError("invalid workspace store")
    files = dict(sidecars(database))
    if not all(private_file(item) and item.st_dev == info.st_dev for item in files.values()):
        raise ValueError("invalid workspace sidecar")
    return info, files


def verify_sentinel(db, name, expected):
    # Inspect the same WAL snapshot as the no-workloads proof. The indexed
    # columns and serialized record must agree with the external pin.
    rows = db.execute("""SELECT id, workspace, substr(payload,1,65537) FROM objects
        WHERE object_type='workspace' AND name=? LIMIT 2""", (name,)).fetchall()
    if len(rows) != 1 or rows[0][:2] != (expected, ""):
        raise ValueError("missing or replaced sentinel")
    payload = rows[0][2]
    if not isinstance(payload, bytes) or len(payload) > 65536:
        raise ValueError("invalid sentinel size")
    try:
        marker = model.Workspace.FromString(payload)
    except DecodeError as exc:
        raise ValueError("invalid sentinel") from exc
    meta = marker.metadata
    if (meta.id != expected or meta.name != name or meta.workspace or meta.HasField("deletion_time")
            or marker.status.phase != model.WORKSPACE_PHASE_ACTIVE
            or db.execute("SELECT 1 FROM objects WHERE workspace=? LIMIT 1", (name,)).fetchone()):
        raise ValueError("sentinel is inconsistent, inactive or occupied")


def verify_inventory(database: Path, *, context=None, sentinel=None) -> tuple[int, int]:
    """Verify a single snapshot of the gateway's live, WAL-aware SQLite store."""
    try:
        before, _ = private_store(database)
        def expired():
            left = context.time_remaining()
            return not context.is_active() or (left is not None and left <= 0)

        wait = 0.25
        if context is not None:
            if expired():
                raise ValueError("verification canceled")
            remaining = context.time_remaining()
            # Progress handlers do not run while SQLite waits on a lock.
            wait = min(0.02, max(0, remaining)) if remaining is not None else 0.02
        with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=wait)) as db:
            if context is not None:
                db.set_progress_handler(expired, 1000)
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA query_only=ON")
            db.execute("BEGIN")
            table = db.execute("SELECT type FROM sqlite_schema WHERE name='objects'").fetchone()
            columns = [row[1] for row in db.execute("PRAGMA table_xinfo(objects)")]
            if table != ("table",) or columns != _COLUMNS:
                raise ValueError("incompatible workspace store")
            # OpenShell creates an undeletable default workspace at startup.
            # Never interpret an uninitialized store as authoritative absence.
            default = db.execute("""SELECT count(*) FROM objects WHERE
                object_type='workspace' AND name='default' AND workspace=''""").fetchone()
            extra = db.execute("""SELECT 1 FROM objects WHERE object_type IS NULL
                OR object_type NOT IN ('workspace','workspace_member') LIMIT 1""").fetchone()
            if default != (1,) or extra is not None:
                raise ValueError("unexpected workspace inventory")
            if sentinel is not None:
                verify_sentinel(db, *sentinel)
        after, _ = private_store(database)
        if not os.path.samestat(before, after):
            raise ValueError("workspace store changed")
        return before.st_dev, before.st_ino
    except (OSError, sqlite3.Error) as exc:
        raise ValueError("workspace inventory unavailable") from exc


class InventoryPin:
    """Keep gateway startup and every driver check on the same live store."""

    def __init__(self):
        self.identity = None
        self.lock = threading.Lock()

    def verify(self, database):
        with self.lock:
            current = verify_inventory(database)
            if self.identity is None:
                self.identity = current
            elif current != self.identity:
                raise ValueError("workspace store replaced")
            return self.identity


class _Driver(rpc.ComputeDriverServicer):
    def __init__(self, database, pin):
        self.database = database
        self.pin = pin
        self.watch = threading.Lock()

    def _verify(self, context):
        try:
            self.pin.verify(self.database)
        except ValueError:
            context.abort(grpc.StatusCode.FAILED_PRECONDITION, "workspace inventory unavailable")

    def GetCapabilities(self, request, context):
        # Initial negotiation precedes gateway database initialization.
        gateway = request.gateway
        if (
            gateway.protocol_version.major != 1
            or gateway.implementation_name != "openshell/gateway"
            or _CONTRACT not in gateway.supported_capabilities
            or set(gateway.required_capabilities) != {_CONTRACT}
        ):
            context.abort(grpc.StatusCode.FAILED_PRECONDITION, "incompatible gateway")
        return pb.GetCapabilitiesResponse(
            driver_name="workspaces",
            driver_version="0.1.0",
            resource_admission_policy="v1:" + json.dumps(_POLICY, separators=(",", ":")),
            extension=ext.PeerMetadata(
                protocol_version=ext.ProtocolVersion(major=1),
                implementation_name="octogee/workspaces",
                implementation_version="0.1.0",
                supported_capabilities=[_CONTRACT],
                required_capabilities=[_CONTRACT],
            ),
        )

    def _namespace(self, request, context):
        if not re.fullmatch("[a-z0-9]([a-z0-9-]{0,17}[a-z0-9])?", request.workspace):
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "invalid workspace")
        self._verify(context)

    def EnsureWorkspace(self, request, context):
        self._namespace(request, context)
        return pb.EnsureWorkspaceResponse()

    def DeleteWorkspace(self, request, context):
        if request.workspace == "default":
            context.abort(grpc.StatusCode.FAILED_PRECONDITION, "reserved workspace")
        self._namespace(request, context)
        return pb.DeleteWorkspaceResponse()

    def ListSandboxes(self, request, context):
        self._verify(context)
        return pb.ListSandboxesResponse()

    def WatchSandboxes(self, request, context):
        if not self.watch.acquire(blocking=False):
            context.abort(grpc.StatusCode.RESOURCE_EXHAUSTED, "watch already active")
        try:
            self._verify(context)
            ended = threading.Event()
            if context.add_callback(ended.set):
                context.send_initial_metadata(())
                while not ended.wait(1):
                    self._verify(context)
            # No events can be emitted by an empty backend.
            return iter(())
        finally:
            self.watch.release()


def start_driver(socket_path: Path, database: Path, *, pin=None) -> grpc.Server:
    """Bind one fresh, owner-only Unix socket. Caller owns server.stop()."""
    parent = socket_path.parent.lstat()
    if (
        not socket_path.is_absolute()
        or not database.is_absolute()
        or not stat.S_ISDIR(parent.st_mode)
        or parent.st_uid != os.getuid()
        or stat.S_IMODE(parent.st_mode) != 0o700
        or os.path.lexists(socket_path)
        or not re.fullmatch(r"[A-Za-z0-9_./-]+", str(socket_path))
    ):
        raise ValueError("expected an unused socket in a private runtime directory")
    server = grpc.server(
        # One permanent watch, three public requests and background inventory.
        ThreadPoolExecutor(max_workers=5),
        maximum_concurrent_rpcs=5,
        options=(("grpc.max_receive_message_length", 65536),),
    )
    bound = False
    try:
        rpc.add_ComputeDriverServicer_to_server(
            _Driver(database, pin if pin is not None else InventoryPin()), server
        )
        if not server.add_insecure_port("unix:" + str(socket_path)):
            raise ValueError("failed to bind driver")
        bound = True
        socket_path.chmod(0o600)
        server.start()
    except BaseException:
        server.stop(0).wait()
        if bound:
            try:
                socket_path.unlink()
            except FileNotFoundError:
                pass
        raise
    return server
