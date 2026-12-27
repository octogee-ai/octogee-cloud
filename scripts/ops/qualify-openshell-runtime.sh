#!/usr/bin/env bash
# Run at the repository root. Only the compiled test is mounted. The pinned
# image and Go modules must already be cached. No external network is needed.
set -euo pipefail
exec python3 -I - "$@" <<'PY'
import csv
import io
import os
import re
import secrets
import signal
import stat
import subprocess
import sys
import time
import tempfile
from pathlib import Path

if not callable(getattr(os, "waitid", None)) or not hasattr(os, "WNOWAIT"):
    print("Fixture requires os.waitid with WNOWAIT (use Python 3.13+)", file=sys.stderr)
    sys.exit(2)
if len(sys.argv) != 2 or not re.fullmatch(r"postgres@sha256:[0-9a-f]{64}", sys.argv[1]):
    print("Expected a PostgreSQL image pinned by digest", file=sys.stderr)
    sys.exit(2)
image = sys.argv[1]
docker_env = os.environ.copy()
active = set()
cancelled = 0
cleaning = False
label = container = None


def interrupt(sig, _frame):
    # Record the first signal even during cleanup. Only check_cancelled
    # interrupts work, and it always lets cleanup finish.
    global cancelled
    if not cancelled:
        cancelled = 128 + sig


signal.signal(signal.SIGCHLD, signal.SIG_DFL)
for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
    signal.signal(sig, interrupt)


def check_cancelled():
    if cancelled and not cleaning:
        raise SystemExit(cancelled)


def start(args, *, stdin=subprocess.DEVNULL, **kwargs):
    check_cancelled()
    if args[0] == "docker":
        kwargs["env"] = docker_env
    child = subprocess.Popen(args, stdin=stdin, start_new_session=True, **kwargs)
    active.add(child)
    return child


def observe(child):
    return os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT)


def finish(child):
    # Even after the leader exits, WNOWAIT reserves its ID through the last
    # group signal. In particular a failed build may leave compilers behind.
    active.remove(child)
    ended = observe(child)
    try:
        os.killpg(child.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    except PermissionError:
        # Darwin returns EPERM for a lone zombie. The leader may have
        # exited since the first observation and is still safe to inspect.
        if sys.platform != "darwin" or not (ended or observe(child)):
            raise
    finally:
        status = child.wait(timeout=2)
    return status if status >= 0 else 128 - status


def next_exit(deadline, name):
    while True:
        check_cancelled()
        for child in active:
            if observe(child):
                return child
        if time.monotonic() >= deadline:
            print(f"{name} timed out", file=sys.stderr)
            return None
        time.sleep(0.05)


def call(seconds, *args, **kwargs):
    # Only the qualification clients below run concurrently.
    assert not active
    with (work / "reply").open("w+") as output:
        child = start(args, stdout=output, **kwargs)
        try:
            name = "Docker " + args[1] if args[0] == "docker" else "Go fixture build"
            ended = next_exit(time.monotonic() + seconds, name)
        finally:
            code = finish(child)
        output.seek(0)
        return (code if ended else 124), output.read().strip()


def checked(*args, **kwargs):
    code, output = call(*args, **kwargs)
    if code:
        raise SystemExit(code)
    return output


def read_container():
    path = work / "cid"
    try:
        if not stat.S_ISREG(path.lstat().st_mode):
            raise ValueError("Invalid fixture ID file")
        value = path.read_bytes().strip()
    except FileNotFoundError:
        return None
    # An interrupted launch may leave a prefix. Never pass a partial ID
    # to Docker. Only a unique match on the random label can recover it.
    return value.decode("ascii") if re.fullmatch(rb"[0-9a-f]{64}", value) else None


def recover():
    # The daemon can still be creating the fixture after its client exits.
    deadline = time.monotonic() + 10
    while (remaining := deadline - time.monotonic()) > 0:
        code, found = call(min(3, remaining), "docker", "ps", "--all", "--quiet",
                           "--no-trunc", "--filter", "label=" + label)
        if not code and found:
            return found if re.fullmatch("[0-9a-f]{64}", found) else None
        if time.monotonic() < deadline:
            time.sleep(0.5)
    return None


def cleanup():
    global cleaning
    cleaning = True
    stopped = True
    for child in list(active):
        try:
            finish(child)
        except (OSError, subprocess.SubprocessError) as exc:
            print(exc, file=sys.stderr)
            stopped = False
    if label is None:
        return stopped
    target = container or read_container() or recover()
    if target is None:
        return False
    if call(7, "docker", "rm", "-f", "-v", target)[0]:
        # Automatic removal can win this race. Require proof of absence.
        if call(3, "docker", "ps", "--all", "--quiet", "--no-trunc",
                "--filter", "id=" + target) != (0, ""):
            return False
    return stopped


def qualify():
    stamp = checked(10, "docker", "exec", "--user", "postgres", container, "date", "+%s")
    def client(uid, role, stdin=subprocess.DEVNULL):
        with (work / role).open("wb") as log:
            return start(["docker", "exec", "-i", "--user", uid + ":65532", "-e",
                          "OPENSHELL_RUNTIME_FIXTURE=" + stamp, container, "/live.test",
                          "-test.run", "^TestLiveRuntimeCollection$", "-test.v", "-test.timeout=40s"],
                         stdin=stdin, stdout=log)

    owner = client("59244", "owner")
    # Pass the disposable credential directly between clients via a pipe.
    password = start(["docker", "exec", "--user", "postgres", container, "cat", "/tmp/password"],
                     stdout=subprocess.PIPE)
    with password.stdout:
        collector = client("65532", "collector", password.stdout)
    logs = {owner: "owner", collector: "collector"}
    deadline = time.monotonic() + 60
    while active:
        child = next_exit(deadline, "OpenShell fixture clients")
        if not child:
            return 124
        code = finish(child)
        if child in logs:
            role = logs[child]
            output = (work / role).read_text()
            print(output, end="")
            if not code and not re.search(r"^--- PASS: TestLiveRuntimeCollection \([0-9.]+s\)$", output, re.M):
                print(f"{role} did not pass TestLiveRuntimeCollection", file=sys.stderr)
                return 1
        if code:
            return code
    return 0


def run():
    global label, container
    # Contexts can be edited in place. Resolve once and use the original
    # socket through cleanup. Never flatten a remote context's TLS settings.
    if docker_env.get("DOCKER_CONTEXT") or not docker_env.get("DOCKER_HOST"):
        host = checked(10, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
        if not host.startswith("unix:///"):
            raise ValueError("Offline fixture requires a Docker context with a local Unix socket")
        docker_env.pop("DOCKER_CONTEXT", None)
        docker_env["DOCKER_HOST"] = host
    arch = checked(10, "docker", "image", "inspect", "--format", "{{.Architecture}}", image)
    scratch = work / "go-tmp"
    scratch.mkdir(mode=0o700)
    binary = str(work / "live.test")
    checked(300, "go", "test", "-mod=readonly", "-c", "-o", binary, "./openshellruntime",
            cwd="core/go", env=dict(os.environ, TMPDIR=str(work), GOTMPDIR=str(scratch),
            GOTOOLCHAIN="local", GOPROXY="off", GONOPROXY="none", GOSUMDB="off",
            GOOS="linux", GOARCH=arch, CGO_ENABLED="0"))
    os.chmod(binary, 0o555)
    # --mount refuses a vanished source. Docker parses this argument as CSV.
    bind = io.StringIO()
    csv.writer(bind).writerow(["type=bind", "source=" + binary, "target=/live.test", "readonly"])
    nonce = secrets.token_hex(16)
    if not re.fullmatch("[0-9a-f]{32}", nonce):
        return 1
    check_cancelled()
    label = "com.octogee.openshell-runtime=" + nonce
    checked(30, "docker", "run", "-d", "--rm", "--init", "--label", label,
            "--cidfile", str(work / "cid"), "--pull=never", "--read-only", "--network=none",
            "--add-host", "openshell-pool.octogee-openshell-test.svc:127.0.0.1",
            "--user", "postgres", "--cap-drop=ALL", "--security-opt", "no-new-privileges",
            "--tmpfs", "/tmp:rw,nosuid,nodev,noexec,mode=1777,size=256m",
            "--tmpfs", "/var/lib/postgresql:rw,nosuid,nodev,noexec",
            "--tmpfs", "/var/lib/postgresql/data:rw,nosuid,nodev,noexec",
            "--mount", bind.getvalue().rstrip("\r\n"), "--entrypoint", "timeout", image,
            "-s", "KILL", "180", "sh", "-ec", """
        umask 077
        head -c 48 /dev/urandom | base64 > /tmp/password
        initdb -D /tmp/db --auth-host=reject --auth-local=scram-sha-256 --pwfile=/tmp/password --no-locale -E UTF8 >/dev/null
        exec postgres -D /tmp/db -k /tmp -h ""
    """)
    container = read_container()
    if not container:
        raise ValueError("Missing fixture ID")
    checked(25, "docker", "exec", "--user", "postgres", container, "timeout", "15", "sh", "-ec",
            "until pg_isready -q -h /tmp; do sleep 0.25; done")
    return qualify()


directory = tempfile.TemporaryDirectory()
work = Path(directory.name).resolve()
result = 1
try:
    result = run()
except SystemExit as exc:
    result = exc.code
except (OSError, ValueError, subprocess.SubprocessError) as exc:
    print(exc, file=sys.stderr)
finally:
    try:
        clean = cleanup()
    except (OSError, ValueError, subprocess.SubprocessError) as exc:
        print(exc, file=sys.stderr)
        clean = False
    try:
        directory.cleanup()
    except OSError as exc:
        print(exc, file=sys.stderr)
        clean = False
    if not clean:
        print("OpenShell fixture cleanup failed for", label, file=sys.stderr)
# Late cancellation must not replace an earlier failure.
sys.exit(result or cancelled or int(not clean))
PY
