#!/usr/bin/env bash
# Run from the repository root. The only host input mounted in the Linux
# fixture is this checkout's static test executable. No pulls, external
# network, cluster configuration or existing database are needed.
set -euo pipefail
image=${1:?expected a local Postgres Alpine image pinned by digest}
[[ "$image" =~ ^postgres@sha256:[0-9a-f]{64}$ ]] || {
  echo "Expected a PostgreSQL image pinned by digest" >&2
  exit 2
}
# Keep both the output path and Go's temporary directory stable after chdir.
if [[ -n ${TMPDIR:-} && $TMPDIR != /* ]]; then export TMPDIR="$PWD/$TMPDIR"; fi
work=$(mktemp -d)
build=''
interrupted=0
client=''
cleaning=0
container=''
label=''
owner=''
collector=''
credential=''
# Defer signals only across fork and PID registration. Even a process
# waiting to open a FIFO must be reachable from the EXIT trap.
defer_signals() {
  interrupted=0
  trap 'trap "" INT TERM; interrupted=130' INT
  trap 'trap "" INT TERM; interrupted=143' TERM
}
resume_signals() {
  trap 'trap "" INT TERM; exit 130' INT
  trap 'trap "" INT TERM; exit 143' TERM
  if (( interrupted )); then trap '' INT TERM; exit "$interrupted"; fi
}
stop_client() {
  if [[ "$1" == "$build" ]]; then
    # The supervisor owns cancellation until its child is reaped.
    rm -f "$work/go-tmp/active" || :
  else
    kill -KILL "$1" 2>/dev/null || :
  fi
  wait "$1" 2>/dev/null || :
}
# A foreground command defers Bash traps until the client exits.
wait_client() {
  local deadline=$((SECONDS + $1)) status=0
  while kill -0 "$client" 2>/dev/null; do
    if (( SECONDS >= deadline )); then
      echo "${2} timed out" >&2
      stop_client "$client"
      client=''
      return 124
    fi
    sleep 0.05
  done
  wait "$client" || status=$?
  client=''
  return "$status"
}
# Keep setup/cleanup calls in this shell, never in command substitution.
docker_call() {
  local timeout=$1
  shift
  if (( ! cleaning )); then defer_signals; fi
  docker "$@" >"$work/reply" &
  client=$!
  if (( ! cleaning )); then resume_signals; fi
  wait_client "$timeout" "Docker ${1}"
}
# Docker records the full ID before starting the fixture, even if startup
# then fails without printing anything. Never accept a name or prefix.
read_container() {
  local id
  [[ -f "$work/cid" && ! -L "$work/cid" ]] || return 1
  id=$(<"$work/cid") || return 1
  [[ "$id" =~ ^[0-9a-f]{64}$ ]] || return 1
  container=$id
}
# The daemon can create the container before the CLI writes its ID. Recover
# only a single full ID matching this launch, including stopped containers.
recover_container() {
  local id budget deadline=$((SECONDS + 10))
  [[ ! -s "$work/cid" && ! -L "$work/cid" ]] || return 1
  # Creation may still be in flight. Retry slow or empty listings within
  # ten seconds total, leaving a separate ten seconds for removal.
  while (( SECONDS < deadline )); do
    budget=$((deadline - SECONDS))
    if (( budget > 3 )); then budget=3; fi
    if docker_call "$budget" ps --all --quiet --no-trunc --filter "label=$label"; then
      id=$(<"$work/reply") || return 1
      if [[ -n "$id" ]]; then
        [[ "$id" =~ ^[0-9a-f]{64}$ ]] || return 1
        container=$id
        return 0
      fi
    fi
    if (( SECONDS < deadline )); then sleep 0.5 || return 1; fi
  done
  return 1
}
cleanup() {
  local result=$? failed=0 pid
  trap '' INT TERM
  trap - EXIT
  cleaning=1
  # Stop only our tracked children. A failed collector can strand the
  # owner waiting for a marker, even when the daemon cannot remove the fixture.
  for pid in "$client" "$owner" "$collector" "$credential"; do
    if [[ -n "$pid" ]]; then stop_client "$pid"; fi
  done
  client=''
  if [[ -n "$label" && -z "$container" ]]; then
    read_container || recover_container || failed=1
  fi
  if [[ -n "$container" ]] && ! docker_call 7 rm -f -v "$container"; then
    # Automatic removal can win the race. Require proof of absence.
    if ! docker_call 3 ps --all --quiet --no-trunc --filter "id=$container" || [[ -s "$work/reply" ]]; then
      failed=1
    fi
  fi
  rm -f "$work/reply" "$work/cid" "$work/live.test" "$work/owner.log" "$work/collector.log" "$work/password" || failed=1
  # A killed compiler cannot clean its own scratch tree.
  rm -rf -- "${work:?}/go-tmp" || failed=1
  rmdir "$work" || failed=1
  if (( failed )); then
    echo "OpenShell fixture cleanup failed${label:+ for $label}" >&2
    if (( result == 0 )); then result=1; fi
  fi
  exit "$result"
}
trap cleanup EXIT
resume_signals
docker_call 10 image inspect --format '{{.Architecture}}' "$image"
arch=$(<"$work/reply")
mkdir -m 700 "$work/go-tmp"
# Keep the group leader waitable until compiler cleanup. Once reaped its
# numeric ID could refer to a different process group.
: > "$work/go-tmp/active"
defer_signals
GOTMPDIR="$work/go-tmp" GOTOOLCHAIN=local GOPROXY=off GONOPROXY=none GOSUMDB=off \
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 python3 -I -c '
import os, signal, subprocess, sys, time

if not callable(getattr(os, "waitid", None)) or not hasattr(os, "WNOWAIT"):
    print("Fixture requires os.waitid with WNOWAIT (use Python 3.13+)", file=sys.stderr)
    sys.exit(2)

running = True
def stop(*args):
    global running
    running = False

signal.signal(signal.SIGCHLD, signal.SIG_DFL)
for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
    signal.signal(sig, stop)
active = os.path.join(os.environ["GOTMPDIR"], "active")
parent = int(sys.argv[1])
deadline = time.monotonic() + 300
ended = None
child = subprocess.Popen(sys.argv[2:], cwd="core/go", start_new_session=True)
try:
    while True:
        ended = os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT)
        if ended or not running or os.getppid() != parent or not os.path.exists(active):
            break
        if time.monotonic() >= deadline:
            break
        time.sleep(0.05)
finally:
    try:
        os.killpg(child.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    except PermissionError:
        # Darwin returns EPERM for a group containing only its zombie leader.
        if sys.platform != "darwin" or not ended:
            raise
    finally:
        code = child.wait()
sys.exit(code if code >= 0 else 128 - code)
' "$$" go test -mod=readonly -c -o "$work/live.test" ./openshellruntime &
client=$!
build=$client
resume_signals
wait_client 300 "Go fixture build"
build=''
chmod 0555 "$work/live.test"
nonce=$(od -An -N16 -tx1 /dev/urandom | tr -d '[:space:]')
[[ "$nonce" =~ ^[0-9a-f]{32}$ ]] || {
  echo "Failed to generate a unique fixture label" >&2
  exit 1
}
label="com.octogee.openshell-runtime=$nonce"
docker_call 30 run -d --rm --init --label "$label" --cidfile "$work/cid" --pull=never --read-only --network=none \
  --add-host openshell-pool.octogee-openshell-test.svc:127.0.0.1 \
  --user postgres --cap-drop=ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,nosuid,nodev,noexec,mode=1777,size=256m \
  --tmpfs /var/lib/postgresql:rw,nosuid,nodev,noexec \
  --tmpfs /var/lib/postgresql/data:rw,nosuid,nodev,noexec \
  -v "$work/live.test:/live.test:ro" --entrypoint timeout "$image" -s KILL 180 sh -ec '
    umask 077
    head -c 48 /dev/urandom | base64 > /tmp/password
    initdb -D /tmp/db --auth-host=reject --auth-local=scram-sha-256 --pwfile=/tmp/password --no-locale -E UTF8 >/dev/null
    exec postgres -D /tmp/db -k /tmp -h ""
  '
read_container || { echo "Missing or invalid fixture ID" >&2; exit 1; }
docker_call 25 exec --user postgres "$container" timeout 15 sh -ec '
  until pg_isready -q -h /tmp; do sleep 0.25; done
'
docker_call 10 exec --user postgres "$container" date +%s
stamp=$(<"$work/reply")
run_pair() {
  exec docker exec -i --user "$1:65532" -e "OPENSHELL_RUNTIME_FIXTURE=$stamp" "$container" \
    /live.test -test.run '^TestLiveRuntimeCollection$' -test.v -test.timeout=40s
}
check_result() {
  cat "$work/$1.log"
  if (( $2 )); then return "$2"; fi
  if ! grep -Eq '^--- PASS: TestLiveRuntimeCollection [(][0-9.]+s[)]$' "$work/$1.log"; then
    echo "$1 did not pass TestLiveRuntimeCollection" >&2
    return 1
  fi
}
# A private FIFO keeps the disposable credential off disk and lets the
# parent interrupt and reap each client independently.
mkfifo "$work/password"
defer_signals
run_pair 59244 </dev/null >"$work/owner.log" &
owner=$!
docker exec --user postgres "$container" cat /tmp/password >"$work/password" &
credential=$!
run_pair 65532 <"$work/password" >"$work/collector.log" &
collector=$!
resume_signals
# Bash 3 lacks wait -n. Observe all three clients so a stalled password
# read cannot mask a failed test, or vice versa. Bound a total stall too.
deadline=$((SECONDS + 60))
while :; do
  for role in credential collector owner; do
    pid=${!role}
    if [[ -z "$pid" ]] || kill -0 "$pid" 2>/dev/null; then continue; fi
    status=0
    wait "$pid" || status=$?
    printf -v "$role" %s ''
    if [[ "$role" == credential ]]; then
      if (( status )); then exit "$status"; fi
    else
      check_result "$role" "$status"
    fi
  done
  [[ -n "$owner$collector$credential" ]] || break
  if (( SECONDS >= deadline )); then
    echo "OpenShell fixture clients timed out" >&2
    exit 124
  fi
  sleep 0.05
done
