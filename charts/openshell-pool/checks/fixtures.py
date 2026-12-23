"""Supervise disposable CI fixtures, including their foreground children."""

import os
import signal
import subprocess
import time
import tempfile
from pathlib import Path
import uuid
import shutil
import re
import concurrent.futures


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


def recover(work, owner):
    # Only the supervisor creates these coordinates. Stop the detached
    # database first, independently of daemon availability.
    if not work.exists():
        return
    db = work / "db"
    if (db / "postmaster.pid").exists():
        ctl = ["pg_ctl", "-D", str(db)]
        subprocess.run(ctl + ["-m", "immediate", "-w", "-t", "1", "stop"], timeout=2)
        if subprocess.run(ctl + ["status"], timeout=1).returncode != 3:
            raise RuntimeError(f"Cannot confirm PostgreSQL shutdown in {work}")
    # A killed client may still have a create in flight in the daemon.
    # Reconcile labels for a full settle interval before declaring success.
    deadline = time.monotonic() + 2
    while True:
        empty = True
        for kind in ("container", "network"):
            extra = ["--all"] if kind == "container" else []
            listing = subprocess.check_output(
                ["docker", kind, "ls", "--quiet", "--no-trunc", "--filter",
                 "label=fixture-owner=" + owner, *extra], timeout=1, text=True)
            for resource in listing.splitlines():
                if not re.fullmatch("[0-9a-f]{64}", resource):
                    raise RuntimeError("Invalid fixture ID")
                empty = False
                flags = ["--force"] if kind == "container" else []
                subprocess.run(["docker", kind, "rm", *flags, resource], timeout=1)
        if time.monotonic() >= deadline:
            if not empty:
                raise RuntimeError(f"Check Docker resources for fixture {owner}")
            break
        time.sleep(0.15)
    shutil.rmtree(work)


def supervise(cmd):
    stopped = False

    def stop(*_):
        nonlocal stopped
        stopped = True

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, stop)
    jobs = []
    owned = []
    try:
        for mask, extra in ((0o077, dict(PGHOSTADDR="192.0.2.1", PGSERVICE="nonexistent")), (-1, {})):
            if not stopped:
                owner = str(uuid.uuid4())
                work = Path(tempfile.mkdtemp(prefix=f"openshell-{owner}-", dir="/tmp"))
                owned.append((work, owner))
                jobs.append(subprocess.Popen([*cmd, str(work), owner], env=os.environ | extra, umask=mask,
                                             start_new_session=True))
        while not stopped and any(job.poll() is None for job in jobs):
            time.sleep(0.1)
    finally:
        try:
            shutdown(jobs)
        finally:
            # Never remove a directory still owned by a running shell.
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as executor:
                futures = [executor.submit(recover, work, owner)
                           for (work, owner), job in zip(owned, jobs) if job.poll() is not None]
                for future in futures:
                    future.result()
    return int(stopped or any(job.returncode for job in jobs))


if __name__ == "__main__":
    raise SystemExit(supervise(["bash", "charts/openshell-pool/checks/startup.sh",
                                "pool:fixture", os.environ["RUNNER_TEMP"] + "/pool.json"]))
