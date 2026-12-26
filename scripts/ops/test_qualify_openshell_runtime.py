"""Offline runner regression checks. Pass RUNNER=/path/to/qualify-openshell-runtime.sh to test another copy."""

import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest

RUNNER = Path(
    os.getenv("RUNNER", Path(__file__).with_name("qualify-openshell-runtime.sh"))
).resolve()
IMAGE = "postgres@sha256:" + "1" * 64
DOCKER = """#!/bin/bash
set -eu
case "$1" in
  image) echo amd64 ;;
  run) echo disposable ;;
  rm) touch removed; exit "$REMOVE" ;;
  exec)
    case "$*" in
      *" date +%s") echo 1 ;;
      *" cat /tmp/password")
        while [[ ! -s owner.pid ]]; do sleep 0.01; done
        if [[ $PASSWORD == hang ]]; then echo $$ > password.pid; exec sleep 10; fi
        echo fake; exit "$PASSWORD" ;;
      *" sh -ec "*) ;;
      *"59244:65532"*) role=owner; mode=$OWNER ;;
      *"65532:65532"*) role=collector; mode=$COLLECTOR ;;
      *) exit 98 ;;
    esac
    if [[ -n ${role:-} ]]; then
      echo $$ > "$role.pid"
      if [[ "$role" == collector && "$PASSWORD" != hang ]]; then cat >/dev/null; fi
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


class RunnerTests(unittest.TestCase):
    def invoke(self, expected, *, interrupt=None, **modes):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "core/go").mkdir(parents=True)
            (root / "temp").mkdir()
            for name, script in {
                "docker": DOCKER,
                "go": '#!/bin/bash\nwhile [[ "$1" != -o ]]; do shift; done\ntouch "$2"\n',
            }.items():
                (root / name).write_text(script)
                (root / name).chmod(0o755)
            env = dict(
                PATH=tmp + ":/bin:/usr/bin",
                TMPDIR=str(root / "temp"),
                REMOVE="0",
                PASSWORD="0",
                OWNER="pass",
                COLLECTOR="pass",
            )
            env.update(modes)
            with subprocess.Popen(
                ["/bin/bash", RUNNER, IMAGE],
                cwd=root,
                env=env,
                start_new_session=True,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
            ) as proc:
                try:
                    if interrupt:
                        roles = ["owner", "collector"]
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
                        out, _ = proc.communicate(timeout=3)
                    except subprocess.TimeoutExpired:
                        self.fail("runner left a client waiting on exit")
                    self.assertEqual(proc.returncode, expected, out)
                    if modes.get("OWNER") == "hang":
                        self.assertTrue((root / "owner.pid").exists(), out)
                    self.assertTrue((root / "removed").exists(), out)
                    self.assertEqual(list((root / "temp").iterdir()), [], out)
                    for pid in root.glob("*.pid"):
                        with self.assertRaises(ProcessLookupError):
                            os.kill(int(pid.read_text()), 0)
                    if modes.get("REMOVE"):
                        self.assertIn("cleanup", out)
                finally:
                    try:
                        os.killpg(proc.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass

    def test_requires_both_named_passes(self):
        self.invoke(0)
        for role in ("OWNER", "COLLECTOR"):
            for status in ("missing", "skip"):
                with self.subTest(role=role, status=status):
                    self.invoke(1, **{role: status})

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

    def test_signals(self):
        for sig in (signal.SIGINT, signal.SIGTERM):
            with self.subTest(sig=sig):
                self.invoke(128 + sig, OWNER="hang", COLLECTOR="hang", interrupt=sig)


if __name__ == "__main__":
    unittest.main()
