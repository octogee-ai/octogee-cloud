"""Supervise disposable CI fixtures, including their foreground children."""

import os
import signal
import subprocess
import time


def shutdown(jobs):
    def send(job, sig):
        if job.poll() is None:
            try:
                os.killpg(job.pid, sig)
            except ProcessLookupError:
                pass

    for job in jobs:
        send(job, signal.SIGTERM)
    deadline = time.monotonic() + 4
    for job in jobs:
        try:
            job.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            send(job, signal.SIGKILL)
    deadline = time.monotonic() + 1
    for job in jobs:
        job.wait(timeout=max(0, deadline - time.monotonic()))


def supervise(cmd):
    stopped = False

    def stop(*_):
        nonlocal stopped
        stopped = True

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, stop)
    jobs = []
    try:
        for mask, extra in ((0o077, dict(PGHOSTADDR="192.0.2.1", PGSERVICE="nonexistent")), (-1, {})):
            if not stopped:
                jobs.append(subprocess.Popen(cmd, env=os.environ | extra, umask=mask,
                                             start_new_session=True))
        while not stopped and any(job.poll() is None for job in jobs):
            time.sleep(0.1)
    finally:
        shutdown(jobs)
    return int(stopped or any(job.returncode for job in jobs))


if __name__ == "__main__":
    raise SystemExit(supervise(["bash", "charts/openshell-pool/checks/startup.sh",
                                "pool:fixture", os.environ["RUNNER_TEMP"] + "/pool.json"]))
