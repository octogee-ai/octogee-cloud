"""Host-local proof coordination and persistent cleanup checks."""

from contextlib import closing
import errno
import os
from pathlib import Path
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

import lifetime
import prove
from test_workspace_driver import SCHEMA


def live_reader(fifo):
    # A zombie holds no descriptors. Probe the fixture's own pipe, even
    # if another process has already been assigned the same numeric PID.
    try:
        writer = os.open(fifo, os.O_WRONLY | os.O_NONBLOCK)
    except OSError as exc:
        if exc.errno == errno.ENXIO:
            return False
        raise
    os.close(writer)
    return True


def active_proof(root, port, blocked=False):
    # Real children and ExitStack, with RPC setup stubbed out. Neither helper
    # contacts a gateway. Keep the state in place until both have been reaped.
    worker = prove.worker
    prove.GUARD = ("127.0.0.1", port)
    channel = mock.Mock()
    identity = channel.unary_unary.return_value.future.return_value.result.return_value
    identity.subject = "openshell-pool-alpha"
    identity.roles = ["operator"]
    identity.identity_provider = "mtls"
    (root / "waiting").touch()
    with prove.proof_guard() as (check, guard), prove.lease(root / "lifetime.lock") as inherited:
        inherited += (guard,)
        with (
            mock.patch.object(worker, "start_driver"),
            mock.patch.object(worker, "local_credentials"),
            mock.patch.object(worker.InventoryPin, "verify"),
            mock.patch.object(worker.grpc, "secure_channel", return_value=channel),
            mock.patch.object(worker.grpc, "channel_ready_future") as ready,
            tempfile.TemporaryDirectory(dir=root) as private,
        ):
            if blocked:
                def wait(timeout):
                    (root / "blocked").touch()
                    time.sleep(timeout)
                    raise worker.grpc.FutureTimeoutError()
                ready.return_value.result.side_effect = wait
            try:
                with worker.gateway(root / "gateway", Path(private), root, "alpha", provision=True, check=check, inherited=inherited):
                    prove.run_controller(root, "keep", check, inherited)
            finally:
                for child in (("gateway",) if blocked else ("cycle", "gateway")):
                    if live_reader(root / (child + ".hold")):
                        raise AssertionError(f"{child} survived shutdown")
                (root / "reaped").touch()


class Proof(unittest.TestCase):
    def test_termination_and_group_hangup_reap_active_controllers(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]

        def launch(blocked=False):
            root = Path(self.enterContext(tempfile.TemporaryDirectory()))
            for name in ("gateway", "cycle"):
                binary = root / name
                os.mkfifo(root / (name + ".hold"))
                binary.write_text(f"""#!{sys.executable}
from pathlib import Path
import sys, time
if sys.argv[1] == "generate-certs":
    sys.exit(0)
binary = Path(__file__)
with binary.with_suffix(".hold").open("r+b", buffering=0):
    binary.with_suffix(".ready").touch()
    for _ in range(400):
        if binary.with_suffix(".stop").exists():
            break
        time.sleep(0.05)
""")
                binary.chmod(0o700)
            proc = subprocess.Popen(
                [
                    sys.executable,
                    "-B",
                    "-c",
                    "from test_qualification import *; active_proof(Path(sys.argv[1]), int(sys.argv[2]), bool(int(sys.argv[3])))",
                    root,
                    str(port),
                    str(int(blocked)),
                ],
                cwd=Path(__file__).parent,
                start_new_session=True,
                stderr=subprocess.PIPE,
                text=True,
            )
            self.addCleanup(proc.stderr.close)
            self.addCleanup(prove.worker.stop_gateway, proc)
            return root, proc

        def wait_for(root, proc, *files):
            deadline = time.monotonic() + 5
            while not all((root / name).exists() for name in files):
                if proc.poll() is not None:
                    self.fail(proc.stderr.read())
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.02)

        starting, blocked = launch(blocked=True)
        wait_for(starting, blocked, "gateway.ready", "blocked")
        blocked.terminate()
        self.assertEqual(blocked.wait(timeout=5), 143)
        self.assertTrue((starting / "reaped").exists(), blocked.stderr.read())
        self.assertFalse((starting / "cycle.ready").exists())
        self.assertTrue((starting / "gateway.db").exists())

        killed, active = launch()
        wait_for(killed, active, "gateway.ready", "cycle.ready")
        active.kill()
        active.wait(timeout=3)
        try:
            with socket.socket() as contender, self.assertRaises(OSError) as blocked:
                contender.bind(("127.0.0.1", port))
            self.assertEqual(blocked.exception.errno, errno.EADDRINUSE)
            with self.assertRaises(BlockingIOError), prove.lease(killed / "lifetime.lock"):
                self.fail("lost descendant lease")
        finally:
            # The direct unit fixture has no outer gateway supervisor.
            # Its independent controller supervisor must notice proof loss.
            (killed / "gateway.stop").touch()
        deadline = time.monotonic() + 4
        while True:
            try:
                with prove.lease(killed / "lifetime.lock"):
                    break
            except BlockingIOError:
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.05)

        first, one = launch()
        wait_for(first, one, "cycle.ready", "gateway.ready")
        second, two = launch()
        wait_for(second, two, "waiting")
        with self.assertRaises(subprocess.TimeoutExpired):
            two.wait(timeout=0.25)
        self.assertFalse((second / "gateway.ready").exists())
        for root, proc, sig in ((first, one, signal.SIGTERM), (second, two, signal.SIGHUP)):
            wait_for(root, proc, "cycle.ready", "gateway.ready")
            if sig == signal.SIGHUP:
                # Only this disposable proof and gateway share the group.
                # Its controller has a separate session and needs explicit cleanup.
                os.killpg(proc.pid, sig)
            else:
                proc.terminate()
            self.assertEqual(proc.wait(timeout=5), 128 + sig)
            self.assertTrue((root / "reaped").exists(), proc.stderr.read())

    def test_supervisor_loss_reaps_blocked_controller(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        cycle = root / "cycle"
        cycle.write_text('#!/bin/sh\nkill -KILL "$PPID"\nexec sleep 20\n')
        cycle.chmod(0o700)
        with prove.lease(root / "lock") as fds, self.assertRaises(subprocess.CalledProcessError):
            prove.run_controller(root, "keep", lambda: None, fds)
        with prove.lease(root / "lock"):
            pass

    def test_controller_exit_cannot_leave_a_running_descendant(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        cycle = root / "cycle"
        # The controller exits after starting a blocked CLI. A reader keeps
        # this pipe alive only while the descendant can still do work.
        fifo = root / "hold"
        os.mkfifo(fifo)
        cycle.write_text(
            '#!/bin/sh\ncd "$(dirname "$0")" || exit 1\n' "exec 3<>hold\n/bin/sleep 5 &\nexit 17\n"
        )
        cycle.chmod(0o700)
        with self.assertRaises(subprocess.CalledProcessError) as result:
            prove.run_controller(root, "keep", lambda: None)
        self.assertEqual(result.exception.returncode, 17)
        self.assertFalse(live_reader(fifo))

    def test_paused_then_killed_proof_leaves_no_controller_descendant(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        fifo = root / "hold"
        os.mkfifo(fifo)
        cycle = root / "cycle"
        cycle.write_text("""#!/bin/sh
cd "$(dirname "$0")" || exit 1
touch ready
while [ ! -e proceed ]; do sleep 0.02; done
exec 3<>hold
/bin/sleep 15 &
touch started
exit 17
""")
        cycle.chmod(0o700)
        proc = subprocess.Popen([
            sys.executable, "-B", "-c",
            "from test_qualification import *; prove.run_controller(Path(sys.argv[1]), 'keep', lambda: None)",
            root,
        ], cwd=Path(__file__).parent)
        deadline = time.monotonic() + 5
        try:
            while not (root / "ready").exists():
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.02)
            proc.send_signal(signal.SIGSTOP)
            status = os.waitid(os.P_PID, proc.pid, os.WSTOPPED | os.WEXITED | os.WNOWAIT)
            self.assertEqual(status.si_status, signal.SIGSTOP)
            (root / "proceed").touch()
            while not (root / "started").exists() or live_reader(fifo):
                self.assertLess(time.monotonic(), deadline, "CLI survived controller exit with proof suspended")
                time.sleep(0.02)
        finally:
            proc.kill()
            proc.wait(timeout=2)
        self.assertFalse(live_reader(fifo))

    def test_darwin_requires_waitid_before_downloads(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        for name, body in (
            ("uname", "echo Darwin arm64"),
            ("curl", 'touch "$SIGNALS/fetched"; exit 77'),
            (
                "python3",
                """exec "$INTERPRETER" -I -c '
import os, sys
sys.version_info = (3, 12)
del os.waitid
exec(sys.argv[-1])
' "$@" """,
            ),
        ):
            binary = root / name
            binary.write_text("#!/bin/sh\n" + body + "\n")
            binary.chmod(0o700)
        result = subprocess.run(
            ["bash", Path(__file__).with_name("qualify.sh").resolve()],
            start_new_session=True,
            env=dict(
                os.environ,
                PATH=str(root) + os.pathsep + os.environ["PATH"],
                SIGNALS=str(root),
                INTERPRETER=sys.executable,
            ),
            capture_output=True,
            text=True,
            timeout=5,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((root / "fetched").exists())
        self.assertIn("os.waitid", result.stderr)

    def test_darwin_runner_cancellation_before_build(self):
        self.check_shell_termination("runner")

    def test_setup_cancellation_before_tests(self):
        self.check_shell_termination("setup")

    def test_shell_waits_for_terminated_proof_before_cleanup(self):
        self.check_shell_termination("proof")

    def test_failed_kill_bounds_controller_wait(self):
        proc = mock.Mock(pid=123)
        proc.wait.side_effect = subprocess.TimeoutExpired("controller", 5)
        with (
            mock.patch.object(os, "killpg", side_effect=PermissionError),
            mock.patch.object(lifetime, "group_running", return_value=True),
            self.assertRaises(TimeoutError),
        ):
            lifetime.stop_group(proc)
        self.assertLessEqual(proc.wait.call_args.kwargs["timeout"], 5)

    def test_proof_loss_stops_gateway_and_database(self):
        self.check_shell_termination("orphan")

    def test_ignoring_termination_cannot_stall_cleanup(self):
        self.check_shell_termination("stubborn")

    def test_shell_termination_during_database_startup(self):
        self.check_shell_termination("startup")

    def test_shell_termination_between_startup_and_proof(self):
        self.check_shell_termination("bootstrap")

    def test_shell_group_loss(self):
        self.check_shell_termination("group")

    def test_cancel_before_supervisor_acknowledges(self):
        self.check_shell_termination("handoff")

    def test_supervisor_loss_before_late_pid(self):
        self.check_shell_termination("late-pid")

    def test_supervisor_loss_before_detached_late_pid(self):
        self.check_shell_termination("detached-pid")

    def test_supervisor_loss_during_stalled_bootstrap(self):
        self.check_shell_termination("stalled-supervisor")

    def test_supervisor_loss_interrupts_certificates(self):
        self.check_shell_termination("certs")

    def test_start_failure_leaves_no_fixture(self):
        self.check_failed_launcher("exit 1", 1)

    def test_guard_waiter_exits_when_supervisor_dies(self):
        self.check_shell_termination("guard")

    def test_fixture_supervisor_loss(self):
        self.check_shell_termination("supervisor")

    def test_normal_shutdown_after_success(self):
        self.check_shell_termination("stopped")

    def test_loss_of_suite_parent_during_stalled_bootstrap(self):
        self.check_shell_termination("suite-loss")

    def test_signal_during_checkpoint_is_not_success(self):
        self.check_shell_termination("checkpoint-signal")

    def test_checkpoint_may_take_three_seconds(self):
        self.check_shell_termination("checkpoint")

    def test_recovery_after_partial_fixture_removal(self):
        self.check_shell_termination("partial-cleanup")

    def test_database_owner_loss_after_detachment(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        server = root / "postgres"
        server.write_text(f"""#!{sys.executable}
import os, time
from pathlib import Path
if os.getsid(0) != os.getpid():
    os.setsid()
os.closerange(3, 65536)
with Path(__file__).with_suffix(".hold").open("r+b", buffering=0):
    time.sleep(20)
""")
        server.chmod(0o700)
        fifo = server.with_suffix(".hold")
        os.mkfifo(fifo)
        with mock.patch.dict(os.environ, PATH=f"{root}:{os.environ['PATH']}"):
            with lifetime.lease(root / "database.lock") as fds, lifetime.private_group(["postgres"], fds) as (db, _):
                deadline = time.monotonic() + 4
                while not live_reader(fifo):
                    self.assertTrue(lifetime.running(db))
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.02)
                # The supervisor remains our unreaped session leader.
                os.kill(db.pid, signal.SIGKILL)
            lifetime.drain_lease(root / "database.lock", timeout=3)
        self.assertFalse(live_reader(fifo))

    def test_recovery_ignores_stale_postmaster_pid(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory(dir="/tmp", prefix="openshell-proof.")))
        (root / "db").mkdir()
        unrelated = subprocess.Popen(["/bin/sleep", "20"], start_new_session=True)
        self.addCleanup(prove.worker.stop_gateway, unrelated)
        (root / "db/postmaster.pid").write_text(f"{unrelated.pid}\n{root}/db\n")
        # An obsolete recovery path must never reach a real pg_ctl.
        ctl = root / "pg_ctl"
        ctl.write_text("#!/bin/sh\nexit 42\n")
        ctl.chmod(0o700)
        subprocess.run([sys.executable, "-I", Path(lifetime.__file__).resolve(), "--recover", root],
                       cwd=root, timeout=5, check=True, env=dict(os.environ, PATH=str(root)))
        self.assertIsNone(unrelated.poll())
        self.assertFalse(root.exists())

    def test_fixture_deadline_requires_no_signal(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory(dir="/tmp", prefix="openshell-proof.")))
        (root / "db").mkdir()
        for name, body in (("postgres", "exec sleep 30"), ("pg_isready", "exit 0"),
                           ("bootstrap.sh", 'trap "" TERM; exec sleep 30')):
            path = root / name
            path.write_text("#!/bin/sh\n" + body + "\n")
            path.chmod(0o700)
        cmd = """import lifetime, os, pathlib, sys
lifetime.FIXTURE_SECONDS = 1
sys.exit(lifetime.fixture_run(os.getppid(), pathlib.Path(sys.argv[1]), '.', '.'))
"""
        result = subprocess.run([sys.executable, "-c", cmd, str(root)], cwd=root, timeout=8,
                                env=dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", PGHOST=str(root),
                                         PYTHONPATH=str(Path(__file__).resolve().parent)))
        self.assertEqual(result.returncode, 124)
        self.assertFalse(root.exists())

    def test_launcher_timeout_without_postmaster(self):
        self.check_failed_launcher('trap "" INT TERM\nsleep 30', 124)

    def check_failed_launcher(self, body, expected):
        root = Path(self.enterContext(tempfile.TemporaryDirectory(dir="/tmp", prefix="openshell-proof.")))
        (root / "db").mkdir()
        for name, script in (("postgres", body), ("pg_isready", "exit 2")):
            path = root / name
            path.write_text("#!/bin/sh\n" + script + "\n")
            path.chmod(0o700)
        cmd = """import lifetime, os, pathlib, subprocess, sys
if sys.argv[2] == "124":
    lifetime.START_SECONDS = 0.25
try:
    lifetime.fixture_run(os.getppid(), pathlib.Path(sys.argv[1]), '.', '.')
except subprocess.TimeoutExpired as err:
    if err.cmd[0] == "postgres":
        sys.exit(124)
    raise
except subprocess.CalledProcessError as err:
    if err.cmd[0] == "postgres" and err.returncode == 1:
        sys.exit(42)
    raise
"""
        result = subprocess.run([sys.executable, "-B", "-c", cmd, str(root), str(expected)], cwd=root,
                                timeout=lifetime.CHECKPOINT_SECONDS + 5,
                                env=dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", PGHOST=str(root),
                                         PYTHONPATH=str(Path(__file__).resolve().parent)))
        # An uncaught Python exception also exits 1. Demand the explicit
        # receipt from the failed postgres launch instead.
        self.assertEqual(result.returncode, 42 if expected == 1 else 124)
        self.assertFalse(root.exists())

    def test_stuck_bootstrap_is_bounded(self):
        self.check_shell_termination("stalled")

    def test_shell_termination_during_database_shutdown(self):
        self.check_shell_termination("cleanup")

    def check_shell_termination(self, stage):
        # Run the real shell entry point with local stand-ins for downloads,
        # builds and PostgreSQL. Interrupt the proof or the blocked database stop.
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))

        def tool(name, body):
            executable = root / name
            executable.write_text("#!/bin/sh\nset -eu\n" + body + "\n")
            executable.chmod(0o700)

        for name in ("curl", "tar", "sha256sum", "shasum", "go"):
            tool(name, "exit 0")
        if stage == "setup":
            tool("curl", 'echo "$PWD" > "$SIGNALS/ready"; exec sleep 30')
        if stage == "runner":
            tool("uname", "echo Darwin arm64")
            tool("sha256sum", "exit 2")
            tool("shasum", 'echo "$*" >> "$SIGNALS/sums"; if [ "$4" = - ]; then cat >/dev/null; fi')
            (root / "runner.py").write_text("""
import os, signal, subprocess, sys, time
from pathlib import Path
signals = Path(os.environ["SIGNALS"])
assert "--catch" in sys.argv
stopped = False
def cancel(*_):
    global stopped
    stopped = True
signal.signal(signal.SIGINT, cancel)
# This child has a separate session like the real test fixtures.
child = subprocess.Popen(["/bin/sleep", "10"], start_new_session=True)
try:
    (signals / "ready").write_text(str(Path.cwd()))
    deadline = time.monotonic() + 8
    while not stopped and time.monotonic() < deadline:
        time.sleep(0.02)
finally:
    child.terminate()
    child.wait(timeout=1)
    if stopped and Path("venv/bin/python").exists():
        (signals / "reaped").touch()
""")
        if stage in ("setup", "runner"):
            tool("go", 'touch "$SIGNALS/unexpected"; exit 1')
        tool("createdb", """
if [ "$STAGE" = bootstrap ]; then
    echo "$PWD" > "$SIGNALS/ready"
    n=0
    while [ ! -e "$SIGNALS/unblock" ] && [ "$n" -lt 100 ]; do sleep 0.05; n=$((n+1)); done
    touch reaped
fi
""")
        tool("initdb", "mkdir db")
        tool("psql", 'if [ "$STAGE" = suite-loss ] || [ "$STAGE" = stalled ] || [ "$STAGE" = stalled-supervisor ]; then trap "" TERM; echo "$PWD" > "$SIGNALS/ready"; exec sleep 30; fi; if [ "$STAGE" = bootstrap ]; then touch "$SIGNALS/unexpected"; fi; case "$*" in *fail.sql*) exit 3;; esac')
        tool("pg_isready", """
[ "$*" = "-q -h $PGHOST -p $PGPORT -d postgres -t 1" ] || exit 3
[ -f accepting ] || exit 2
""")
        tool("postgres", """
[ "$*" = "-D db -k $PGHOST -h  -p $PGPORT" ] || exit 1
exec "$SYSTEM_PYTHON" -I "$SIGNALS/server.py"
""")
        (root / "server.py").write_text("""
import os, signal, time
from pathlib import Path
stage = os.environ["STAGE"]
signals = Path(os.environ["SIGNALS"])
stopping = False
def shutdown(*_):
    global stopping
    stopping = True
signal.signal(signal.SIGINT, shutdown)
def block():
    (signals / "ready").write_text(str(Path.cwd()))
    for _ in range(100):
        if (signals / "unblock").exists():
            break
        time.sleep(0.05)
if stage == "startup":
    block()
    Path("reaped").touch()
if stage in ("late-pid", "detached-pid"):
    if stage == "detached-pid" and os.getsid(0) != os.getpid():
        os.setsid()
    os.closerange(3, 65536)
    (signals / "ready").write_text(str(Path.cwd()))
    # Delayed beyond both old pg_ctl and recovery deadlines. A lost
    # supervisor must stop this server before it publishes a PID.
    deadline = time.monotonic() + 65
    while not stopping and time.monotonic() < deadline:
        time.sleep(0.02)
    if not stopping:
        (signals / "orphaned").touch()
        Path("db/postmaster.pid").touch()
else:
    Path("accepting").touch()
deadline = time.monotonic() + 20
while not stopping and time.monotonic() < deadline:
    time.sleep(0.02)
if stage == "cleanup":
    block()
if stage == "checkpoint-signal":
    (signals / "interrupt").touch()
    time.sleep(0.5)
if stage == "checkpoint":
    time.sleep(3)
if Path("reaped").exists():
    (signals / "safe").touch()
if stopping:
    (signals / "stopped").touch()
""")
        (root / "listener.py").write_text("""
import fcntl, os, signal, socket, time
from pathlib import Path
signal.signal(signal.SIGTERM, signal.SIG_IGN)
guard = open("lifetime.lock", "a")
fcntl.flock(guard, fcntl.LOCK_EX)
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
sock.listen()
root = Path(os.environ["SIGNALS"])
(root / "port").write_text(str(sock.getsockname()[1]))
(root / "started").write_text(str(Path.cwd()))
(root / "started").rename(root / "ready")
time.sleep(20)
""")
        if stage == "certs":
            tool("generator", 'echo "$PWD" > "$SIGNALS/ready"; exec sleep 20')
            (root / "guard.py").write_text("""
import os, prove
from pathlib import Path
prove.GUARD = ("127.0.0.1", 0)
with prove.proof_guard() as (check, guard):
    prove.worker.generate_certs(Path(os.environ["SIGNALS"]) / "generator", ".", os.environ, (guard,), check)
""")
        if stage == "guard":
            owner = self.enterContext(socket.socket())
            owner.bind(("127.0.0.1", 0))
            (root / "guard.py").write_text(f"""
import prove, time
from pathlib import Path
prove.GUARD = {owner.getsockname()!r}
sleep = time.sleep
def waiting(seconds):
    Path({str(root / 'ready')!r}).write_text(str(Path.cwd()))
    sleep(seconds)
prove.time.sleep = waiting
with prove.proof_guard():
    raise AssertionError("entered occupied guard")
""")
        # Interrupt the fixture from within the owning process. Never
        # target a numeric PID retrieved from a possibly stale file.
        tool("python3", """
case "$*" in
  *lifetime.py*--fixture*)
    if [ "$STAGE" = handoff ]; then echo "$PWD" > "$SIGNALS/ready"; exec sleep 30; fi
    case "$STAGE" in
      checkpoint-signal|supervisor|stalled-supervisor|guard|certs|late-pid|detached-pid|partial-cleanup)
        shift
        exec "$SYSTEM_PYTHON" -I -c '
import os, pathlib, runpy, shutil, signal, sys
if os.environ["STAGE"] == "partial-cleanup":
    remove = shutil.rmtree
    def partial(root):
        remove(root / "db")
        (root / "private.key").touch()
        assert (root / "supervised").exists()
        pathlib.Path(os.environ["SIGNALS"], "interrupted").touch()
        os.kill(os.getpid(), signal.SIGKILL)
    shutil.rmtree = partial
def interrupt(*_):
    if os.path.exists(os.path.join(os.environ["SIGNALS"], "interrupt")):
        if os.environ["STAGE"] == "checkpoint-signal":
            signal.setitimer(signal.ITIMER_REAL, 0)
            os.kill(os.getpid(), signal.SIGTERM)
        else:
            os.kill(os.getpid(), signal.SIGKILL)
signal.signal(signal.SIGALRM, interrupt)
signal.setitimer(signal.ITIMER_REAL, 0.02, 0.02)
sys.argv = sys.argv[1:]
runpy.run_path(sys.argv[0], run_name="__main__")
' "$@" ;;
    esac
    exec "$SYSTEM_PYTHON" "$@" ;;
  *lifetime.py*) exec "$SYSTEM_PYTHON" "$@" ;;
esac
[ "$1" != -I ] || exit 0
mkdir -p venv/bin
cp "$SIGNALS/python" venv/bin/
""")
        tool(
            "python",
            """
case "$*" in
  *unittest*)
    if [ "$STAGE" = runner ]; then exec "$SYSTEM_PYTHON" -I "$SIGNALS/runner.py" "$@"; fi
    if [ "$STAGE" = setup ]; then touch "$SIGNALS/unexpected"; exit 1; fi
    exit 0 ;;
  *prove.py*)
    if [ "$STAGE" = bootstrap ]; then touch "$SIGNALS/unexpected"; exit 1; fi
    if [ "$STAGE" = cleanup ]; then touch reaped; exit 0; fi
    if [ "$STAGE" = guard ] || [ "$STAGE" = certs ]; then
      export PYTHONPATH="$PROOF_PATH:$PYTHONPATH"
      exec "$SYSTEM_PYTHON" "$SIGNALS/guard.py"
    fi
    if [ "$STAGE" = supervisor ]; then
      trap '' TERM
      echo "$PWD" > "$SIGNALS/ready"
      n=0
      while [ ! -e "$SIGNALS/unblock" ] && [ "$n" -lt 100 ]; do sleep 0.05; n=$((n+1)); done
      test -d db && touch "$SIGNALS/retained"
      exit 1
    fi
    if [ "$STAGE" = checkpoint-signal ] || [ "$STAGE" = stopped ] || [ "$STAGE" = checkpoint ] || [ "$STAGE" = partial-cleanup ]; then echo "$PWD" > "$SIGNALS/ready"; exit 0; fi
    case "$STAGE" in
      orphan|stubborn|group)
        trap '' TERM
        "$SYSTEM_PYTHON" "$SIGNALS/listener.py" &
        if [ "$STAGE" = orphan ]; then
          while [ ! -e "$SIGNALS/interrupt" ]; do sleep 0.02; done
          kill -KILL "$$"
        fi
        wait
        exit 1 ;;
    esac
    trap 'sleep 0.1; touch reaped; exit 143' TERM
    echo "$PWD" > "$SIGNALS/ready"
    n=0; while [ "$n" -lt 100 ]; do sleep 0.05; n=$((n+1)); done
    ;;
esac
""",
        )
        launcher = Path(__file__).with_name("fixture_shell.py").resolve()
        command = [sys.executable, "-I", launcher]
        if stage == "suite-loss":
            # Kill the direct owner of the detached test shell, as when the
            # entire suite process group disappears under the outer fixture.
            command.append("--suite")
        inherited = tuple(map(int, os.environ.get("PROOF_SETUP_LEASE", "").split()))
        shell = subprocess.Popen(
            command, pass_fds=inherited, stdin=subprocess.PIPE,
            stderr=subprocess.PIPE if stage == "orphan" else None,
            start_new_session=True,
            env=dict(
                os.environ, PATH=str(root) + os.pathsep + os.environ["PATH"], SIGNALS=str(root), STAGE=stage, SYSTEM_PYTHON=sys.executable,
                PROOF_PATH=os.pathsep.join(sys.path)
            ),
        )
        # Keep the parent-loss writer through communicate(), which
        # otherwise closes stdin before waiting for normal shell cleanup.
        self.addCleanup(shell.stdin.close)
        shell.stdin = None
        self.addCleanup(prove.worker.stop_gateway, shell)
        ready = root / "ready"
        deadline = time.monotonic() + 5
        while not ready.exists() or not ready.stat().st_size:
            self.assertIsNone(shell.poll())
            self.assertLess(time.monotonic(), deadline)
            time.sleep(0.02)
        work = Path(ready.read_text().strip())
        self.assertTrue(work.is_absolute())
        if stage == "suite-loss":
            shell.kill()
            shell.wait(timeout=2)
            end = time.monotonic() + 7
            while work.exists() and time.monotonic() < end:
                time.sleep(0.05)
            self.assertTrue((root / "stopped").exists())
            self.assertFalse(work.exists())
            return
        if stage == "checkpoint-signal":
            self.assertEqual(shell.wait(timeout=5), 143)
            self.assertTrue((root / "stopped").exists())
            self.assertFalse(work.exists())
            return
        if stage in ("setup", "runner"):
            shell.terminate()
            self.assertEqual(shell.wait(timeout=5), 143)
            if stage == "runner":
                self.assertTrue((root / "reaped").exists())
                self.assertEqual((root / "sums").read_text().splitlines(), [
                    "-a 256 -c -", f"-a 256 -c {Path(__file__).resolve().with_name('proto.sha256')}",
                ])
            self.assertFalse((root / "unexpected").exists())
            self.assertFalse(work.exists())
            return
        if stage in ("guard", "certs", "stalled-supervisor", "late-pid", "detached-pid"):
            (root / "interrupt").touch()
            self.assertNotEqual(shell.wait(timeout=5), 0)
            self.assertTrue((root / "stopped").exists())
            self.assertFalse((root / "orphaned").exists())
            self.assertFalse(work.exists())
            return
        if stage == "supervisor":
            (root / "interrupt").touch()
            end = time.monotonic() + 3
            try:
                while not (root / "stopped").exists():
                    self.assertIsNone(shell.poll())
                    self.assertLess(time.monotonic(), end)
                    time.sleep(0.02)
                self.assertTrue(work.exists())
            finally:
                (root / "unblock").touch()
            self.assertNotEqual(shell.wait(timeout=6), 0)
            self.assertTrue((root / "retained").exists())
            self.assertFalse(work.exists())
            return
        if stage in ("stopped", "checkpoint", "partial-cleanup"):
            self.assertEqual(shell.wait(timeout=8) == 0, stage != "partial-cleanup")
            if stage == "partial-cleanup":
                self.assertTrue((root / "interrupted").exists())
            self.assertTrue((root / "stopped").exists())
            self.assertFalse(work.exists())
            return
        if stage == "handoff":
            shell.terminate()
            self.assertEqual(shell.wait(timeout=5), 143)
            self.assertFalse(work.exists())
            self.assertFalse((root / "stopped").exists())
            return
        if stage == "stalled":
            shell.terminate()
            self.assertEqual(shell.wait(timeout=6), 143)
            self.assertTrue((root / "stopped").exists())
            self.assertFalse(work.exists())
            return
        if stage in ("orphan", "stubborn", "group"):
            if stage == "group":
                os.killpg(shell.pid, signal.SIGKILL)
                deadline = time.monotonic() + 6
                while work.exists() and time.monotonic() < deadline:
                    time.sleep(0.05)
            elif stage == "orphan":
                (root / "interrupt").touch()
            else:
                shell.terminate()
            _, errors = shell.communicate(timeout=7)
            self.assertNotEqual(shell.returncode, 0, errors)
            self.assertTrue((root / "stopped").exists())
            self.assertFalse(work.exists())
            with socket.socket() as probe:
                probe.bind(("127.0.0.1", int((root / "port").read_text())))
            return
        if stage in ("startup", "cleanup"):
            os.killpg(shell.pid, signal.SIGTERM)
        else:
            shell.terminate()
        if stage in ("startup", "cleanup", "bootstrap"):
            with self.assertRaises(subprocess.TimeoutExpired):
                shell.wait(timeout=0.1)
            (root / "unblock").touch()
        self.assertEqual(shell.wait(timeout=4), 143)
        self.assertTrue((root / "safe").exists())
        self.assertFalse(work.exists())
        self.assertFalse((root / "unexpected").exists())

    def test_active_inventory_binds_member_and_workspace(self):
        baseline = [{"id": "marker"}]
        workspace = prove.model.Workspace()
        workspace.metadata.id = "id"
        workspace.metadata.name = "managed"
        member = prove.api.WorkspaceMember(principal_subject="principal", role=prove.api.WORKSPACE_ROLE_USER)
        member.metadata.id = "mid"
        member.metadata.name = member.principal_subject
        member.metadata.workspace = workspace.metadata.name
        ws = dict(id="id", name="managed", object_type="workspace", workspace="", payload=workspace.SerializeToString())
        grant = dict(id="mid", name="principal", object_type="workspace_member", workspace="managed", payload=member.SerializeToString())
        def verify(rows):
            prove.Qualification().assert_inventory(baseline, rows, "id", "managed", "principal")

        verify([grant, *baseline, ws])
        member.principal_subject = "wrong"
        for rows in ([ws, grant], [*baseline, ws, ws], [*baseline, ws, grant | {"workspace": "wrong"}],
                     [*baseline, ws, grant | {"payload": member.SerializeToString()}]):
            with self.assertRaises(AssertionError):
                verify(rows)

    def test_persisted_records_detect_leftover_workspace_or_member(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        database = root / "gateway.db"
        database.touch(mode=0o600)
        with closing(sqlite3.connect(database, isolation_level=None)) as db:
            db.execute("PRAGMA journal_mode=WAL")
            db.executescript(SCHEMA)
            db.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                       VALUES ('marker','workspace','inventory-marker',X'01',0,0)""")
            baseline = prove.records(database)
            for kind in ("workspace", "workspace_member"):
                db.execute(
                    """INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                           VALUES ('managed',?,'extra',X'02',1,1)""",
                    (kind,),
                )
                active = prove.records(database)
                self.assertNotEqual(active, baseline)
                db.execute("DELETE FROM objects WHERE id='managed'")
                self.assertNotEqual(prove.records(database), active)
                self.assertEqual(prove.records(database), baseline)
            db.execute("UPDATE objects SET payload=X'03' WHERE id='marker'")
            self.assertNotEqual(prove.records(database), baseline)
