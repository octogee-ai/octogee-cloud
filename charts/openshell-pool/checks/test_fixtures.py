import os
from pathlib import Path
import runpy
import subprocess
import tempfile
import time
import unittest


class ShutdownTest(unittest.TestCase):
    def test_cancel_fixture_operations(self):
        library = Path(__file__).with_name("fixture-lib.sh").resolve()
        shutdown = runpy.run_path(str(library.with_name("fixtures.py")))["shutdown"]
        for stage in ("create", "wait"):
            with self.subTest(stage=stage), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                for name, body in {
                    "docker": """
case "$1 $2" in
  "network create") touch ready; sleep 0.25; touch committed; printf '%064d' 1;;
  "wait fixture") touch ready; exec sleep 30;;
  "network ls") if test -e committed; then printf '%064d' 1; fi;;
  "network rm") mv committed removed;;
esac
""",
                    "pg_ctl": """
case "$*" in
  *fast*) exit 1;;
  *immediate*) touch stopped;;
  *status*) test ! -e stopped;;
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


if __name__ == "__main__":
    unittest.main()
