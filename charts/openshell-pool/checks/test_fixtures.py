import os
from pathlib import Path
import runpy
import subprocess
import tempfile
import time
import unittest


class ShutdownTest(unittest.TestCase):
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
