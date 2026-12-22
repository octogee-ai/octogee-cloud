#!/usr/bin/env bash
# Qualify the locally built Shared and Builder images against the exact pinned OpenClaw source.
set -euo pipefail
: "${CLOUD_SHA:?CLOUD_SHA is required}"
: "${SOURCE_SHA:?SOURCE_SHA is required}"
: "${REGISTRY:?REGISTRY is required}"
: "${DSN:?DSN is required}"
SHORT_SHA="${CLOUD_SHA:0:7}"

qualify_image() {
  local image=$1 profile=$2 class=$3 template=$4
  echo "============================================================"
  echo "Qualifying $image (profile=$profile class=$class)"
  echo "============================================================"
  docker image inspect --format '{{.Id}}' "$image"

  docker run --rm --entrypoint /usr/local/bin/verify-runtime-image "$image" "$profile"
  docker run --rm --entrypoint node "$image" /usr/local/libexec/verify-config-templates.mjs /octogee/gateway /octogee/extensions /opt/openclaw-runtime-deps/npm
  if [[ "$profile" == isolated ]]; then
    docker run --rm --entrypoint sh "$image" -ec 'test -x /usr/local/bin/octogee-supervisor && test -x /usr/local/bin/octogee-vm-gateway-agent && test -x /octogee/scripts/node_modules/.bin/tsx && test -x /octogee/scripts/entrypoints/vm-gateway-agent.ts'
  fi

  docker run --rm --network cloudbuild \
    -e EXPECTED_SHA="$SOURCE_SHA" -e CLASS="$class" -e TEMPLATE="$template" -e DSN="$DSN" \
    -v "$(pwd)/gateway/verify-codex-native-hook-runtime.mjs:/tmp/verify-codex-native-hook-runtime.mjs:ro" \
    -v "$(pwd)/gateway/openclaw-tarball/qualify/verify-codex-aot.mjs:/tmp/verify-codex-aot.mjs:ro" \
    -v "$(pwd)/gateway/openclaw-tarball/qualify/verify-runtime.sh:/tmp/verify-runtime.sh:ro" \
    --entrypoint bash "$image" /tmp/verify-runtime.sh

  if [[ "$class" == isolated ]]; then
    docker run --rm --network cloudbuild -e DSN="$DSN" \
      -v "$(pwd)/gateway/openclaw-tarball/qualify/verify-retained-builder-prelaunch.mjs:/octogee/scripts/verify-retained-builder-prelaunch.mjs:ro" \
      --entrypoint node "$image" /octogee/scripts/verify-retained-builder-prelaunch.mjs
  fi

  local container
  container=$(docker run -d --entrypoint openclaw "$image" gateway run --allow-unconfigured --bind loopback --port 18789)
  local healthy=0
  for _ in $(seq 1 120); do
    [[ $(docker inspect -f '{{.State.Running}}' "$container") == true ]] || break
    if docker exec "$container" curl -fsS --max-time 2 http://127.0.0.1:18789/healthz >/dev/null 2>&1; then
      healthy=1
      break
    fi
    sleep 1
  done
  if [[ "$healthy" != 1 ]]; then
    docker logs "$container" >&2
    docker rm -f "$container" >/dev/null || true
    echo "Gateway /healthz never answered for $image" >&2
    exit 1
  fi
  docker rm -f "$container" >/dev/null
  echo "Gateway /healthz answered for $image"
}

SHARED_LOG=$(mktemp)
BUILDER_LOG=$(mktemp)
trap 'rm -f "$SHARED_LOG" "$BUILDER_LOG"' EXIT

qualify_image "$REGISTRY/octogee-gateway:$SHORT_SHA" gateway shared openclaw.template.json >"$SHARED_LOG" 2>&1 &
SHARED_PID=$!
qualify_image "$REGISTRY/octogee-gateway-builder:$SHORT_SHA" isolated isolated openclaw.isolated.template.json >"$BUILDER_LOG" 2>&1 &
BUILDER_PID=$!

SHARED_STATUS=0
BUILDER_STATUS=0
wait "$SHARED_PID" || SHARED_STATUS=$?
wait "$BUILDER_PID" || BUILDER_STATUS=$?

cat "$SHARED_LOG"
cat "$BUILDER_LOG"
if [[ "$SHARED_STATUS" != 0 || "$BUILDER_STATUS" != 0 ]]; then
  echo "Image qualification failed (shared=$SHARED_STATUS builder=$BUILDER_STATUS)" >&2
  exit 1
fi
