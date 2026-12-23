"""Hold the fixture through every child, including independent sessions."""

from contextlib import contextmanager
import fcntl
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time


FIXTURE_SECONDS = 600
START_SECONDS = 25


@contextmanager
def lease(path):
    with open(path, "a") as guard:
        fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # Never explicitly unlock. Children share this open file description.
        yield (guard.fileno(),)


def group_running(pgid):
    # A zombie cannot issue requests, but Unix still reserves its group ID.
    # Read only group IDs and status flags, never arguments or environment.
    rows = subprocess.check_output(["/bin/ps", "-axo", "pgid=,stat="], timeout=3)
    return any(
        int(group) == pgid and not state.startswith(b"Z")
        for group, state in (row.split() for row in rows.splitlines())
    )


def stop_group(proc):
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
                raise TimeoutError("process group survived shutdown")
            time.sleep(0.02)
    finally:
        try:
            proc.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired as exc:
            raise TimeoutError("process survived shutdown") from exc


def running(proc):
    return os.waitid(os.P_PID, proc.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is None


@contextmanager
def private_group(command, inherited, log=None):
    # Both owners can stop the whole group. Keep the leader unreaped
    # even if it dies before it can clean up or return a status.
    read, write = os.pipe()
    with os.fdopen(read, "rb") as status, os.fdopen(write, "wb") as sender:
        proc = subprocess.Popen(
            [sys.executable, "-I", Path(__file__).resolve(), str(os.getpid()),
             str(write), ",".join(map(str, inherited)), *command],
            start_new_session=True, pass_fds=inherited + (write,), stdout=log, stderr=log,
        )
        try:
            sender.close()
            yield proc, status
        finally:
            stop_group(proc)


def request_stop(proc):
    # The caller has not reaped the supervisor, even if it already exited.
    try:
        os.kill(proc.pid, signal.SIGTERM)
    except ProcessLookupError:
        return
    deadline = time.monotonic() + 3
    while running(proc) and time.monotonic() < deadline:
        time.sleep(0.05)


def exit_status(status):
    result = status.read(1)
    return result[0] if result else 1


def run_group(command, inherited, check):
    if canceled := check():
        return canceled
    with private_group(command, inherited) as (proc, status):
        while running(proc):
            if canceled := check():
                request_stop(proc)
                return canceled
            time.sleep(0.05)
        return exit_status(status)


def supervise(parent, status, descriptors, command):
    if os.getpgrp() != os.getpid():
        raise RuntimeError("supervisor needs a private group")
    canceled = False

    def stop(signum, frame):
        nonlocal canceled
        canceled = True

    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, stop)
    if canceled or os.getppid() != parent:
        return 1
    try:
        child = subprocess.Popen(command, pass_fds=descriptors,
                                 env=dict(os.environ, PROOF_SUPERVISOR=str(os.getpid())))
        while child.poll() is None:
            if canceled or os.getppid() != parent:
                # SIGINT requests PostgreSQL fast shutdown, even with
                # connected clients. Only ever signal our unreaped child.
                child.send_signal(signal.SIGINT if command[0] == "postgres" else signal.SIGTERM)
                try:
                    child.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.wait(timeout=0.5)
                break
            time.sleep(0.05)
        # Preserve the command status independently of the group shutdown.
        # Never leave cleanup to a parent that can be suspended or killed.
        rc = child.returncode
        os.write(status, bytes([rc if rc >= 0 else 128 - rc]))
    finally:
        os.killpg(os.getpid(), signal.SIGKILL)


def with_database(check, command):
    # Foreground postgres has a private owner before it can start. If the
    # fixture dies, the owner stops it even before a PID file exists.
    host = os.environ["PGHOST"]
    port = os.environ.get("PGPORT", "54830")
    server = ["postgres", "-D", "db", "-k", host, "-h", "", "-p", port]
    probe = ["pg_isready", "-q", "-h", host, "-p", port, "-d", "postgres", "-t", "1"]
    with lease("database.lock") as fds, open("pg.log", "w") as log, private_group(server, fds, log) as (db, status):
        def monitor():
            if not running(db):
                raise subprocess.CalledProcessError(exit_status(status) or 1, server)
            return check()

        try:
            deadline = time.monotonic() + START_SECONDS
            while True:
                if reason := monitor():
                    return reason
                if time.monotonic() >= deadline:
                    raise subprocess.TimeoutExpired(server, START_SECONDS)
                if subprocess.run(probe, timeout=2).returncode == 0:
                    break
                time.sleep(0.05)
            with lease("bootstrap.lock") as inherited:
                result = run_group(command, inherited, monitor)
            result = result or monitor()
        finally:
            request_stop(db)
        if running(db):
            raise TimeoutError("database shutdown timed out")
        return result or exit_status(status)


def drain_lease(name):
    # A detached controller supervisor may still be unwinding after the
    # proof died. Never remove the fixture while a lease remains.
    deadline = time.monotonic() + 5
    while True:
        try:
            with lease(name):
                break
        except BlockingIOError:
            if time.monotonic() >= deadline:
                raise TimeoutError("fixture still leased")
            time.sleep(0.05)


def validate_fixture(work):
    if (work.resolve() != Path.cwd() or work.parent != Path("/tmp") or
            not work.name.startswith("openshell-proof.") or not (work / "db").is_dir()):
        raise ValueError("invalid fixture root")


def cleanup_fixture(work):
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, signal.SIG_IGN)
    validate_fixture(work)
    # A stale postmaster.pid cannot establish process ownership.
    drain_lease("database.lock")
    drain_lease("bootstrap.lock")
    drain_lease("lifetime.lock")
    shutil.rmtree(work)


def fixture_run(parent, work, repo, src):
    # Never join the shell process group once database startup begins.
    os.setsid()
    validate_fixture(work)
    canceled = 0
    expires = time.monotonic() + FIXTURE_SECONDS

    def stop(signum, frame):
        nonlocal canceled
        canceled = 128 + signum

    def check():
        if canceled or os.getppid() != parent:
            return canceled or 1
        return 124 if time.monotonic() >= expires else 0

    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, stop)
    try:
        Path("supervised").touch(exist_ok=False)
        if reason := check():
            return reason
        return with_database(check, ["bash", str(Path(src) / "bootstrap.sh"), repo, src])
    finally:
        cleanup_fixture(work)


if __name__ == "__main__":
    if sys.argv[1] == "--recover":
        cleanup_fixture(Path(sys.argv[2]))
        sys.exit(0)
    if sys.argv[1] == "--fixture":
        sys.exit(fixture_run(int(sys.argv[2]), Path(sys.argv[3]), *sys.argv[4:]))
    fds = tuple(int(fd) for fd in sys.argv[3].split(",") if fd)
    sys.exit(supervise(int(sys.argv[1]), int(sys.argv[2]), fds, sys.argv[4:]))
