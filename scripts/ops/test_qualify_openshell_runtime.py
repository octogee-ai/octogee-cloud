"""Offline runner regression checks. Pass RUNNER=/path/to/qualify-openshell-runtime.sh to test another copy."""

from contextlib import suppress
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
block_client() {
  if [[ $BLOCK == "$1" ]]; then
    echo $$ > blocked.pid
    exec "$PYTHON" -I -c 'import time; time.sleep(0.8); open("outlived", "w").close(); raise SystemExit(45)'
  fi
}
case "$1" in
  image) touch inspected; block_client inspect; echo amd64 ;;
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
    case "$STARTUP" in
      missing|late|seventh|absent|ambiguous) exit 143 ;;
      empty) : > "$cid"; exit 143 ;;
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
    if [[ $STARTUP == ambiguous ]]; then printf '%064d\n' 8; fi ;;
  rm)
    block_client remove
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
          echo $$ > password.pid
          exec "$PYTHON" -I -c 'import time; time.sleep(0.6); open("password-finished", "w").close(); raise SystemExit(43)'
        fi
        while [[ ! -s owner.pid ]]; do sleep 0.01; done
        if [[ $PASSWORD == hang ]]; then echo $$ > password.pid; exec sleep 10; fi
        echo fake; exit "$PASSWORD" ;;
      *" sh -ec "*) block_client ready ;;
      *"59244:65532"*) role=owner; mode=$OWNER ;;
      *"65532:65532"*) role=collector; mode=$COLLECTOR ;;
      *) exit 98 ;;
    esac
    if [[ -n ${role:-} ]]; then
      echo $$ > "$role.pid"
      if [[ $PASSWORD == delayed ]]; then
        while [[ ! -s password.pid || ! -s owner.pid ]]; do sleep 0.01; done
      elif [[ "$role" == collector && "$PASSWORD" != hang ]]; then
        cmp -s - <(printf 'fake\n') || { echo "fixture credential mismatch" >&2; exit 97; }
      fi
      case "$mode" in
        pass) echo '--- PASS: TestLiveRuntimeCollection (1.11s)' ;;
        skip) echo '--- SKIP: TestLiveRuntimeCollection (0.00s)' ;;
        missing) echo '--- PASS: TestLiveRuntimeCollectionOther (0.00s)' ;;
        hang) exec sleep 10 ;;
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
if [[ ${TRACE_REAP:-} ]]; then echo $$ > ../../leader; fi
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
Path("compiler.pid").write_text(str(os.getpid()))
Path("blocked.pid").write_text(str(os.getppid()))
time.sleep(0.8)
Path("compiler-outlived").touch()
' &
  if [[ ${LEADER_EXIT:-} ]]; then
    while [[ ! -s blocked.pid ]]; do sleep 0.01; done
    exit 46
  fi
  wait
  touch outlived
  exit 46
fi
while [[ "$1" != -o ]]; do shift; done
touch "$2"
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


class RunnerTests(unittest.TestCase):
    def invoke(self, expected, *, interrupt=None, image=IMAGE, during_launch=False,
               during_cleanup=False, relative_temp=False, **modes):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "core/go").mkdir(parents=True)
            (root / "temp").mkdir()
            (root / "python3").symlink_to(sys.executable)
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
            if modes.get("STARTUP") in ("absent", "seventh"):
                # Advance the retry clock by a second per pair of half-second
                # pauses. The daemon exposes the fixture after seven seconds.
                clock = root / "clock"
                clock.write_text("""
ticks=0
sleep() {
  if [[ $1 != 0.5 ]]; then command sleep "$@"; return; fi
  ticks=$((ticks+1))
  if (( ticks % 2 == 0 )); then SECONDS=$((SECONDS+1)); fi
  if (( ticks == 14 )); then touch visible; fi
}
""")
                env["BASH_ENV"] = str(clock)
            if modes.get("BLOCK") and not interrupt and not modes.get("LEADER_EXIT"):
                # Advance Bash's clock only once the offline client has started.
                clock = root / "clock"
                clock.write_text(
                    'sleep() { if [[ -s blocked.pid && ! -f advanced ]]; then '
                    ': > advanced; '
                    'if [[ "$BLOCK" == slow_lookup ]]; then SECONDS=$((SECONDS+4)); '
                    'else SECONDS=$((SECONDS+600)); fi; '
                    'else command sleep "$@"; fi; }\n'
                )
                env["BASH_ENV"] = str(clock)
            if modes.get("TRACE_REAP"):
                # Intercept a released ID in the shell instead of relying on
                # another, unrelated process actually reusing the number.
                hook = root / "probe"
                hook.write_text("""
kill() {
  if [[ -s leader && ${!#} == "-$(<leader)" ]] && ! builtin kill -0 "$(<leader)" 2>/dev/null; then
    touch unsafe-signal
    return 1
  fi
  builtin kill "$@"
}
""")
                env["BASH_ENV"] = str(hook)
            runner = RUNNER
            if modes.get("NO_WAITID"):
                runner = root / "missing-waitid.sh"
                marker = "import os, signal, subprocess, sys, time"
                source = RUNNER.read_text()
                self.assertEqual(source.count(marker), 1)
                runner.write_text(source.replace(
                    marker, marker + '\nif hasattr(os, "waitid"): del os.waitid'
                ))
            if during_cleanup:
                runner = root / "cleanup.sh"
                marker = "trap - EXIT"
                source = RUNNER.read_text()
                self.assertEqual(source.count(marker), 1)
                runner.write_text(source.replace(marker, marker + '\ntouch second\nkill -TERM "$$"'))
            if during_launch:
                # Signal the parent at the exact boundary between fork and
                # registration. The child cannot open its FIFO until later.
                runner = root / "registration.sh"
                marker = "credential=$!"
                source = RUNNER.read_text()
                self.assertEqual(source.count(marker), 1)
                runner.write_text(source.replace(marker, 'echo "$!" > writer.pid\nkill -TERM "$$"\n' + marker))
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
                    if interrupt:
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
                        proc.send_signal(interrupt)
                    try:
                        if during_launch:
                            proc.wait(timeout=3)
                            out = "termination during client registration"
                            self.assertTrue((root / "writer.pid").is_file())
                        else:
                            out, _ = proc.communicate(timeout=3)
                    except subprocess.TimeoutExpired:
                        self.fail("runner left a client waiting on exit")
                    if image != IMAGE:
                        self.assertFalse((root / "inspected").exists(), out)
                        self.assertEqual(proc.returncode, expected, out)
                        return
                    self.assertEqual(proc.returncode, expected, out)
                    if modes.get("NO_WAITID"):
                        self.assertIn("os.waitid", out)
                        self.assertFalse((root / "go-started").exists(), out)
                    if during_cleanup:
                        self.assertTrue((root / "second").exists(), out)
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
                        "invalid", "build", "bad_nonce", "ambiguous", "absent"
                    ):
                        self.assertFalse((root / "removed").exists(), out)
                    else:
                        self.assertTrue((root / "removed").exists(), out)
                        self.assertEqual(
                            (root / "removed").read_text().splitlines(), [f"{7:064d}"]
                        )
                    if blocked == "launch" or startup in (
                        "missing", "empty", "ambiguous", "late", "absent", "seventh"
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
                    if blocked in ("lookup", "remove") or startup == "absent":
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
                    if modes.get("TRACE_REAP"):
                        self.assertTrue((root / "leader").is_file())
                        self.assertFalse((root / "unsafe-signal").exists(), out)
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
                finally:
                    # Normal teardown already reaped the entire fixture group.
                    with suppress(ProcessLookupError):
                        os.killpg(proc.pid, signal.SIGKILL)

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
        self.invoke(0, TRACE_REAP="yes")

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

    def test_cleanup_signal_preserves_original_failure(self):
        self.invoke(45, STARTUP="fail", during_cleanup=True)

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
