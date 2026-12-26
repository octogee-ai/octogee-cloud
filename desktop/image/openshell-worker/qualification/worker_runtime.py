"""Consume the sealed worker handoff. Only offline initialization creates a realm."""

from contextlib import contextmanager
import datetime as dt
import fcntl
import json
import os
from pathlib import Path
import re
import signal
import stat
import sys
import tempfile

import worker
import workspace_runtime as runtime

BINARY = Path(__file__).resolve().with_name("openshell-gateway")
PRIVATE = Path("/run/openshell-worker")


def consume(fd):
    """Take ownership of one sealed, bounded descriptor, even on refusal."""
    worker.require(fd > 2)
    try:
        seals = fcntl.F_SEAL_SEAL | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_WRITE
        worker.require(fcntl.fcntl(fd, fcntl.F_GET_SEALS) & seals == seals)
        info = os.fstat(fd)
        worker.require(stat.S_ISREG(info.st_mode) and info.st_nlink == 0 and info.st_uid == os.getuid())
        worker.require(0 < info.st_size <= 131072)
        raw = os.pread(fd, info.st_size, 0)
        worker.require(len(raw) == info.st_size)
    finally:
        os.close(fd)

    def unique(pairs):
        record = dict(pairs)
        worker.require(len(record) == len(pairs))
        return record

    bundle = json.loads(raw.decode(), object_pairs_hook=unique)
    worker.require(isinstance(bundle, dict) and all(isinstance(v, str) for v in bundle.values()))
    return bundle


def binding(data):
    # SQLite reopens the database by path for WAL sidecars. Bind that path
    # to the inherited directory and to the root-owned external disk record.
    with worker.directory(worker.STATE, traverse=True) as root:
        expected = worker.state_device(worker.STATE, root, serving=True)
        worker.check_private_data(root, data, expected)
        worker.require(os.path.samestat(os.fstat(data), os.stat("data", dir_fd=root, follow_symlinks=False)))
        disk = worker.read_identity(root, data)
        worker.check_uuid(root, disk["stateUUID"])
        worker.identity(disk["project"], disk["worker"], disk["realm"])
        worker.require(re.fullmatch("[1-9][0-9]{0,19}", disk["stateDiskID"]))
        return disk


def create_marker(channel, name, check):
    worker.validate_sentinel(name, "pending")
    create = channel.unary_unary(
        runtime.PREFIX + "CreateWorkspace", response_deserializer=runtime.api.CreateWorkspaceResponse.FromString
    )
    check()
    call = create.future(runtime.api.CreateWorkspaceRequest(name=name).SerializeToString(), timeout=5)
    result = runtime.wait_checked(call, check, 5, "sentinel creation timed out")
    identifier = result.workspace.metadata.id
    worker.validate_sentinel(name, identifier)
    return identifier


def initialize(private, worker_id, name, check):
    # Offline preparation only. Never expose a listener or repair a missing
    # marker on an existing inventory. The operator pins this ID externally.
    worker.validate_sentinel(name, "pending")
    state = worker.STATE / "data"
    with worker.directory(state) as data:
        disk = binding(data)
        worker.require(disk["worker"] == worker_id)
        with runtime.gateway(BINARY, private, state, worker_id, provision=True, check=check) as (channel, proc, ident):
            identifier = create_marker(channel, name, check)
            worker.require(proc.poll() is None)
        check()
        worker.require(binding(data) == disk)
        worker.require(runtime.verify_inventory(state / "gateway.db", sentinel=(name, identifier)) == ident)
        print(json.dumps({"sentinelName": name, "sentinelId": identifier}))


def supervise(listener, healthy, database, identity, sentinel):
    # Each RPC independently validates its snapshot and credential lifetime.
    # Withdraw even an idle socket if the gateway or its external marker is lost.
    try:
        while True:
            healthy()
            worker.require(runtime.verify_inventory(database, sentinel=sentinel) == identity)
            if not listener.wait_for_termination(timeout=1):
                raise RuntimeError("workspace listener stopped unexpectedly")
    finally:
        listener.stop(0).wait()


def serve(private, data, address, bundle, check):
    disk = binding(data)
    runtime.require_worker_route(bundle["address"], address)
    validity = worker.validate(disk | {"address": bundle["address"]}, disk, bundle)
    sentinel = bundle["sentinelName"], bundle["sentinelId"]
    state = worker.STATE / "data"
    database = state / "gateway.db"
    with runtime.gateway(BINARY, private, state, disk["worker"], check=check, sentinel=sentinel) as (channel, proc, ident):
        def healthy():
            check()
            worker.require(proc.poll() is None)
            worker.require(validity[0] <= dt.datetime.now(dt.timezone.utc) < validity[1])

        worker.require(binding(data) == disk)
        healthy()
        listener = runtime.expose(address, bundle, channel, database, ident, validity=validity, check=check)
        supervise(listener, healthy, database, ident, sentinel)


class Stopping(InterruptedError):
    pass


@contextmanager
def cancellation():
    stopped = False

    def cancel(*_):
        nonlocal stopped
        stopped = True

    def check():
        if stopped:
            raise Stopping

    previous = {}
    try:
        for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
            previous[sig] = signal.signal(sig, cancel)
        yield check
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)


def main():
    worker.require(os.getuid() == os.geteuid() == worker.UID and os.getgid() == os.getegid() == worker.UID)
    os.umask(0o077)

    info = PRIVATE.lstat()
    worker.require(stat.S_ISDIR(info.st_mode) and info.st_uid == worker.UID and stat.S_IMODE(info.st_mode) == 0o700)
    worker.require_no_acl(PRIVATE)
    try:
        with cancellation() as check, tempfile.TemporaryDirectory(dir=PRIVATE) as scratch:
            match sys.argv[1:]:
                case ["initialize", "--worker", worker_id, "--sentinel-name", name]:
                    initialize(Path(scratch), worker_id, name, check)
                case ["--bootstrap-fd", raw, "--listen", address, "--state", path]:
                    match_fd = re.fullmatch(r"/proc/self/fd/([1-9][0-9]*)", path)
                    worker.require(match_fd and re.fullmatch(r"[1-9][0-9]*", raw))
                    data = int(match_fd[1])
                    worker.require(data > 2 and data != int(raw))
                    try:
                        os.set_inheritable(data, False)
                        serve(Path(scratch), data, address, consume(int(raw)), check)
                    finally:
                        os.close(data)
                case _:
                    raise ValueError("invalid worker handoff")
    except Stopping:
        raise SystemExit(1) from None
