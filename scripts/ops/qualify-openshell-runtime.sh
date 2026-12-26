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
arch=$(docker image inspect --format '{{.Architecture}}' "$image")
work=$(mktemp -d)
container=''
label=''
owner=''
collector=''
credential=''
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
  local id attempt
  [[ ! -s "$work/cid" && ! -L "$work/cid" ]] || return 1
  # Creation may still be in flight after the client exits. Allow five
  # seconds of retries for an empty or temporarily unavailable listing.
  for ((attempt=0; attempt<=10; attempt++)); do
    if (( attempt )); then sleep 0.5 || return 1; fi
    id=$(docker ps --all --quiet --no-trunc --filter "label=$label") || continue
    [[ -n "$id" ]] || continue
    [[ "$id" =~ ^[0-9a-f]{64}$ ]] || return 1
    container=$id
    return 0
  done
  return 1
}
cleanup() {
  local result=$? failed=0 pid
  trap - EXIT
  trap '' INT TERM
  # Stop only our local Docker clients. A failed collector can strand the
  # owner waiting for a marker, even when the daemon cannot remove the fixture.
  for pid in "$owner" "$collector" "$credential"; do
    if [[ -n "$pid" ]]; then
      kill -KILL "$pid" 2>/dev/null || :
      wait "$pid" 2>/dev/null || :
    fi
  done
  if [[ -n "$label" && -z "$container" ]]; then
    read_container || recover_container || failed=1
  fi
  if [[ -n "$container" ]]; then
    docker rm -f -v "$container" >/dev/null || failed=1
  fi
  rm -f "$work/cid" "$work/live.test" "$work/owner.log" "$work/collector.log" "$work/password" || failed=1
  rmdir "$work" || failed=1
  if (( failed )); then
    echo "OpenShell fixture cleanup failed${label:+ for $label}" >&2
    if (( result == 0 )); then result=1; fi
  fi
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
(cd core/go && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -mod=readonly -c -o "$work/live.test" ./openshellruntime)
chmod 0555 "$work/live.test"
nonce=$(od -An -N16 -tx1 /dev/urandom | tr -d '[:space:]')
[[ "$nonce" =~ ^[0-9a-f]{32}$ ]] || {
  echo "Failed to generate a unique fixture label" >&2
  exit 1
}
label="com.octogee.openshell-runtime=$nonce"
docker run -d --label "$label" --cidfile "$work/cid" --pull=never --read-only --network=none \
  --add-host openshell-pool.octogee-openshell-test.svc:127.0.0.1 \
  --user postgres --cap-drop=ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,nosuid,nodev,noexec,mode=1777,size=256m \
  --tmpfs /var/lib/postgresql:rw,nosuid,nodev,noexec \
  --tmpfs /var/lib/postgresql/data:rw,nosuid,nodev,noexec \
  -v "$work/live.test:/live.test:ro" --entrypoint sh "$image" -ec '
    umask 077
    head -c 48 /dev/urandom | base64 > /tmp/password
    initdb -D /tmp/db --auth-host=reject --auth-local=scram-sha-256 --pwfile=/tmp/password --no-locale -E UTF8 >/dev/null
    exec postgres -D /tmp/db -k /tmp -h ""
  ' >/dev/null
read_container || { echo "Missing or invalid fixture ID" >&2; exit 1; }
docker exec --user postgres "$container" sh -ec '
  for i in $(seq 1 60); do
    if pg_isready -q -h /tmp; then exit 0; fi
    sleep 0.25
  done
  exit 1
'
stamp=$(docker exec --user postgres "$container" date +%s)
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
# Defer exit across all three forks. A FIFO writer blocked before exec
# must be registered before the exit trap can safely unlink its pipe.
interrupted=0
trap 'interrupted=130' INT
trap 'interrupted=143' TERM
run_pair 59244 </dev/null >"$work/owner.log" &
owner=$!
docker exec --user postgres "$container" cat /tmp/password >"$work/password" &
credential=$!
run_pair 65532 <"$work/password" >"$work/collector.log" &
collector=$!
trap 'exit 130' INT
trap 'exit 143' TERM
if (( interrupted )); then exit "$interrupted"; fi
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
