from concurrent.futures import ThreadPoolExecutor
from contextlib import suppress
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import unittest.mock as mock
import uuid


class Clock:
    """Time that passes only when the code under test sleeps."""

    def __init__(self):
        self.now = 0
        self.due = []

    def at(self, moment, action):
        self.due.append((moment, action))

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds
        for event in [event for event in self.due if event[0] <= self.now]:
            self.due.remove(event)
            event[1]()


class ShutdownTest(unittest.TestCase):
    def test_startup_rejects_occupied_fixture_before_cleanup(self):
        owner = str(uuid.uuid4())
        with tempfile.TemporaryDirectory(prefix=f"openshell-{owner}-", dir="/tmp") as tmp:
            work = Path(tmp)
            (work / "db").mkdir()
            keep = work / "db" / "existing"
            keep.write_text("retained")
            script = Path(__file__).with_name("startup.sh").resolve()
            # No real database or Docker commands can run in this test.
            with tempfile.TemporaryDirectory() as tools:
                (Path(tools) / "python3").symlink_to(sys.executable)
                result = subprocess.run(["/bin/bash", script, "fixture", "config", tmp, owner],
                                        env={"PATH": tools}, capture_output=True, timeout=3)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(b"empty private fixture", result.stderr)
            self.assertEqual(keep.read_text(), "retained")

    def test_detached_database_with_delayed_pid(self):
        stop = runpy.run_path(str(Path(__file__).with_name("fixtures.py")))["stop_database"]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "starting-db").touch()
            (root / "db").mkdir()
            pid = root / "db/postmaster.pid"
            tool = root / "pg_ctl"
            tool.write_text('#!/bin/sh\ncase "$*" in *status*) exit 3;; *stop*) mv "$2/postmaster.pid" "$2/stopped";; esac\n')
            tool.chmod(0o700)
            with mock.patch.dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]):
                timer = threading.Timer(0.4, pid.touch)
                timer.start()
                try:
                    stop(root)
                finally:
                    timer.join()
                self.assertTrue((root / "db/stopped").exists())

    def test_successful_fallback_preserves_fixture_result(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, body in {
                "docker": "exit 0",
                "pg_ctl": """
case "$*" in
  *"-m fast -t 3"*) touch fast; exit 1;;
  *"-m immediate"*) touch stopped;;
  *status*) if test -e stopped; then exit 3; fi;;
  *) exit 4;;
esac
""",
            }.items():
                tool = root / name
                tool.write_text("#!/bin/sh\nset -eu\n" + body)
                tool.chmod(0o700)
            script = """
set -eu
source "$1"
owner=fixture
network_id=
container_id=
work=$PWD/work
mkdir -p "$work/db"
touch "$work/db/postmaster.pid"
trap cleanup EXIT
exit 0
"""
            subprocess.run(["bash", "-c", script, "_", library], cwd=root, timeout=5, check=True,
                           env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]))
            self.assertTrue((root / "fast").exists())
            self.assertTrue((root / "stopped").exists())
            self.assertFalse((root / "work").exists())

    def test_meter_smoke_reconciles_only_its_container(self):
        checks = Path(__file__).with_name("fixtures.py").resolve()

        def smoke(stage, expected):
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                docker = root / "docker"
                docker.write_text("""#!/bin/sh
set -eu
id=$(printf '%064d' 1)
case "$1 $2" in
  "run --label")
    test "$*" = "run --label $3 --pull=never --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges meter:fixture"
    echo "$3" > owner
    touch ready
    case "$STAGE" in
      cancel|timeout) exec sleep 30;;
      unexpected) echo unexpected; exit 1;;
      *) echo 'invalid TEST meter configuration or input' >&2; exit 1;;
    esac;;
  "container ls")
    # An unfiltered query includes an unrelated container.
    if [ "$*" != "container ls --quiet --no-trunc --filter label=$(cat owner) --all" ]; then
      printf '%064d' 2
    elif [ ! -e first ]; then touch first
    elif [ ! -e removed ]; then echo "$id"
    else touch confirmed; fi;;
  "container rm")
    if [ "$*" = "container rm --force $id" ]; then touch removed; else touch wrong; fi;;
  *) touch wrong; exit 1;;
esac
""")
                docker.chmod(0o700)
                cmd = [sys.executable, "-I", checks, "--meter-smoke"]
                if stage == "timeout":
                    cmd = [sys.executable, "-I", "-c",
                           'import runpy,sys;sys.exit(runpy.run_path(sys.argv[1])["meter_smoke"](1.5))', checks]
                env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"], STAGE=stage)
                with subprocess.Popen(cmd, cwd=root, env=env) as job:
                    try:
                        if stage == "cancel":
                            deadline = time.monotonic() + 4
                            while not (root / "ready").exists():
                                self.assertIsNone(job.poll())
                                self.assertLess(time.monotonic(), deadline)
                                time.sleep(0.02)
                            job.terminate()
                        self.assertEqual(job.wait(timeout=10), expected, stage)
                    finally:
                        if job.poll() is None:
                            job.kill()
                owner = (root / "owner").read_text().strip()
                self.assertRegex(owner, "^fixture-owner=[a-f0-9-]{36}$")
                self.assertTrue((root / "removed").exists())
                self.assertTrue((root / "confirmed").exists())
                self.assertFalse((root / "wrong").exists())
                return owner

        stages = {"normal": 0, "cancel": 143, "timeout": 124, "unexpected": 1}
        # Each stage has its own directory and waits out its own settling time.
        with ThreadPoolExecutor(max_workers=len(stages)) as executor:
            owners = list(executor.map(smoke, stages, stages.values()))
        self.assertEqual(len(set(owners)), len(stages))

    def test_only_current_startup_output_counts(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        with tempfile.TemporaryDirectory() as tmp:
            docker = Path(tmp) / "docker"
            docker.write_text("""#!/bin/sh
case "$1" in
 start)
   if test -e ran; then echo unrelated; else touch ran; echo first; echo second; fi
   exit 1;;
 logs) echo second;;
esac
""")
            docker.chmod(0o700)
            script = 'source "$1"; rejected_start fixture first || exit 2; rejected_start fixture second'
            job = subprocess.run(["bash", "-c", script, "_", library], cwd=tmp, timeout=4,
                                 env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]))
            self.assertEqual(job.returncode, 1)
            self.assertTrue((Path(tmp) / "ran").exists())

    def test_cancel_fixture_operations(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        shutdown = runpy.run_path(str(library.with_name("fixtures.py")))["shutdown"]
        for stage in ("create", "wait"):
            with self.subTest(stage=stage), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                for name, body in {
                    "docker": """
case "$1 $2" in
  "network create") trap - TERM; touch ready; sleep 0.25; touch committed; printf '%064d' 1;;
  "wait fixture") touch ready; exec sleep 30;;
  "network ls") if test -e committed; then printf '%064d' 1; fi;;
  "network rm") mv committed removed;;
esac
""",
                    "pg_ctl": """
case "$*" in
  *fast*) exit 1;;
  *immediate*) touch stopped;;
  *status*) if test -e stopped; then exit 3; fi;;
esac
""",
                }.items():
                    tool = root / name
                    tool.write_text("#!/bin/sh\nset -eu\n" + body)
                    tool.chmod(0o700)
                script = """
set -eu
source "$1"
owner=fixture
network_id=
container_id=
work=$PWD/work
mkdir -p "$work/db"
touch "$work/db/postmaster.pid"
trap cleanup EXIT
trap 'exit 143' TERM
if [[ $2 == create ]]; then create_owned network create; else result=$(wait_container fixture); fi
exit 1
"""
                env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"])
                with subprocess.Popen(["bash", "-c", script, "_", library, stage], cwd=root,
                                      env=env, start_new_session=True) as job:
                    try:
                        end = time.monotonic() + 3
                        while not (root / "ready").exists() and time.monotonic() < end:
                            time.sleep(0.01)
                        self.assertTrue((root / "ready").exists())
                        shutdown([job])
                        self.assertEqual(job.returncode, 143)
                        self.assertTrue((root / "stopped").exists())
                        self.assertFalse((root / "work").exists())
                        if stage == "create":
                            self.assertTrue((root / "removed").exists())
                    finally:
                        if job.poll() is None:
                            os.killpg(job.pid, 9)

    def test_create_rejection_distinct_from_uncertain_delivery(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        for msg, retained in (("Error response from daemon: No such image: missing:fixture", False),
                              ("connection closed", True)):
            with self.subTest(msg=msg), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                docker = root / "docker"
                docker.write_text('#!/bin/sh\nif [ "$1" = create ]; then echo "$ERROR" >&2; exit 1; fi\n')
                docker.chmod(0o700)
                script = """
set -eu
source "$1"
owner=fixture
network_id=
container_id=
work=$PWD/work
mkdir "$work"
touch "$work/fixture.key"
trap cleanup EXIT
create_owned create --pull=never missing:fixture
"""
                result = subprocess.run(["bash", "-c", script, "_", library], cwd=root, timeout=10,
                                        env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"], ERROR=msg),
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 1)
                self.assertIn(msg, result.stderr)
                self.assertEqual((root / "work").exists(), retained)
                self.assertEqual((root / "work/creating-container").exists(), retained)

    def test_standalone_late_creation(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            docker = root / "docker"
            docker.write_text("""#!/bin/sh
case "$1 $2" in
 "container ls")
    if [ ! -e listed ]; then touch listed
    elif [ ! -e removed ]; then printf '%064d' 1; fi;;
 "container rm") touch removed;;
esac
""")
            docker.chmod(0o700)
            script = 'source "$1"; work=$PWD; owner=fixture; touch creating-container; remove_owned container ""'
            subprocess.run(["bash", "-c", script, "_", library], cwd=root, timeout=9, check=True,
                           env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]))
            self.assertTrue((root / "removed").is_file())
            self.assertFalse((root / "creating-container").exists())

    def test_forced_shutdown_reconciles_late_create(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, body in {
                "pg_ctl": 'case "$*" in *status*) exit 3;; *) touch "$FAKE/stopped";; esac',
                "docker": """
case "$1 $2" in
  "network ls")
    for arg; do case "$arg" in label=fixture-owner=*) owner=${arg#*=fixture-owner=};; esac; done
    if test -f "$FAKE/$owner"; then printf '%064d' 1; fi;;
  "network rm") mv "$FAKE/$ONLY" "$FAKE/removed";;
esac
""",
            }.items():
                tool = root / name
                tool.write_text("#!/bin/sh\nset -eu\n" + body)
                tool.chmod(0o700)
            with mock.patch.dict(os.environ, FAKE=tmp, PATH=tmp + os.pathsep + os.environ["PATH"]):
                # Daemon commits after the fixture has already been killed.
                work = root / "work"
                (work / "db").mkdir(parents=True)
                (work / "db/postmaster.pid").touch()
                os.environ["ONLY"] = "ours"
                api = runpy.run_path(str(Path(__file__).with_name("fixtures.py")))
                clock = Clock()
                api["recover"].__globals__["time"] = clock
                with subprocess.Popen(["bash", "-c", "trap '' TERM; touch ready; exec sleep 30"],
                                      cwd=root, start_new_session=True) as job:
                    end = time.monotonic() + 3
                    while not (root / "ready").exists() and time.monotonic() < end:
                        time.sleep(0.01)
                    (work / "creating-network").touch()
                    api["shutdown"]([job])
                    self.assertEqual(job.returncode, -9)
                    self.assertAlmostEqual(clock.now, 22, delta=1)
                    clock.at(clock.now + 3.2, (root / "ours").touch)
                    api["recover"](work, "ours")
                self.assertTrue((root / "removed").exists())
                self.assertTrue((root / "stopped").exists())
                self.assertFalse(work.exists())

                (root / "ours").touch()
                api["recover"](work, "ours")
                self.assertFalse((root / "ours").exists())
                (work / "db").mkdir(parents=True)
                (work / "db/postmaster.pid").touch()
                (root / "ours").touch()
                with mock.patch.dict(api["recover"].__globals__, stop_database=mock.Mock(side_effect=RuntimeError)), self.assertRaises(ExceptionGroup):
                    api["recover"](work, "ours")
                self.assertFalse((root / "ours").exists())
                self.assertTrue(work.exists())

    def test_unconfirmed_removal_keeps_failure_cause(self):
        reconcile = runpy.run_path(str(Path(__file__).with_name("fixtures.py")))["reconcile_docker"]
        with tempfile.TemporaryDirectory() as tmp:
            docker = Path(tmp) / "docker"
            docker.write_text("""#!/bin/sh
case "$1 $2" in
  "container ls") printf '%064d\\n' 1 ;;
  "container rm") echo attempt >> "$0.attempts"; exit 2 ;;
  *) exit 1 ;;
esac
""")
            docker.chmod(0o700)
            clock = mock.Mock()
            clock.monotonic.return_value = 0

            def expire(_delay):
                # Let the first retry reach the deadline without a real wait.
                clock.monotonic.return_value = 60

            clock.sleep.side_effect = expire
            with (
                mock.patch.dict(os.environ, PATH=tmp),
                mock.patch.dict(reconcile.__globals__, time=clock),
                self.assertRaises(RuntimeError) as caught,
            ):
                reconcile("fixture", kinds=("container",))
            self.assertIsInstance(caught.exception.__cause__, subprocess.CalledProcessError)
            self.assertEqual(caught.exception.__cause__.returncode, 2)
            self.assertEqual((Path(tmp) / "docker.attempts").read_text().splitlines(), ["attempt"] * 2)

    def test_smoke_without_cid_retries_slow_removal(self):
        smoke = Path(__file__).resolve().parents[3] / "core/go/cmd/openshell-pool/smoke-image.sh"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            docker = root / "docker"
            docker.write_text("""#!/bin/sh
set -eu
case "$1 $2" in
  "image inspect") echo 65532:65532;;
  "run --label") echo "$3" > owner; touch network; exit 124;;
  "container ls"|"network ls")
    for arg; do
      if [ "$arg" = "label=$(cat owner)" ] && [ -e "$1" ]; then printf '%064d' 1; fi
    done;;
  "container rm")
    if [ ! -e retry ]; then touch retry; exec sleep 3; fi
    rm container;;
  "network rm") rm network;;
esac
""")
            docker.chmod(0o700)
            publish = threading.Timer(4, (root / "container").touch)
            publish.start()
            try:
                proc = subprocess.run(["sh", smoke, "local"], cwd=root, timeout=16,
                                      env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]))
            finally:
                publish.join()
            self.assertEqual(proc.returncode, 124)
            self.assertTrue((root / "retry").exists())
            self.assertFalse((root / "network").exists())
            self.assertFalse((root / "container").exists())

    def test_multiple_owned_ids_and_uncertain_database_status(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, body in {
                "docker": """
case "$1 $2" in
 "network ls") if [ ! -e removed ]; then printf '%064d\\n' 1 2; fi;;
 "network rm") echo "$3" >> removed;;
esac
""",
                "pg_ctl": "exit 4",
            }.items():
                tool = root / name
                tool.write_text("#!/bin/sh\nset -eu\n" + body)
                tool.chmod(0o700)
            script = """
set -eu
source "$1"
owner=fixture
network_id=
container_id=
work=$PWD/work
mkdir -p "$work/db"
touch "$work/db/postmaster.pid"
trap cleanup EXIT
"""
            result = subprocess.run(["bash", "-c", script, "_", library], cwd=root,
                                    env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]), timeout=5)
            self.assertNotEqual(result.returncode, 0)
            self.assertTrue((root / "work/db/postmaster.pid").exists())
            self.assertEqual((root / "removed").read_text().splitlines(), [f"{i:064d}" for i in (1, 2)])

    def test_recovery_runs_when_inspection_times_out(self):
        recover = runpy.run_path(str(Path(__file__).with_name("fixtures.py")))["recover"]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            db, docker = mock.Mock(), mock.Mock()
            with mock.patch.dict(recover.__globals__, stop_database=db, reconcile_docker=docker,
                                 shutdown=mock.Mock(side_effect=TimeoutError)), self.assertRaises(ExceptionGroup):
                recover(root, "fixture", mock.Mock())
            db.assert_called_once_with(root)
            docker.assert_called_once_with("fixture",root)
            self.assertTrue(root.exists())

    def test_leader_exit_does_not_abandon_child(self):
        api = runpy.run_path(str(Path(__file__).with_name("fixtures.py")))
        with tempfile.TemporaryDirectory() as work:
            script = "sleep 30 & echo $! > ready; wait"
            with subprocess.Popen(["bash", "-c", script], cwd=work, start_new_session=True) as job:
                end = time.monotonic() + 3
                ready = Path(work) / "ready"

                def child_running():
                    rows = subprocess.check_output(["/bin/ps", "-axo", "pid=,pgid=,stat="], timeout=2)
                    return any(int(pid) == child and int(group) == job.pid and not state.startswith(b"Z")
                               for pid, group, state in map(bytes.split, rows.splitlines()))

                child = None
                try:
                    while (not ready.exists() or b"\n" not in ready.read_bytes()) and time.monotonic() < end:
                        time.sleep(0.01)
                    child = int(ready.read_text())
                    self.assertTrue(child_running())
                    os.kill(job.pid, 9)
                    while not api["exited"](job) and time.monotonic() < end:
                        time.sleep(0.01)
                    self.assertTrue(api["exited"](job))
                    self.assertTrue(child_running())
                    api["shutdown"]([job])
                    self.assertFalse(child_running())
                    self.assertEqual(job.returncode, -9)
                finally:
                    if job.returncode is None or (child and child_running()):
                        # The last child may exit between inspection and fallback cleanup.
                        with suppress(ProcessLookupError):
                            os.killpg(job.pid, 9)

    def test_foreground_command(self):
        shutdown = runpy.run_path(str(Path(__file__).with_name("fixtures.py")))["shutdown"]
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            script = """trap 'touch cleaned; exit 143' TERM
bash -c 'touch ready; exec sleep 30'
exit 1
"""
            with subprocess.Popen(["bash", "-c", script], cwd=root, start_new_session=True) as job:
                try:
                    end = time.monotonic() + 3
                    while not (root / "ready").exists() and time.monotonic() < end:
                        time.sleep(0.01)
                    self.assertTrue((root / "ready").exists())
                    shutdown([job])
                    self.assertEqual(job.returncode, 143)
                    self.assertTrue((root / "cleaned").exists())
                finally:
                    if job.poll() is None:
                        os.killpg(job.pid, 9)

    def test_slow_docker_cleanup_completes_before_pg_ctl(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        shutdown = runpy.run_path(str(library.with_name("fixtures.py")))["shutdown"]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, body in {
                "docker": """
kind=$1 op=$2
if [ "$op" = ls ]; then
  f="$PWD/seen-$kind"
  now=$(python3 -c 'import time; print(time.monotonic())')
  if [ ! -e "$f" ]; then echo "$now" > "$f"; fi
  started=$(cat "$f")
  if python3 -c "import sys; sys.exit(0 if float(sys.argv[1]) - float(sys.argv[2]) < 2.8 else 1)" "$now" "$started"; then
    printf '%064d\\n' 1
  fi
fi
""",
                "pg_ctl": 'case "$*" in *stop*) touch "$PWD/stopped";; *status*) exit 3;; esac',
            }.items():
                tool = root / name
                tool.write_text("#!/bin/sh\nset -eu\n" + body)
                tool.chmod(0o700)
            script = """
set -eu
source "$1"
owner=fixture
container_id=$(printf '%064d' 1)
network_id=$(printf '%064d' 2)
work=$PWD/work
mkdir -p "$work/db"
touch "$work/db/postmaster.pid"
trap cleanup EXIT
trap 'exit 143' TERM
# Signal readiness from the foreground child. Otherwise shutdown can
# signal the shell before it spawns sleep and miss the new process.
bash -c 'touch "$PWD/ready"; exec sleep 30'
"""
            with subprocess.Popen(["bash", "-c", script, "_", library], cwd=root,
                                  env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]),
                                  start_new_session=True) as job:
                try:
                    end = time.monotonic() + 3
                    while not (root / "ready").exists() and time.monotonic() < end:
                        time.sleep(0.01)
                    self.assertTrue((root / "ready").exists())
                    started = time.monotonic()
                    shutdown([job])
                    elapsed = time.monotonic() - started
                    self.assertGreater(elapsed, 5.0)
                    self.assertEqual(job.returncode, 143)
                    self.assertTrue((root / "stopped").exists())
                    self.assertFalse((root / "work").exists())
                finally:
                    if job.poll() is None:
                        os.killpg(job.pid, 9)


if __name__ == "__main__":
    unittest.main()
