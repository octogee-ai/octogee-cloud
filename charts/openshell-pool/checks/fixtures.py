"""Supervise disposable CI fixtures, including their foreground children."""

import fcntl
import sys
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


def exited(job):
    # Keep the leader unreaped until its last group signal. This pins its
    # numeric ID even when an unexpected shell exit leaves children behind.
    return os.waitid(os.P_PID, job.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None


def shutdown(jobs):
    def send(job, sig):
        try:
            os.killpg(job.pid, sig)
        except ProcessLookupError:
            # The group already exited. The final process scan still runs.
            return
        except PermissionError:
            if not exited(job):
                raise

    for job in jobs:
        send(job, signal.SIGTERM)
    # Allow both five-second Docker removal loops (with per-call timeouts)
    # and the four-second fast/immediate database stop sequence in fixture-lib.sh.
    deadline = time.monotonic() + 22
    while time.monotonic() < deadline and not all(exited(job) for job in jobs):
        time.sleep(0.02)
    for job in jobs:
        send(job, signal.SIGKILL)
    deadline = time.monotonic() + 1
    groups = {job.pid for job in jobs}
    while True:
        rows = subprocess.check_output(["/bin/ps", "-axo", "pgid=,stat="], timeout=1)
        if not any(int(pg) in groups and not state.startswith(b"Z")
                   for pg, state in (row.split() for row in rows.splitlines())):
            break
        if time.monotonic() >= deadline:
            raise TimeoutError("fixture children still running")
        time.sleep(0.02)
    for job in jobs:
        job.wait(timeout=1)


def stop_database(work):
    # Only the supervisor creates these coordinates. Stop the detached
    # database first, independently of daemon availability.
    if not work.exists():
        return
    db = work / "db"
    # pg_ctl may have detached the server before its PID is visible.
    # Without positive evidence leave the directory for inspection.
    pending = work / "starting-db"
    deadline = time.monotonic() + 6
    while pending.exists() and not (db / "postmaster.pid").exists():
        if time.monotonic() >= deadline:
            raise TimeoutError(f"PostgreSQL startup unresolved in {work}")
        time.sleep(0.05)
    if (db / "postmaster.pid").exists():
        ctl = ["pg_ctl", "-D", str(db)]
        subprocess.run(ctl + ["-m", "immediate", "-w", "-t", "1", "stop"], timeout=2)
        if subprocess.run(ctl + ["status"], timeout=1).returncode != 3:
            raise RuntimeError(f"Cannot confirm PostgreSQL shutdown in {work}")


def settle_creator(work):
    try:
        stream = (work / "created").open("rb")
    except FileNotFoundError:
        return
    deadline = time.monotonic() + 4
    with stream:
        while True:
            try:
                fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
                return
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise TimeoutError("fixture create has not settled")
                time.sleep(0.05)


def reconcile_docker(owner, work=None, *, pending_container=False, kinds=("container", "network")):
    # Require a fresh empty listing of every owned kind after settling.
    unresolved = {kind for kind in kinds
                  if work is not None and (work / ("creating-" + kind)).exists()}
    if pending_container:
        unresolved.add("container")
    settle = time.monotonic() + 3
    deadline = settle + 5
    while True:
        final = time.monotonic() >= settle
        empty = True
        failure = None
        for kind in kinds:
            extra = ["--all"] if kind == "container" else []
            try:
                listing = subprocess.check_output(
                    ["docker", kind, "ls", "--quiet", "--no-trunc", "--filter",
                     "label=fixture-owner=" + owner, *extra], timeout=1, text=True)
            except (subprocess.SubprocessError, OSError) as error:
                failure = error
                empty = False
                continue
            for resource in listing.splitlines():
                if not re.fullmatch("[0-9a-f]{64}", resource):
                    raise RuntimeError("Invalid fixture ID")
                empty = False
                unresolved.discard(kind)
                flags = ["--force"] if kind == "container" else []
                try:
                    subprocess.run(["docker", kind, "rm", *flags, resource], timeout=1, check=True)
                except (subprocess.SubprocessError, OSError) as error:
                    # Retry on the next listing. Preserve the final failure
                    # if we cannot confirm cleanup before the deadline.
                    failure = error
        if final and empty and not unresolved:
            return
        if time.monotonic() >= deadline:
            raise RuntimeError(f"Check Docker resources for fixture {owner}") from failure
        time.sleep(0.15)


def meter_smoke(timeout=15):
    owner = str(uuid.uuid4())
    interrupted = 0

    def stop(signum, _frame):
        nonlocal interrupted
        interrupted = 128 + signum

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, stop)
    # Keep the stopped container until we observe its label. Even if the
    # CLI dies during creation the daemon may commit after an empty listing.
    command = ["docker", "run", "--label", "fixture-owner=" + owner, "--pull=never",
               "--network=none", "--read-only", "--cap-drop=ALL",
               "--security-opt=no-new-privileges", "meter:fixture"]
    if interrupted:
        return interrupted
    try:
        with subprocess.Popen(command, start_new_session=True, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT) as client:
            deadline = time.monotonic() + timeout
            try:
                while not interrupted and time.monotonic() < deadline:
                    try:
                        output, _ = client.communicate(timeout=0.1)
                        break
                    except subprocess.TimeoutExpired:
                        # Recheck cancellation and the overall deadline.
                        continue
                else:
                    return interrupted or 124
            finally:
                if client.poll() is None:
                    client.kill()
    finally:
        reconcile_docker(owner, pending_container=True, kinds=("container",))
    if interrupted:
        return interrupted
    return int(client.returncode != 1 or output.rstrip(b"\n") != b"invalid TEST meter configuration or input")


def recover(work, owner, job=None):
    failures = []
    if job is not None:
        try:
            shutdown([job])
        except Exception as exc:
            failures.append(exc)
            # Inspection may have failed after SIGKILL. Reap if possible
            # but keep the directory without independent group confirmation.
            try:
                job.wait(timeout=1)
            except subprocess.TimeoutExpired as timeout:
                failures.append(timeout)
    for fn, arg in ((stop_database, work), (settle_creator, work), (lambda key: reconcile_docker(key, work), owner)):
        try:
            fn(arg)
        except Exception as exc:
            failures.append(exc)
    if failures:
        raise ExceptionGroup(f"Cleanup incomplete for {work}", failures)
    if work.exists():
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
        deadline = time.monotonic() + 240
        while not stopped and any(not exited(job) for job in jobs):
            if time.monotonic() >= deadline:
                raise TimeoutError("fixture exceeded four minutes")
            time.sleep(0.1)
    finally:
        if owned:
            # Never remove a directory still owned by a running shell.
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as executor:
                futures = [executor.submit(recover, work, owner, jobs[i] if i < len(jobs) else None)
                           for i, (work, owner) in enumerate(owned)]
                failures = [error for future in futures if (error := future.exception())]
                if failures:
                    raise ExceptionGroup("Fixture cleanup failed", failures)
    return int(stopped or any(job.returncode for job in jobs))


if __name__ == "__main__":
    if sys.argv[1:] == ["--meter-smoke"]:
        raise SystemExit(meter_smoke())
    if len(sys.argv) == 4 and sys.argv[1] == "--remove-smoke":
        reconcile_docker(str(uuid.UUID(sys.argv[2])), pending_container=sys.argv[3] != "settled")
        raise SystemExit(0)
    raise SystemExit(supervise(["bash", "charts/openshell-pool/checks/startup.sh",
                                "pool:fixture", os.environ["RUNNER_TEMP"] + "/pool.json"]))
