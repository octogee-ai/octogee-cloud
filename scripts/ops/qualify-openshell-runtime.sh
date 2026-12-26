#!/usr/bin/env bash
# Run from the repository root. The only host input mounted in the Linux
# fixture is this checkout's static test executable. No pulls, external
# network, cluster configuration or existing database are needed.
set -euo pipefail
image=${1:?expected a local Postgres Alpine image pinned by digest}
[[ "$image" =~ ^postgres@sha256:[0-9a-f]{64}$ ]]
arch=$(docker image inspect --format '{{.Architecture}}' "$image")
work=$(mktemp -d)
container=''
owner=''
collector=''
credential=''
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
  if [[ -n "$container" ]]; then
    docker rm -f "$container" >/dev/null || failed=1
  fi
  rm -f "$work/live.test" "$work/owner.log" "$work/collector.log" "$work/password" || failed=1
  rmdir "$work" || failed=1
  if (( failed )); then
    echo "OpenShell fixture cleanup failed" >&2
    if (( result == 0 )); then result=1; fi
  fi
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
(cd core/go && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -mod=readonly -c -o "$work/live.test" ./openshellruntime)
chmod 0555 "$work/live.test"
container=$(docker run -d --pull=never --read-only --network=none \
  --add-host openshell-pool.octogee-openshell-test.svc:127.0.0.1 \
  --user postgres --cap-drop=ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,nosuid,nodev,noexec,mode=1777,size=256m \
  --tmpfs /var/lib/postgresql/data:rw,nosuid,nodev,noexec \
  -v "$work/live.test:/live.test:ro" --entrypoint sh "$image" -ec '
    umask 077
    head -c 48 /dev/urandom | base64 > /tmp/password
    initdb -D /tmp/db --auth-host=reject --auth-local=scram-sha-256 --pwfile=/tmp/password --no-locale -E UTF8 >/dev/null
    exec postgres -D /tmp/db -k /tmp -h ""
  ')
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
run_pair 59244 </dev/null >"$work/owner.log" &
owner=$!
docker exec --user postgres "$container" cat /tmp/password >"$work/password" &
credential=$!
run_pair 65532 <"$work/password" >"$work/collector.log" &
collector=$!
status=0
wait "$credential" || status=$?
credential=''
if (( status )); then exit "$status"; fi
wait "$collector" || status=$?
collector=''
check_result collector "$status"
wait "$owner" || status=$?
owner=''
check_result owner "$status"
