#!/usr/bin/env bash
# Linux CI only. Run the rendered controller against a private, disposable
# PostgreSQL socket and synthetic TLS credentials without reaching any worker.
set -euo pipefail
image=${1:?expected local image}
fixture=${2:?expected rendered pool.json}
# The supervisor retains the private directory and UUID for fallback cleanup.
if [[ $# == 4 ]]; then
  work=$3
  owner=$4
  [[ "$owner" =~ ^[a-f0-9-]{36}$ && "$work" == /tmp/openshell-"$owner"-* && "${work##*/}" == "${work#/tmp/}" && -d "$work" && ! -L "$work" ]]
  # Only the supervisor's fresh, private allocation can be disposable.
  # Reject even hidden contents before installing any teardown handler.
  python3 -I - "$work" <<'PYTHON' || { echo 'Expected empty private fixture' >&2; exit 1; }
import os, stat, sys
fd = os.open(sys.argv[1], os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY)
info = os.fstat(fd)
sys.exit(int(info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700 or bool(os.listdir(fd))))
PYTHON
elif [[ $# == 2 ]]; then
  work=$(mktemp -d)
  owner=$(cat /proc/sys/kernel/random/uuid)
else
  exit 2
fi
name="openshell-fixture-$(cat /proc/sys/kernel/random/uuid)"
container_id=
network_id=
# shellcheck source=charts/openshell-pool/checks/fixture-lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/fixture-lib.sh"
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
trap 'exit 129' HUP
mkdir -p "$work"/{socket,pool/{config,clients,server,database}}
chmod 0711 "$work/socket"
unset PGSERVICE PGSERVICEFILE PGHOSTADDR PGOPTIONS PGDATABASE PGUSER PGPASSFILE PGPASSWORD
initdb -D "$work/db" -A trust --no-locale -E UTF8 >/dev/null
touch "$work/starting-db"
(
  trap '' TERM HUP INT
  pg_ctl -D "$work/db" -o "-k $work/socket -h '' -p 5432" -l "$work/log" -w start
)
rm -f "$work/starting-db"
export PGHOST="$work/socket" PGPORT=5432
createdb -h "$PGHOST" -p "$PGPORT" openshell_pool_test
createuser -h "$PGHOST" -p "$PGPORT" --no-login cloudsqladmin
createdb -h "$PGHOST" -p "$PGPORT" -O cloudsqladmin cloudsqladmin
if psql -X -h "$PGHOST" -p "$PGPORT" -d openshell_pool_test -f terraform/openshell-test/bootstrap.sql; then
  echo 'Bootstrap allowed cross-database PUBLIC access' >&2
  exit 1
fi
# The failed bootstrap must still leave PUBLIC disconnected.
test "$(psql -XAt -d postgres -c "SELECT has_database_privilege('cloudsqladmin','openshell_pool_test','CONNECT')")" = f
# Only this private fixture owns the maintenance database.
psql -X -h "$PGHOST" -p "$PGPORT" -v ON_ERROR_STOP=1 -d postgres -c 'REVOKE CONNECT ON DATABASE postgres FROM PUBLIC'
if psql -X -h "$PGHOST" -p "$PGPORT" -d openshell_pool_test -f terraform/openshell-test/bootstrap.sql; then
  echo 'Bootstrap allowed template1 access' >&2
  exit 1
fi
psql -X -h "$PGHOST" -p "$PGPORT" -v ON_ERROR_STOP=1 -d postgres -c 'REVOKE CONNECT ON DATABASE template1 FROM PUBLIC'
if psql -h "$PGHOST" -p "$PGPORT" -X -d postgres -f terraform/openshell-test/bootstrap.sql; then
  echo 'Bootstrap accepted the wrong database' >&2
  exit 1
fi
# Hold a real client open until the nested attempt has returned.
psql -X -v ON_ERROR_STOP=1 -d openshell_pool_test <<'SQL'
\! psql -X -d openshell_pool_test -f terraform/openshell-test/bootstrap.sql >"$PGHOST/../nested.log" 2>&1; echo "$?" >"$PGHOST/../nested.status"
DO $$ BEGIN
  IF EXISTS (SELECT FROM pg_roles WHERE rolname='openshell_pool_app') THEN
    RAISE EXCEPTION 'Enabled login with an existing session';
  END IF;
END $$;
SQL
[[ "$(<"$PGHOST/../nested.status")" == 3 ]]
grep -Fq 'ERROR:  Drain all other sessions before enabling the OpenShell login' "$PGHOST/../nested.log"
psql -h "$PGHOST" -p "$PGPORT" -X -d openshell_pool_test -f terraform/openshell-test/bootstrap.sql
# The collector test owns a fresh schema and releases it before startup.
(
  cd core/go
  export OCTOGEE_METER_TEST_POSTGRES_DSN="postgresql://openshell_pool_app@/openshell_pool_test?host=$PGHOST&sslmode=disable"
  go test -race -count=1 ./openshellproducer ./cmd/openshell-meter
  OCTOGEE_TEST_POSTGRES_DSN="$OCTOGEE_METER_TEST_POSTGRES_DSN" \
    go test -race -count=1 -run '^TestAuditClaimSurvivesControllerHandoff$' ./cmd/openshell-pool
)
cp "$fixture" "$work/pool/config/pool.json"
mkdir -p "$work/pool/serving-roots"
create_root() {
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign \
    -subj "/CN=$1" -keyout "$work/$1.key" -out "$work/$1.crt"
}
issue_pair() {
  local dir=$1 issuer=$2 subject=$3 usage=$4
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj "/CN=$subject" -keyout "$dir/tls.key" -out "$work/leaf.csr"
  printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=%s\nsubjectAltName=DNS:%s\n' "$usage" "$subject" > "$work/extensions"
  openssl x509 -req -days 1 -CA "$work/$issuer.crt" -CAkey "$work/$issuer.key" -CAcreateserial \
    -in "$work/leaf.csr" -extfile "$work/extensions" -out "$dir/tls.crt"
}
create_root serving
create_root clients
cp "$work/serving.crt" "$work/pool/serving-roots/ca.crt"
cp "$work/clients.crt" "$work/pool/clients/ca.crt"
issue_pair "$work/pool/server" serving openshell-pool.octogee-openshell-test.svc serverAuth
for id in east west; do
  route="$work/routes/$id/openshell/gateways/openshell/mtls"
  mkdir -p "$route"
  create_root "$id-server"
  create_root "$id-admin"
  cp "$work/$id-server.crt" "$route/ca.crt"
  cp "$work/$id-admin.crt" "$route/admin-ca.crt"
  issue_pair "$route" "$id-admin" "cleaner-$id" clientAuth
  pin=$(openssl x509 -in "$route/tls.crt" -outform DER | sha256sum)
  jq -e --arg id "$id" --arg pin "${pin%% *}" 'select(.adminPins[$id] != null) | .adminPins[$id]=$pin' \
    "$work/pool/config/pool.json" > "$work/rendered"
  mv "$work/rendered" "$work/pool/config/pool.json"
done
socket=/cloudsql/example-test:us-central1:octogee-platform-test
echo "postgresql://openshell_pool_app@/openshell_pool_test?host=$socket&sslmode=disable" > "$work/pool/database/url"
chmod -R a+rX "$work/pool" "$work/routes"
admin_key="$work/routes/east/openshell/gateways/openshell/mtls/tls.key"
cp "$admin_key" "$work/correct.key"
cp "$work/pool/server/tls.key" "$admin_key"
# Docker arbitrates concurrent allocations. Keep each fixture on an
# internal RFC1918 /28 and retry only a collision with an existing pool.
for _ in {1..12}; do
  prefix="10.$((192 + RANDOM % 64)).$((RANDOM % 256))"
  base=$((16 * (RANDOM % 16)))
  if create_owned network create --label "fixture-owner=$owner" --internal \
    --subnet "$prefix.$base/28" "$name" 2>"$work/network.log"; then
    created_network=$(<"$work/created")
    [[ "$created_network" =~ ^[a-f0-9]{64}$ ]]
    network_id=$created_network
    ip="$prefix.$((base+2))"
    break
  fi
  grep -qi 'overlap' "$work/network.log" || break
done
if [[ -z "$network_id" ]]; then
  cat "$work/network.log" >&2
  exit 1
fi
create_owned create --label "fixture-owner=$owner" --pull=never --name "$name" --network "$network_id" --ip "$ip" \
  --tmpfs /tmp:rw,noexec,nosuid,nodev,size=16m,mode=1777 --cap-drop=ALL --read-only --security-opt=no-new-privileges -e POD_IP="$ip" \
  --mount "type=bind,src=$work/socket,dst=$socket,readonly" \
  --mount "type=bind,src=$work/pool,dst=/etc/pool,readonly" \
  --mount "type=bind,src=$work/routes,dst=/var/run/openshell,readonly" \
  "$image" /etc/pool/config/pool.json
created_container=$(<"$work/created")
[[ "$created_container" =~ ^[a-f0-9]{64}$ ]]
container_id=$created_container
if ! rejected_start "$container_id" 'invalid worker admin identity'; then
  echo 'Startup did not reject a mismatched admin key' >&2
  exit 1
fi
cp "$work/correct.key" "$admin_key"
swap_routes() {
  mv "$work/routes/east" "$work/east"
  mv "$work/routes/west" "$work/routes/east"
  mv "$work/east" "$work/routes/west"
}
swap_routes
if ! rejected_start "$container_id" 'worker admin pin mismatch'; then
  echo 'Startup did not reject exchanged worker Secrets' >&2
  exit 1
fi
swap_routes
docker start "$container_id"
ready=false
for _ in {1..30}; do
  if docker exec "$container_id" /usr/local/bin/openshell-pool ready; then
    # A second controller started inside the running container cannot
    # own the lifetime of that PID namespace and must refuse startup.
    if output=$(docker exec "$container_id" /usr/local/bin/openshell-pool /etc/pool/config/pool.json 2>&1) ||
        [[ "$output" != *"PID 1 in its own Linux container"* ]]; then
      echo 'Controller did not enforce its PID namespace contract' >&2
      exit 1
    fi
    routes=$(psql -h "$PGHOST" -p "$PGPORT" -XAt -d openshell_pool_test -c 'SELECT count(*) FROM openshell_test.routes')
    if [[ "$routes" != 2 ]]; then
      echo "Expected 2 fixture routes, found $routes" >&2
      docker logs "$container_id" >&2
      exit 1
    fi
    ready=true
    break
  fi
  sleep 1
done
if ! "$ready"; then
  docker logs "$container_id"
  exit 1
fi
docker stop -t 35 "$container_id"
[[ "$(wait_container "$container_id")" == 0 ]]
docker rm "$container_id"
container_id=

# Smoke-test the real sidecar handshake in delivery-only mode. This CI
# harness shares a PID namespace to avoid privileged volume preparation.
# Only synthetic identities and empty tmpfs journals exist in this pod.
# Never install the meter in the controller release image.
create_owned create --label "fixture-owner=$owner" --pull=never --network none meter:fixture
meter_id=$(<"$work/created")
[[ "$meter_id" =~ ^[a-f0-9]{64}$ ]]
docker cp "$meter_id:/usr/local/bin/openshell-meter" "$work/meter"
docker rm "$meter_id"
chmod 0555 "$work/meter"
mkdir -p "$work/identity"
cp "$work/serving.crt" "$work/identity/ca.crt"
issue_pair "$work/identity" clients worker-west clientAuth
client_pin=$(openssl x509 -in "$work/identity/tls.crt" -outform DER | sha256sum)
server_pin=$(openssl x509 -in "$work/pool/server/tls.crt" -outform DER | sha256sum)
admin_pin=$(jq -er .adminPins.west "$work/pool/config/pool.json")
boot=$(</proc/sys/kernel/random/boot_id)
jq -e --arg boot "$boot" --arg admin "$admin_pin" --arg client "${client_pin%% *}" '
  .["pool.json"] | fromjson | select(.trustedRuntime.workerId=="west" and (.trustedRuntime|has("assignment")|not))
  | .trustedRuntime.bootId=$boot | .adminPins.west=$admin
  | (.clients[]|select(.role=="worker").sha256)=$client
' "$fixture.delivery" > "$work/pool/config/pool.json"
jq -e --arg boot "$boot" --arg server "${server_pin%% *}" '
  .["meter.json"] | fromjson | select(.observer.sidecar and .observer.readiness and .workerId=="west")
  | .bootId=$boot | .serverSHA256=$server | .journalDir="/state/meter"
' "$fixture.delivery" > "$work/identity/meter.json"
# Stage a simulated interruption after a durable meter append but before
# delivery. The batch process has no CA, so only the sidecar can deliver.
jq 'del(.observer) | .caFile="/etc/identity/missing"' "$work/identity/meter.json" > "$work/identity/offline.json"
psql -X -v ON_ERROR_STOP=1 -d openshell_pool_test <<'SQL'
INSERT INTO openshell_test.placements(id,body,retry_after) VALUES ('fixture-only',
  '{"placementId":"fixture-only","tenantId":"owner","builderId":"builder","workerId":"west",
    "epoch":1,"workspaceId":"workspace","phase":"fenced","realm":"test-west",
    "reservedAt":"2025-01-01T00:00:00Z","confirmedAt":"2025-01-01T00:00:01Z",
    "fencedAt":"2025-01-01T00:00:05Z","expiresAt":"2025-01-01T00:01:00Z"}', 'infinity');
SQL
jq -n --arg boot "$boot" '[range(1;3) as $i |
  {version:1,environment:"test",tenantId:"owner",builderId:"builder",workerId:"west",bootId:$boot,
   placementId:"fixture-only",epoch:1,workloadId:"audit",attemptId:"one",sequence:$i,
   kind:(if $i==1 then "workload_start" else "workload_stop" end),
   unixMs:(1735689600000+1000*$i),monotonicMs:(1000*$i)}]' > "$work/expected.json"
chmod -R a+rX "$work/identity" "$work/pool/config"

create_owned create --label "fixture-owner=$owner" --pull=never --network "$network_id" --ip "$ip" \
  --user 59244:65532 --cap-drop=ALL --read-only --security-opt=no-new-privileges -e POD_IP="$ip" \
  -e POD_NODE=worker-node -e EXPECTED_NODE=worker-node \
  --tmpfs /tmp:rw,noexec,nosuid,nodev,size=16m,mode=1777 \
  --tmpfs /state/journal:rw,noexec,nosuid,nodev,size=4m,uid=59244,mode=0700 \
  --tmpfs /state/evidence:rw,noexec,nosuid,nodev,size=4m,uid=59244,mode=0700 \
  --tmpfs /state/meter:rw,noexec,nosuid,nodev,size=4m,uid=65532,mode=0700 \
  --tmpfs /run/observer:rw,noexec,nosuid,nodev,size=1m,uid=59244,gid=65532,mode=0750 \
  --tmpfs /run/meter-ready:ro,noexec,nosuid,nodev,size=1m,mode=0755 \
  --mount "type=bind,src=$work/socket,dst=$socket,readonly" \
  --mount "type=bind,src=$work/pool,dst=/etc/pool,readonly" \
  --mount "type=bind,src=$work/routes,dst=/var/run/openshell,readonly" \
  --mount "type=bind,src=$work/meter,dst=/meter,readonly" \
  --mount "type=bind,src=$work/identity,dst=/etc/identity,readonly" \
  "$image" /etc/pool/config/pool.json
created_container=$(<"$work/created")
[[ "$created_container" =~ ^[a-f0-9]{64}$ ]]
container_id=$created_container
docker start "$container_id"
if docker exec -i --user 65532:65532 "$container_id" /meter /etc/identity/offline.json \
    < "$work/expected.json" > "$work/offline.log" 2>&1; then
  echo "unexpected delivery without a CA" >&2
  exit 1
fi
grep -Fq 'cannot read TEST meter CA' "$work/offline.log"
docker exec -d --user 65532:65532 "$container_id" /meter /etc/identity/meter.json
delivered() {
  local result
  result=$(psql -XAt -v ON_ERROR_STOP=1 -d openshell_pool_test -v events="$(cat "$work/expected.json")" <<'SQL'
SELECT jsonb_agg(body ORDER BY seq) = :'events'::jsonb AND bool_and(NOT excluded)
FROM openshell_test.usage_events WHERE worker='west';
SQL
  ) || return 1
  [[ "$result" == t ]]
}
for _ in {1..30}; do
  if docker exec "$container_id" /usr/local/bin/openshell-pool ready &&
     docker exec --user 65532:65532 "$container_id" /meter ready && delivered; then
    docker stop -t 35 "$container_id"
    [[ "$(wait_container "$container_id")" == 0 ]]
    exit 0
  fi
  sleep 1
done
docker logs "$container_id"
exit 1
