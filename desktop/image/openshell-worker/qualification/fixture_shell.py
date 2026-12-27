"""Guard an isolated shell used by the qualification termination tests."""

import os
from pathlib import Path
import select
import signal
import subprocess
import sys


if __name__ == "__main__":
    if os.getsid(0) != os.getpid():
        raise RuntimeError("requires a private test session")
    if sys.argv[1:] == ["--suite"]:
        # Simulate the suite's ownership of the only pipe writer.
        fds = tuple(map(int, os.environ.get("PROOF_SETUP_LEASE", "").split()))
        with subprocess.Popen([sys.executable, "-I", __file__], start_new_session=True,
                              stdin=subprocess.PIPE, pass_fds=fds) as child:
            sys.exit(child.wait())

    shell = os.getpid()
    if os.fork() == 0:
        # A child of the shell holds its group ID until the last signal.
        # The pipe closes if the unittest runner disappears, even if the
        # nested shell and its private fixture outlive the suite group.
        while os.getppid() == shell:
            if select.select([0], [], [], 0.05)[0]:
                os.killpg(0, signal.SIGKILL)
        os._exit(0)
    os.execvp("bash", ["bash", Path(__file__).with_name("qualify.sh")])
