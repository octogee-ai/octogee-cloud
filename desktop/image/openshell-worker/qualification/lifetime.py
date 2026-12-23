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
                raise TimeoutError("controller group survived shutdown")
            time.sleep(0.02)
    finally:
        try:
            proc.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired as exc:
            raise TimeoutError("controller survived shutdown") from exc


def supervise(parent, descriptors, command, *, fixture=False):
    # The controller shares its supervisor's session. The proof retains
    # that session leader until the whole group has stopped. If the proof
    # itself disappears, the supervisor terminates its own group.
    canceled = 0

    def stop(signum, frame):
        nonlocal canceled
        canceled = 128 + signum

    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, stop)
    if canceled or os.getppid() != parent:
        return canceled or 1
    expires = None
    if fixture:
        expires = time.monotonic() + FIXTURE_SECONDS
        Path("supervised").touch(exist_ok=False)
        Path("starting-db").touch(exist_ok=False)
        try:
            result = subprocess.run(
                ["pg_ctl", "-D", "db", "-o", f"-k {os.environ['PGHOST']} -h '' -p 54830",
                 "-l", "pg.log", "-w", "-t", "60", "start"], timeout=25,
                env=dict(os.environ, LC_ALL="C"), stderr=subprocess.PIPE,
            )
        except OSError:
            Path("starting-db").unlink()
            raise
        # Signals and timeouts can leave a startup in flight. A normal
        # failure without a PID file needs no additional recovery delay.
        # Make the outer timeout shorter than pg_ctl's internal wait.
        # Retain uncertainty even for an early timeout reported as exit 1.
        if result.stderr:
            sys.stderr.buffer.write(result.stderr)
        if result.returncode >= 0 and b"did not start in time" not in result.stderr:
            Path("starting-db").unlink()
        result.check_returncode()
        if canceled or os.getppid() != parent:
            return canceled or 1
    env = dict(os.environ, PROOF_SUPERVISOR=str(os.getpid())) if fixture else None
    if not fixture and os.getpgrp() != os.getpid():
        raise RuntimeError("controller supervisor needs a private group")
    proc = subprocess.Popen(command, start_new_session=fixture, pass_fds=descriptors, env=env)
    deadline = None
    try:
        while os.waitid(os.P_PID, proc.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is None:
            if os.getppid() != parent:
                canceled = canceled or 1
                break
            if expires is not None and time.monotonic() >= expires:
                canceled = canceled or 124
            if canceled and deadline is None:
                deadline = time.monotonic() + 2
                try:
                    os.kill(proc.pid, signal.SIGTERM)
                except ProcessLookupError:
                    break
            if deadline is not None and time.monotonic() >= deadline:
                break
            time.sleep(0.05)
    finally:
        if fixture:
            stop_group(proc)
        elif os.getppid() != parent:
            os.killpg(os.getpid(), signal.SIGKILL)
        elif proc.poll() is None:
            proc.kill()
            proc.wait(timeout=2)
    return canceled or (proc.returncode if proc.returncode >= 0 else 128 - proc.returncode)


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
    while Path("starting-db").exists() and not pid.exists():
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
    try:
        # Inherit this lease across exec into the proof. Even if this
        # process dies, the shell can wait for the outstanding child.
        with lease("bootstrap.lock") as inherited:
            return supervise(parent, inherited, ["bash", str(Path(src) / "bootstrap.sh"), repo, src], fixture=True)
    finally:
        cleanup_fixture(work)


if __name__ == "__main__":
    if sys.argv[1] == "--recover":
        cleanup_fixture(Path(sys.argv[2]))
        sys.exit(0)
    if sys.argv[1] == "--fixture":
        sys.exit(fixture_run(int(sys.argv[2]), Path(sys.argv[3]), *sys.argv[4:]))
    fds = tuple(int(fd) for fd in sys.argv[2].split(",") if fd)
    sys.exit(supervise(int(sys.argv[1]), fds, sys.argv[3:]))
