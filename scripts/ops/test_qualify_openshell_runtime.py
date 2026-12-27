"""Offline runner regression checks. Pass RUNNER=/path/to/qualify-openshell-runtime.sh to test another copy."""

from contextlib import suppress
from unittest.mock import patch
import csv
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest

RUNNER = Path(
    os.getenv("RUNNER", Path(__file__).with_name("qualify-openshell-runtime.sh"))
).resolve()
IMAGE = "postgres@sha256:" + "1" * 64
DOCKER = """#!/bin/bash
set -eu
# A client can be killed between open and write during registration.
publish_pid() {
  echo $$ > "$1.pending.$$"
  mv "$1.pending.$$" "$1.pid"
}
# The runner owns separate sessions. Even if it dies before cleanup,
# no mock should depend indefinitely on another mock publishing a PID.
wait_for_marker() {
  local deadline=$((SECONDS + 3))
  until [[ -s "$1" ]]; do
    if [[ ! -e waits-open ]] || (( SECONDS >= deadline )); then exit 96; fi
    sleep 0.02
  done
}
block_client() {
  if [[ $BLOCK == "$1" ]]; then
    publish_pid blocked
    exec "$PYTHON" -I -c 'import time; time.sleep(0.8); open("outlived", "w").close(); raise SystemExit(45)'
  fi
}
context=${DOCKER_CONTEXT:-original}
if [[ -e switched && ! ${DOCKER_CONTEXT:-} ]]; then context=other; fi
if [[ $1 == context && $2 == show ]]; then
  touch resolved
  echo "$context"
  exit 0
fi
endpoint=unix:///$context.sock
if [[ -e edited ]]; then endpoint=unix:///replacement.sock; fi
if [[ ${NONLOCAL_CONTEXT:-} ]]; then endpoint=ssh://remote; fi
if [[ $1 == context && $2 == inspect ]]; then
  touch resolved
  echo "$endpoint"
  exit 0
fi
if [[ ! ${DOCKER_CONTEXT:-} && ${DOCKER_HOST:-} ]]; then endpoint=$DOCKER_HOST; fi
echo "$endpoint" >> endpoints
case "$1" in
  image)
    touch inspected
    if [[ ${SWITCH_CONTEXT:-} ]]; then touch switched; fi
    block_client inspect
    echo amd64 ;;
  run)
    touch launched
    printf '%s\n' "$@" > run-args
    id=$(printf '%064d' 7)
    while (( $# > 1 )); do
      case "$1" in
        --label) echo "$2" > label ;;
        --cidfile) cid=$2 ;;
        --tmpfs) echo "$2" >> mounts ;;
      esac
      shift
    done
    block_client launch
    if [[ ${EDIT_CONTEXT:-} ]]; then touch edited; fi
    case "$STARTUP" in
      missing|late|seventh|absent|ambiguous) exit 143 ;;
      empty) : > "$cid"; exit 143 ;;
      partial|partial-ambiguous) printf 'abcdef123456' > "$cid"; exit 143 ;;
      invalid) id=unrelated ;;
    esac
    printf '%s' "$id" > "$cid"
    block_client created
    if [[ $STARTUP != ok ]]; then exit 45; fi
    echo "$id" ;;
  ps)
    if [[ "$*" == "ps --all --quiet --no-trunc --filter id=$(printf '%064d' 7)" ]]; then
      touch checked-removal
      if [[ ${AUTO_REMOVED:-} != yes ]]; then printf '%064d\n' 7; fi
      exit 0
    fi
    echo query >> queried
    block_client lookup
    if [[ ! -s blocked.pid ]]; then block_client slow_lookup; fi
    [[ -s label && "$*" == "ps --all --quiet --no-trunc --filter label=$(cat label)" ]]
    if [[ $STARTUP == absent || ( $STARTUP == seventh && ! -e visible ) ]]; then exit 0; fi
    if [[ $STARTUP == late && ! -e visible ]]; then touch visible; exit 0; fi
    printf '%064d\n' 7
    if [[ $STARTUP == ambiguous || $STARTUP == partial-ambiguous ]]; then printf '%064d\n' 8; fi ;;
  rm)
    block_client remove
    if [[ ${INTERRUPT_REMOVAL:-} ]]; then
      kill -INT "$PPID"
      touch removal-signalled
    fi
    shift
    options=1
    for target in "$@"; do
      if (( options )); then
        case "$target" in
          --) options=0; continue ;;
          -v|--volumes|-fv|-vf) touch volumes-removed; continue ;;
          -f|--force) continue ;;
          -*) exit 98 ;;
        esac
      fi
      printf '%s\n' "$target" >> removed
    done
    exit "$REMOVE" ;;
  exec)
    case "$*" in
      *" date +%s") block_client stamp; echo 1 ;;
      *" cat /tmp/password")
        if [[ $PASSWORD == delayed ]]; then
          publish_pid password
          exec "$PYTHON" -I -c 'import time; time.sleep(0.6); open("password-finished", "w").close(); raise SystemExit(43)'
        fi
        wait_for_marker owner.pid
        if [[ $PASSWORD == hang ]]; then publish_pid password; wait_for_marker never; fi
        echo fake; exit "$PASSWORD" ;;
      *" sh -ec "*) block_client ready ;;
      *"59244:65532"*) role=owner; mode=$OWNER ;;
      *"65532:65532"*) role=collector; mode=$COLLECTOR ;;
      *) exit 98 ;;
    esac
    if [[ -n ${role:-} ]]; then
      publish_pid "$role"
      if [[ $PASSWORD == delayed ]]; then
        wait_for_marker password.pid
        wait_for_marker owner.pid
      elif [[ "$role" == collector && "$PASSWORD" != hang ]]; then
        cmp -s - <(printf 'fake\n') || { echo "fixture credential mismatch" >&2; exit 97; }
      fi
      case "$mode" in
        pass) echo '--- PASS: TestLiveRuntimeCollection (1.11s)' ;;
        skip) echo '--- SKIP: TestLiveRuntimeCollection (0.00s)' ;;
        missing) echo '--- PASS: TestLiveRuntimeCollectionOther (0.00s)' ;;
        hang) wait_for_marker never ;;
        fail) exit 42 ;;
      esac
      echo PASS
    fi ;;
  *) exit 99 ;;
esac
"""


GO = """#!/bin/bash
set -eu
touch ../../go-started
[[ "$TMPDIR" = /* ]] || { echo "relative build TMPDIR" >&2; exit 48; }
if [[ $STARTUP == build ]]; then exit 46; fi
if [[ ${CHECK_CACHE_ONLY:-} ]]; then
  printf '%s\n' "$GOPROXY" "$GONOPROXY" "$GOSUMDB" "$GOTOOLCHAIN" > ../../goenv
fi
if [[ $BLOCK == build ]]; then
  cd ../..
  "$PYTHON" -I -c '
import os, time
from pathlib import Path
scratch = Path(os.environ.get("GOTMPDIR", os.environ["TMPDIR"]))
partial = scratch / "go-build123" / "b001"
partial.mkdir(parents=True)
(partial / "partial.a").touch()
for name, pid in (("compiler", os.getpid()), ("blocked", os.getppid())):
    pending = Path(name + ".pending")
    pending.write_text(str(pid))
    pending.replace(name + ".pid")
time.sleep(0.8)
Path("compiler-outlived").touch()
' &
  if [[ ${LEADER_EXIT:-} ]]; then
    deadline=$((SECONDS + 2))
    while [[ ! -s blocked.pid ]] && (( SECONDS < deadline )); do sleep 0.01; done
    exit 46
  fi
  wait
  touch outlived
  exit 46
fi
while [[ "$1" != -o ]]; do shift; done
touch "$2"
if [[ ${CHECK_BIND:-} ]]; then echo "$2" > ../../binary-path; fi
"""


def compiler_running(pid):
    # A container's PID 1 may not reap an orphaned compiler. Signal zero
    # still succeeds for zombies, but they can no longer execute or hold files.
    try:
        os.kill(pid, 0)
        if sys.platform == "linux":
            stat = Path(f"/proc/{pid}/stat").read_bytes()
            return not stat.rpartition(b") ")[2].startswith(b"Z ")
    except (ProcessLookupError, FileNotFoundError):
        return False
    return True


def stop_runner(proc, root):
    # Let the supervisor reap its own clients first. On a hard failure,
    # release mock waits without sending signals to saved client PIDs.
    proc.terminate()
    try:
        proc.wait(timeout=2)
    except subprocess.TimeoutExpired:
        (root / "waits-open").unlink(missing_ok=True)
        if proc.returncode is None:
            with suppress(ProcessLookupError):
                os.killpg(proc.pid, signal.SIGKILL)
            proc.wait(timeout=2)


# Inject hooks into the isolated runner interpreter, leaving the supervisor
# itself and the test process untouched. Support both -c and stdin scripts.
PROBE = r'''import os, signal, subprocess, sys, time, secrets
from pathlib import Path

if sys.argv[2] == "-c":
    source, sys.argv = sys.argv[3], ["-c", *sys.argv[4:]]
else:
    source, sys.argv = sys.stdin.read(), ["-", *sys.argv[3:]]
m = os.environ
stage = m["STARTUP"]
blocked = m["BLOCK"]
if m.get("NO_WAITID"):
    del os.waitid
if stage == "bad_nonce":
    secrets.token_hex = lambda n: "invalid"

clock, delay, offset = time.monotonic, time.sleep, 0
def sleep(duration):
    global offset
    if duration == 0.5 and stage in ("seventh", "absent"):
        offset += duration
        if offset >= 7:
            Path("visible").touch()
    elif blocked and m.get("FAST_CLOCK") and not offset and Path("blocked.pid").is_file():
        offset = 4 if blocked == "slow_lookup" else 600
    else:
        delay(duration)
time.monotonic = lambda: clock() + offset
time.sleep = sleep

if m.get("TRACE_REAP"):
    waitid, killpg = os.waitid, os.killpg
    race = m.get("DARWIN_EPERM")
    if race:
        sys.platform = "darwin"
    reaped = set()
    def note(pid, action):
        with open("trace", "a") as log:
            print(pid, action, file=log)
    class Child(subprocess.Popen):
        def __init__(self, args, *rest, **kwargs):
            super().__init__(args, *rest, **kwargs)
            note(self.pid, Path(args[0]).name)
        def wait(self, *args, **kwargs):
            note(self.pid, "wait")
            if race == "live" and self.returncode is None:
                # Keep the blocked client live through the second observation.
                os.kill(self.pid, signal.SIGKILL)
            reaped.add(self.pid)
            return super().wait(*args, **kwargs)
    def observe(kind, pid, flags):
        result = waitid(kind, pid, flags)
        if flags & os.WNOWAIT:
            note(pid, "observe")
        return result
    def stop(pid, sig):
        if pid in reaped:
            raise AssertionError("signal after wait")
        note(pid, "signal")
        if race:
            flags = os.WEXITED | os.WNOHANG | os.WNOWAIT
            assert not waitid(os.P_PID, pid, flags), "client already exited"
            if race == "exited":
                # Make the real client a waitable zombie between the
                # supervisor's observation and the simulated Darwin EPERM.
                os.kill(pid, signal.SIGKILL)
                for _ in range(100):
                    if waitid(os.P_PID, pid, flags):
                        break
                    delay(0.005)
                else:
                    raise AssertionError("client did not exit")
            raise PermissionError("simulated Darwin EPERM")
        return killpg(pid, sig)
    subprocess.Popen, os.waitid, os.killpg = Child, observe, stop

exec(compile(source, "runner", "exec"), {"__name__": "__main__"})
'''


class RunnerTests(unittest.TestCase):
    def invoke(self, expected, *, interrupt=None, image=IMAGE, during_launch=False,
               during_cleanup=False, relative_temp=False, harness_timeout=False, **modes):
        prefix = "mock, path " if modes.get("CHECK_BIND") else "fixture-"
        with tempfile.TemporaryDirectory(prefix=prefix) as tmp:
            root = Path(tmp)
            (root / "waits-open").touch()
            (root / "core/go").mkdir(parents=True)
            (root / "temp").mkdir()
            (root / "probe.py").write_text(PROBE)
            (root / "python3").write_text('#!/bin/bash\nexec "$PYTHON" -I "$PWD/probe.py" "$@"\n')
            (root / "python3").chmod(0o755)
            for name, script in {"docker": DOCKER, "go": GO}.items():
                (root / name).write_text(script)
                (root / name).chmod(0o755)
            if modes.get("STARTUP") == "bad_nonce":
                (root / "od").write_text("#!/bin/bash\necho malformed\n")
                (root / "od").chmod(0o755)
            env = dict(
                PATH=tmp + ":/bin:/usr/bin",
                TMPDIR="temp" if relative_temp else str(root / "temp"),
                PYTHON=sys.executable,
                BLOCK="",
                STARTUP="ok",
                REMOVE="0",
                PASSWORD="0",
                OWNER="pass",
                COLLECTOR="pass",
            )
            env.update(modes)
            if modes.get("BLOCK") and not interrupt and not modes.get("LEADER_EXIT"):
                env["FAST_CLOCK"] = "1"
            runner = RUNNER
            if during_launch or during_cleanup:
                source = runner.read_text()
                marker = "    active.add(child)" if during_launch else "    cleaning = True"
                self.assertEqual(source.count(marker), 1)
                if during_launch:
                    injection = """
    if args[-1] == "/tmp/password":
        Path("writer.pending").write_text(str(child.pid))
        Path("writer.pending").replace("writer.pid")
        os.kill(os.getpid(), signal.SIGTERM)
"""
                    source = source.replace(marker, injection + marker)
                else:
                    source = source.replace(marker, marker + """
    Path("second").touch()
    os.kill(os.getpid(), signal.SIGTERM)
""")
                runner = root / "boundary.sh"
                runner.write_text(source)
            with subprocess.Popen(
                ["/bin/bash", runner, image],
                cwd=root,
                env=env,
                start_new_session=True,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
            ) as proc:
                try:
                    if interrupt or harness_timeout:
                        roles = ["blocked"] if modes.get("BLOCK") else ["owner", "collector"]
                        if modes.get("PASSWORD") == "hang":
                            roles.append("password")
                        for _ in range(200):
                            if all(
                                f.is_file() and f.stat().st_size
                                for f in (root / f"{r}.pid" for r in roles)
                            ):
                                break
                            time.sleep(0.01)
                        else:
                            self.fail("fixture clients did not start")
                        if interrupt:
                            proc.send_signal(interrupt)
                    try:
                        if during_launch:
                            proc.wait(timeout=3)
                            out = "termination during client registration"
                            self.assertTrue((root / "writer.pid").is_file())
                        else:
                            out, _ = proc.communicate(timeout=0 if harness_timeout else 3)
                    except subprocess.TimeoutExpired:
                        stop_runner(proc, root)
                        if not harness_timeout:
                            self.fail("runner left a client waiting on exit")
                        out = "harness timeout after all three mock clients started"
                    if image != IMAGE or modes.get("NONLOCAL_CONTEXT"):
                        self.assertFalse((root / "inspected").exists(), out)
                        self.assertFalse((root / "go-started").exists(), out)
                        self.assertEqual(proc.returncode, expected, out)
                        return
                    self.assertEqual(proc.returncode, expected, out)
                    if modes.get("NO_WAITID"):
                        self.assertIn("os.waitid", out)
                        self.assertFalse((root / "go-started").exists(), out)
                    if during_cleanup:
                        self.assertTrue((root / "second").exists(), out)
                    if modes.get("INTERRUPT_REMOVAL"):
                        self.assertTrue((root / "removal-signalled").exists(), out)
                    if modes.get("BLOCK") == "build":
                        self.assertTrue((root / "compiler.pid").exists(), out)
                        self.assertFalse((root / "compiler-outlived").exists(), out)
                    if modes.get("OWNER") == "hang":
                        self.assertTrue((root / "owner.pid").exists(), out)
                    if modes.get("PASSWORD") == "delayed":
                        self.assertTrue((root / "password.pid").exists(), out)
                        self.assertFalse((root / "password-finished").exists(), out)
                    if modes.get("CHECK_CACHE_ONLY"):
                        self.assertEqual(
                            (root / "goenv").read_text().splitlines(),
                            ["off", "none", "off", "local"],
                        )
                    blocked = modes.get("BLOCK")
                    if blocked:
                        self.assertTrue((root / "blocked.pid").is_file(), out)
                        self.assertFalse((root / "outlived").exists(), out)
                    startup = modes.get("STARTUP")
                    if blocked in ("build", "inspect") or startup in ("build", "bad_nonce"):
                        self.assertFalse((root / "launched").exists(), out)
                    if blocked in ("build", "inspect", "lookup", "remove") or startup in (
                        "build", "bad_nonce", "ambiguous", "partial-ambiguous", "absent"
                    ):
                        self.assertFalse((root / "removed").exists(), out)
                    else:
                        self.assertTrue((root / "removed").exists(), out)
                        self.assertEqual(
                            (root / "removed").read_text().splitlines(), [f"{7:064d}"]
                        )
                    if blocked == "launch" or startup in (
                        "missing", "empty", "ambiguous", "late", "absent", "seventh",
                        "invalid", "partial", "partial-ambiguous"
                    ):
                        self.assertTrue((root / "queried").exists(), out)
                        self.assertRegex(
                            (root / "label").read_text().strip(),
                            r"^com\.octogee\.openshell-runtime=[0-9a-f]{32}$",
                        )
                    else:
                        self.assertFalse((root / "queried").exists(), out)
                    if blocked == "slow_lookup":
                        self.assertIn("Docker ps timed out", out)
                    if startup == "late" or blocked == "slow_lookup":
                        self.assertEqual((root / "queried").read_text().splitlines(), ["query", "query"])
                    if blocked in ("lookup", "remove") or startup in ("absent", "ambiguous", "partial-ambiguous"):
                        self.assertIn("cleanup failed", out)
                        self.assertIn((root / "label").read_text().strip(), out)
                    if modes.get("VOLUMES"):
                        self.assertTrue((root / "volumes-removed").exists(), out)
                        mounts = (root / "mounts").read_text().splitlines()
                        for directory in ("/var/lib/postgresql", "/var/lib/postgresql/data"):
                            self.assertIn(directory + ":rw,nosuid,nodev,noexec", mounts)
                    self.assertEqual(list((root / "temp").iterdir()), [], out)
                    for marker in root.glob("*.pid"):
                        pid = int(marker.read_text())
                        if marker.name == "compiler.pid":
                            self.assertFalse(compiler_running(pid), out)
                        else:
                            with self.assertRaises(ProcessLookupError):
                                os.kill(pid, 0)
                    if modes.get("EDIT_CONTEXT"):
                        self.assertTrue((root / "edited").exists(), out)
                    if modes.get("SWITCH_CONTEXT") or modes.get("EDIT_CONTEXT"):
                        context = modes.get("DOCKER_CONTEXT", "original")
                        host = modes.get("DOCKER_HOST") if not modes.get("DOCKER_CONTEXT") else None
                        self.assertEqual(set((root / "endpoints").read_text().splitlines()),
                                         {host or f"unix:///{context}.sock"})
                        self.assertEqual((root / "resolved").exists(), not host)
                    if modes.get("CHECK_BIND"):
                        args = (root / "run-args").read_text().splitlines()
                        self.assertNotIn("-v", args)
                        self.assertIn("--mount", args)
                        binary = (root / "binary-path").read_text().strip()
                        self.assertIn("mock, path ", binary)
                        mount = args[args.index("--mount") + 1]
                        self.assertEqual(next(csv.reader([mount])), [
                            "type=bind", "source=" + binary, "target=/live.test", "readonly",
                        ])
                    if modes.get("TRACE_REAP"):
                        commands = {}
                        for line in (root / "trace").read_text().splitlines():
                            pid, action = line.split()
                            commands.setdefault(pid, []).append(action)
                        target = modes["TRACE_REAP"]
                        traces = [steps for steps in commands.values() if steps[0] == target]
                        race = modes.get("DARWIN_EPERM")
                        self.assertEqual(len(traces), 1 if race or target == "go" else 9)
                        ending = ["signal", "observe", "wait"] if race else ["signal", "wait"]
                        for steps in traces:
                            self.assertEqual(set(steps[1:-len(ending)]), {"observe"}, steps)
                            self.assertEqual(steps[-len(ending):], ending, steps)
                        if race == "live":
                            self.assertIn("simulated Darwin EPERM", out)
                    if modes.get("CHECK_LIFETIME"):
                        args = (root / "run-args").read_text().splitlines()
                        self.assertIn("--rm", args)
                        self.assertIn("--init", args)
                        entry = args.index("--entrypoint")
                        self.assertEqual(
                            args[entry + 1:entry + 8],
                            ["timeout", image, "-s", "KILL", "180", "sh", "-ec"],
                        )
                    if modes.get("AUTO_REMOVED"):
                        self.assertTrue((root / "checked-removal").is_file())
                        self.assertNotIn("cleanup failed", out)
                    elif modes.get("REMOVE"):
                        self.assertIn("cleanup", out)
                except BaseException:
                    if proc.returncode is None:
                        stop_runner(proc, root)
                    raise

    def test_unpinned_image(self):
        self.invoke(2, image="postgres:latest")
        self.invoke(2, image="other@sha256:" + "0" * 64)

    def test_requires_both_named_passes(self):
        self.invoke(0)
        for role in ("OWNER", "COLLECTOR"):
            for status in ("missing", "skip"):
                with self.subTest(role=role, status=status):
                    self.invoke(1, **{role: status})

    def test_created_container_removed_on_startup_failure(self):
        self.invoke(45, STARTUP="fail")

    def test_interrupted_creation_recovers_missing_or_empty_cid(self):
        for state in ("missing", "empty"):
            with self.subTest(state=state):
                self.invoke(143, STARTUP=state)

    def test_term_during_blocked_launch_recovers_by_label(self):
        self.invoke(143, BLOCK="launch", interrupt=signal.SIGTERM)

    def test_stalled_launch_times_out_and_recovers_by_label(self):
        self.invoke(124, BLOCK="launch")

    def test_label_recovery_observes_seventh_second(self):
        self.invoke(143, STARTUP="seventh")

    @unittest.skipUnless(sys.platform == "linux", "requires Linux procfs")
    def test_compiler_zombie_is_not_running(self):
        self.assertTrue(compiler_running(os.getpid()))
        with subprocess.Popen(["/bin/true"]) as child:
            os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOWAIT)
            os.kill(child.pid, 0)
            self.assertFalse(compiler_running(child.pid))

    def test_cache_only_build(self):
        self.invoke(
            0, CHECK_CACHE_ONLY="yes", GOPROXY="direct", GONOPROXY="*",
            GOSUMDB="sum.golang.org", GOTOOLCHAIN="auto",
        )

    def test_missing_waitid_before_build(self):
        self.invoke(2, STARTUP="build", NO_WAITID="yes")

    def test_no_group_signal_after_build_reap(self):
        self.invoke(0, TRACE_REAP="go")

    def test_darwin_termination_race_rechecks_before_reaping(self):
        self.invoke(124, BLOCK="inspect", TRACE_REAP="docker", DARWIN_EPERM="exited", DOCKER_HOST="unix:///test.sock")

    def test_darwin_permission_error_for_live_child_is_preserved(self):
        self.invoke(1, BLOCK="inspect", TRACE_REAP="docker", DARWIN_EPERM="live", DOCKER_HOST="unix:///test.sock")

    def test_docker_group_signals_precede_reap(self):
        self.invoke(0, TRACE_REAP="docker")

    def test_completed_runner_never_signalled(self):
        with patch("os.killpg") as terminate:
            self.invoke(0)
            terminate.assert_not_called()

    def test_harness_timeout_drains_mock_clients(self):
        self.invoke(143, harness_timeout=True, OWNER="hang", PASSWORD="hang", COLLECTOR="hang")

    def test_mock_password_wait_has_hard_limit(self):
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "waits-open").touch()
            # A fake credential client can start before the owner publishes
            # its PID. It must terminate even if the runner never returns.
            client = subprocess.run(
                ["/bin/bash", "-c", DOCKER, "docker", "exec", "fixture", "cat", "/tmp/password"],
                cwd=tmp, env={"PATH": "/usr/bin:/bin", "BLOCK": "", "PASSWORD": "0"},
                capture_output=True, timeout=5,
            )
            self.assertEqual(client.returncode, 96, client.stderr)

    def test_context_switch_keeps_fixture_target(self):
        self.invoke(0, SWITCH_CONTEXT="yes")
        self.invoke(143, SWITCH_CONTEXT="yes", STARTUP="missing")

    def test_explicit_docker_target_is_preserved(self):
        self.invoke(0, SWITCH_CONTEXT="yes", DOCKER_HOST="unix:///test.sock")
        self.invoke(0, SWITCH_CONTEXT="yes", DOCKER_CONTEXT="chosen")

    def test_named_context_endpoint_edit_keeps_original_socket(self):
        self.invoke(0, EDIT_CONTEXT="yes", DOCKER_CONTEXT="chosen", DOCKER_HOST="unix:///ignored.sock",
                    REMOVE="1", AUTO_REMOVED="yes")
        self.invoke(143, EDIT_CONTEXT="yes", STARTUP="missing")

    def test_nonlocal_named_context_stops_before_build(self):
        self.invoke(1, NONLOCAL_CONTEXT="yes", DOCKER_CONTEXT="remote")

    def test_bind_mount_requires_existing_source(self):
        self.invoke(0, CHECK_BIND="yes")

    def test_fixture_has_independent_lifetime(self):
        self.invoke(0, CHECK_LIFETIME="yes")

    def test_auto_removed_fixture_is_clean(self):
        self.invoke(0, REMOVE="1", AUTO_REMOVED="yes")
        self.invoke(45, STARTUP="fail", REMOVE="1", AUTO_REMOVED="yes")

    def test_failed_build_leader_leaves_no_compiler(self):
        self.invoke(46, BLOCK="build", LEADER_EXIT="yes")

    def test_term_stops_go_build_and_compiler(self):
        self.invoke(143, BLOCK="build", interrupt=signal.SIGTERM)

    def test_build_deadline_stops_compiler(self):
        self.invoke(124, BLOCK="build")

    def test_second_term_during_cleanup(self):
        self.invoke(143, BLOCK="launch", interrupt=signal.SIGTERM, during_cleanup=True)

    def test_term_after_success_still_cleans_up(self):
        self.invoke(143, during_cleanup=True)

    def test_signal_during_removal_finishes_cleanup(self):
        self.invoke(130, INTERRUPT_REMOVAL="yes")

    def test_first_signal_wins_during_cleanup(self):
        self.invoke(143, during_cleanup=True, INTERRUPT_REMOVAL="yes")

    def test_cleanup_signal_preserves_original_failure(self):
        self.invoke(45, STARTUP="fail", during_cleanup=True)
        self.invoke(42, OWNER="fail", INTERRUPT_REMOVAL="yes")

    def test_relative_tmpdir(self):
        self.invoke(0, relative_temp=True)

    def test_retries_timed_out_label_lookup(self):
        self.invoke(143, BLOCK="slow_lookup", STARTUP="missing", VOLUMES="check")

    def test_stalled_cleanup_reports_unresolved_label(self):
        self.invoke(143, BLOCK="lookup", STARTUP="missing")
        self.invoke(45, BLOCK="remove", STARTUP="fail")
        self.invoke(1, BLOCK="remove")

    def test_stalled_readiness_clients_release_fixture(self):
        for stage in ("inspect", "created", "ready", "stamp"):
            with self.subTest(stage=stage):
                self.invoke(143, BLOCK=stage, interrupt=signal.SIGTERM)
                self.invoke(124, BLOCK=stage)

    def test_interrupted_creation_recovers_late_container(self):
        self.invoke(143, STARTUP="late")

    def test_missing_container_reports_unresolved_label(self):
        self.invoke(143, STARTUP="absent")

    def test_ambiguous_label_never_removed(self):
        self.invoke(143, STARTUP="ambiguous")

    def test_no_lookup_before_launch(self):
        self.invoke(46, STARTUP="build")

    def test_invalid_nonce_never_launches_or_queries(self):
        self.invoke(1, STARTUP="bad_nonce")

    def test_postgres_anonymous_volume_cleanup(self):
        self.invoke(0, VOLUMES="check")

    def test_invalid_cid_never_removed(self):
        self.invoke(45, STARTUP="invalid")

    def test_partial_id_uses_only_unique_label(self):
        self.invoke(143, STARTUP="partial", VOLUMES="check")
        self.invoke(143, STARTUP="partial-ambiguous")

    def test_failed_collector_preempts_delayed_password(self):
        self.invoke(42, OWNER="hang", COLLECTOR="fail", PASSWORD="delayed")

    def test_failed_owner_preempts_delayed_password(self):
        self.invoke(42, OWNER="fail", COLLECTOR="hang", PASSWORD="delayed")

    def test_cleanup_failure(self):
        self.invoke(1, REMOVE="55")

    def test_primary_failure_preserved(self):
        self.invoke(42, OWNER="hang", COLLECTOR="fail", REMOVE="55")

    def test_owner_failure(self):
        self.invoke(42, OWNER="fail")

    def test_password_failure(self):
        self.invoke(43, OWNER="hang", PASSWORD="43")

    def test_signal_during_password(self):
        self.invoke(
            143,
            OWNER="hang",
            PASSWORD="hang",
            COLLECTOR="hang",
            interrupt=signal.SIGTERM,
        )

    def test_signal_during_registration(self):
        self.invoke(143, during_launch=True)

    def test_signals(self):
        for sig in (signal.SIGINT, signal.SIGTERM):
            with self.subTest(sig=sig):
                self.invoke(128 + sig, OWNER="hang", COLLECTOR="hang", interrupt=sig)


if __name__ == "__main__":
    unittest.main()
