#!/usr/bin/env bash
# Linux CI only. Run the rendered controller against a private, disposable
# PostgreSQL socket and synthetic TLS credentials without reaching any worker.
set -euo pipefail
image=${1:?expected local image}
fixture=${2:?expected rendered pool.json}
work=$(mktemp -d)
name="openshell-fixture-${work##*/}"
container_id=
network_id=
# shellcheck disable=SC2329 # Called by the EXIT trap
cleanup() {
  if [[ -n "$container_id" ]]; then
    docker rm -f "$container_id" >/dev/null 2>&1 || true
  fi
  if [[ -n "$network_id" ]]; then
    docker network rm "$network_id" >/dev/null 2>&1 || true
  fi
  pg_ctl -D "$work/db" -m immediate stop >/dev/null || true
  rm -rf -- "$work"
}
trap cleanup EXIT
mkdir -p "$work"/{socket,pool/{config,clients,server,database}}
initdb -D "$work/db" -A trust --no-locale -E UTF8 >/dev/null
pg_ctl -D "$work/db" -o "-k $work/socket -h '' -p 5432" -l "$work/log" -w start
export PGHOST="$work/socket" PGPORT=5432
createdb openshell_pool_test
if psql -X -d postgres -f terraform/openshell-test/bootstrap.sql; then
  echo 'Bootstrap accepted the wrong database' >&2
  exit 1
fi
psql -X -d openshell_pool_test -f terraform/openshell-test/bootstrap.sql
# The collector test owns a fresh schema and releases it before startup.
(
  cd core/go
  export OCTOGEE_METER_TEST_POSTGRES_DSN="postgresql://openshell_pool_app@/openshell_pool_test?host=$PGHOST&sslmode=disable"
  go test -race -count=1 ./openshellproducer ./cmd/openshell-meter
)
cp "$fixture" "$work/pool/config/pool.json"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -addext 'subjectAltName=DNS:openshell-pool.octogee-openshell-test.svc' -addext 'extendedKeyUsage=serverAuth' \
  -subj /CN=fixture -keyout "$work/pool/server/tls.key" -out "$work/pool/server/tls.crt"
cp "$work/pool/server/tls.crt" "$work/pool/clients/ca.crt"
socket=/cloudsql/example-test:us-central1:octogee-platform-test
echo "postgresql://openshell_pool_app@/openshell_pool_test?host=$socket&sslmode=disable" > "$work/pool/database/url"
chmod -R a+rX "$work/pool"
created_network=$(docker network create --internal --subnet 10.255.240.0/28 "$name")
[[ "$created_network" =~ ^[a-f0-9]{64}$ ]]
network_id=$created_network
ip=10.255.240.2
created_container=$(docker create --pull=never --name "$name" --network "$network_id" --ip "$ip" \
  --cap-drop=ALL --read-only --security-opt=no-new-privileges -e POD_IP="$ip" \
  --mount "type=bind,src=$work/socket,dst=$socket,readonly" \
  --mount "type=bind,src=$work/pool,dst=/etc/pool,readonly" \
  "$image" /etc/pool/config/pool.json)
[[ "$created_container" =~ ^[a-f0-9]{64}$ ]]
container_id=$created_container
docker start "$container_id"
for _ in {1..30}; do
  if docker exec "$container_id" /usr/local/bin/openshell-pool ready; then
    routes=$(psql -XAt -d openshell_pool_test -c 'SELECT count(*) FROM openshell_test.routes')
    if [[ "$routes" != 2 ]]; then
      echo "Expected 2 fixture routes, found $routes" >&2
      docker logs "$container_id" >&2
      exit 1
    fi
    exit 0
  fi
  sleep 1
done
docker logs "$container_id"
exit 1
