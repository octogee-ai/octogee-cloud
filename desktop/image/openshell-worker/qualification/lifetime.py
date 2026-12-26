"""Hold the fixture through every child, including independent sessions."""

from contextlib import contextmanager
import fcntl
import os
from pathlib import Path
import shutil
import signal
import stat
import subprocess
import sys
import time


FIXTURE_SECONDS = 600
START_SECONDS = 25
CHECKPOINT_SECONDS = 15
# The slowest test can be awaiting an uncooperative database.
SUITE_STOP_SECONDS = CHECKPOINT_SECONDS + 10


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


def request_stop(proc, timeout=3):
    # The caller has not reaped the supervisor, even if it already exited.
    try:
        os.kill(proc.pid, signal.SIGTERM)
    except ProcessLookupError:
        return
    deadline = time.monotonic() + timeout
    while running(proc) and time.monotonic() < deadline:
        time.sleep(0.05)


def exit_status(status):
    result = status.read(1)
    return result[0] if result else 1


def stop_grace(command):
    if command[0] == "postgres":
        return CHECKPOINT_SECONDS
    if command[1:4] == ["-B", "-m", "unittest"]:
        return SUITE_STOP_SECONDS
    return 2


def run_group(command, inherited, check):
    if canceled := check():
        return canceled
    with private_group(command, inherited) as (proc, status):
        while running(proc):
            if canceled := check():
                request_stop(proc, stop_grace(command) + 1)
                return canceled
            time.sleep(0.05)
        return exit_status(status)


def postmaster(read, command):
    # Detach before exec. A child in this same private group keeps its ID
    # reserved even if the foreground server closes all inherited handles.
    if os.getsid(0) != os.getpid():
        raise RuntimeError("postmaster requires a private session")
    if os.fork() == 0:
        # The only writer lives in the database supervisor. On its loss
        # stop our own group, never a PID read from a stale file.
        try:
            os.read(read, 1)
        finally:
            os.killpg(0, signal.SIGKILL)
    os.close(read)
    os.execvp(command[0], command)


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
    database = command[0] == "postgres"
    suite = command[1:4] == ["-B", "-m", "unittest"]
    grace = stop_grace(command)
    env = dict(os.environ, PROOF_SUPERVISOR=str(os.getpid()))
    if suite:
        # Test fixtures launch their own proof supervisors.
        del env["PROOF_SUPERVISOR"]
        # Nested test shells and their fixture owners use this virtual
        # environment. Keep setup leased until their cleanup completes.
        env["PROOF_SETUP_LEASE"] = " ".join(map(str, descriptors))
    try:
        if database:
            read, watch = os.pipe()
            descriptors += (read,)
            command = [sys.executable, "-I", Path(__file__).resolve(), "--postmaster", str(read), *command]
        child = subprocess.Popen(command, pass_fds=descriptors, start_new_session=database, env=env)
        if database:
            os.close(read)
        while child.poll() is None:
            if canceled or os.getppid() != parent:
                # SIGINT requests PostgreSQL fast shutdown, even with
                # connected clients. Only ever signal our unreaped child.
                # With unittest --catch, SIGINT finishes the current test's
                # cleanup and prevents the next one from being launched.
                child.send_signal(signal.SIGINT if database or suite else signal.SIGTERM)
                try:
                    child.wait(timeout=grace)
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.wait(timeout=0.5)
                break
            time.sleep(0.05)
        # Preserve the command status independently of the group shutdown.
        # Never leave cleanup to a parent that can be suspended or killed.
        if database:
            os.close(watch)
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
            request_stop(db, CHECKPOINT_SECONDS + 1)
        if running(db):
            raise TimeoutError("database shutdown timed out")
        shutdown = exit_status(status)
    # Include signals delivered during checkpoint and group cleanup.
    return result or check() or shutdown


def drain_lease(name, timeout=5):
    # A detached controller supervisor may still be unwinding after the
    # proof died. Never remove the fixture while a lease remains.
    deadline = time.monotonic() + timeout
    while True:
        try:
            with lease(name):
                break
        except BlockingIOError:
            if time.monotonic() >= deadline:
                raise TimeoutError("fixture still leased")
            time.sleep(0.05)


def validate_fixture(work):
    # Recovery may resume after recursive deletion removed any entry,
    # including db/. Bind removal to the caller's private cwd itself.
    info = work.lstat()
    if (work.parent != Path("/tmp") or not work.name.startswith("openshell-proof.") or
            not stat.S_ISDIR(info.st_mode) or not os.path.samestat(info, os.stat(".")) or
            info.st_uid != os.geteuid() or info.st_mode & 0o077):
        raise ValueError("invalid fixture root")


def cleanup_fixture(work):
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, signal.SIG_IGN)
    validate_fixture(work)
    # A stale postmaster.pid cannot establish process ownership.
    drain_lease("setup.lock", SUITE_STOP_SECONDS + 2)
    drain_lease("database.lock", CHECKPOINT_SECONDS + 2)
    drain_lease("bootstrap.lock")
    drain_lease("lifetime.lock")
    shutil.rmtree(work)


def fixture_run(parent, work, repo, src, *, setup=False):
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
        if setup:
            script = str(Path(src) / "qualify.sh")
            with lease("setup.lock") as inherited:
                for command in (["bash", script, "--prepare"],
                                ["venv/bin/python", "-B", "-m", "unittest", "--catch",
                                 "test_workspace_driver", "test_workspace_runtime", "test_worker_runtime",
                                 "test_cleanup_verifier", "test_qualification"],
                                ["bash", script, "--build"]):
                    if result := run_group(command, inherited, check):
                        return result
            expires = time.monotonic() + FIXTURE_SECONDS
        if reason := check():
            return reason
        if not Path("db").is_dir():
            raise ValueError("missing fixture database")
        return with_database(check, ["bash", str(Path(src) / "bootstrap.sh"), repo, src])
    finally:
        cleanup_fixture(work)


if __name__ == "__main__":
    if sys.argv[1] == "--postmaster":
        postmaster(int(sys.argv[2]), sys.argv[3:])
    if sys.argv[1] == "--recover":
        cleanup_fixture(Path(sys.argv[2]))
        sys.exit(0)
    if sys.argv[1] == "--fixture":
        sys.exit(fixture_run(int(sys.argv[2]), Path(sys.argv[3]), *sys.argv[4:6], setup=sys.argv[6:] == ["--setup"]))
    fds = tuple(int(fd) for fd in sys.argv[3].split(",") if fd)
    sys.exit(supervise(int(sys.argv[1]), int(sys.argv[2]), fds, sys.argv[4:]))
