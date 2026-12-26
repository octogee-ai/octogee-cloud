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
cleanup() {
  if [[ -n ${container:-} ]]; then docker rm -f "$container" >/dev/null; fi
  rm -f "$work/live.test"
  rmdir "$work"
}
trap cleanup EXIT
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
  docker exec -i --user "$1:65532" -e "OPENSHELL_RUNTIME_FIXTURE=$stamp" "$container" \
    /live.test -test.run '^TestLiveRuntimeCollection$' -test.v -test.timeout=40s
}
# Only the collector half receives the disposable socket credential.
run_pair 59244 </dev/null &
owner=$!
docker exec --user postgres "$container" cat /tmp/password | run_pair 65532
wait "$owner"
