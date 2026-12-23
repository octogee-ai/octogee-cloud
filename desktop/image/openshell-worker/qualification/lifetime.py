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


def run_group(command, inherited, check):
    # Both owners can stop the whole group. Keep the leader unreaped
    # even if it dies before it can clean up or return a status.
    if canceled := check():
        return canceled
    read, write = os.pipe()
    with os.fdopen(read, "rb") as status, os.fdopen(write, "wb") as sender:
        proc = subprocess.Popen(
            [sys.executable, "-I", Path(__file__).resolve(), str(os.getpid()),
             str(write), ",".join(map(str, inherited)), *command],
            start_new_session=True, pass_fds=inherited + (write,),
        )
        try:
            sender.close()
            canceled = 0
            while running(proc):
                if not canceled:
                    canceled = check()
                    if canceled:
                        try:
                            os.kill(proc.pid, signal.SIGTERM)
                        except ProcessLookupError:
                            break
                        deadline = time.monotonic() + 2.5
                elif time.monotonic() >= deadline:
                    break
                time.sleep(0.05)
        finally:
            stop_group(proc)
        result = status.read(1)
        return canceled or (result[0] if result else proc.returncode or 1)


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
                child.terminate()
                try:
                    child.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    pass
                return 1
            time.sleep(0.05)
        # Preserve the command status independently of the group shutdown.
        # Never leave cleanup to a parent that can be suspended or killed.
        rc = child.returncode
        os.write(status, bytes([rc if rc >= 0 else 128 - rc]))
    finally:
        os.killpg(os.getpid(), signal.SIGKILL)


def start_database():
    # Track both the private launcher group and a lease inherited across
    # fork and exec, including a server that enters its own session.
    with lease("starting-db") as inherited:
        proc = subprocess.Popen(
            ["pg_ctl", "-D", "db", "-o", f"-k {os.environ['PGHOST']} -h '' -p 54830",
             "-l", "pg.log", "-w", "-t", "60", "start"],
            start_new_session=True, pass_fds=inherited,
        )
        try:
            Path("starting-db").write_text(str(proc.pid))
            deadline = time.monotonic() + START_SECONDS
            while running(proc):
                if time.monotonic() >= deadline:
                    raise subprocess.TimeoutExpired(proc.args, START_SECONDS)
                time.sleep(0.05)
        except BaseException:
            stop_group(proc)
            raise
        if proc.wait():
            raise subprocess.CalledProcessError(proc.returncode, proc.args)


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
    pid = Path("db/postmaster.pid")
    # The launching supervisor may have died inside pg_ctl.
    deadline = time.monotonic() + 25
    startup = Path("starting-db")
    while startup.exists() and not pid.exists():
        try:
            with lease(startup):
                group = startup.read_text()
                # Never signal a group found on disk. Its ID may have
                # been recycled after the launcher exited.
                if not group or not group_running(int(group)):
                    break
        except BlockingIOError:
            pass
        if time.monotonic() >= deadline:
            raise TimeoutError("database startup uncertain")
        time.sleep(0.1)
    if pid.exists():
        ctl = ["pg_ctl", "-D", "db"]
        for mode in ("fast", "immediate"):
            try:
                subprocess.run(ctl + ["-m", mode, "-w", "-t", "2", "stop"], check=True, timeout=3)
                break
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
                if subprocess.run(ctl + ["status"], timeout=2, stdout=subprocess.DEVNULL).returncode == 3:
                    break
                if mode == "immediate":
                    raise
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
        start_database()
        with lease("bootstrap.lock") as inherited:
            return run_group(["bash", str(Path(src) / "bootstrap.sh"), repo, src], inherited, check)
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
