#!/usr/bin/env bash
# Reproduce the VM agent's pre-owned mounts, including a distinct project filesystem.
set -euo pipefail
image=${1:?Builder image required}
network=${2:-cloudbuild}
: "${DSN:?qualification database required}"
here=$(cd "$(dirname "$0")" && pwd)

verify_vm() (
  local desktop=$1 uid=1000
  local volume projects keeper
  local sandbox=(--user "$uid:$uid" --cap-drop ALL --security-opt no-new-privileges)
  local tmpfs=(--opt type=tmpfs --opt device=tmpfs --opt "o=uid=$uid,gid=$uid,mode=0700")
  trap '
    if [[ -n ${keeper:-} ]]; then docker rm -f "$keeper" >/dev/null; fi
    if [[ -n ${projects:-} ]]; then docker volume rm "$projects" >/dev/null; fi
    if [[ -n ${volume:-} ]]; then docker volume rm "$volume" >/dev/null; fi
  ' EXIT
  volume=$(docker volume create "${tmpfs[@]}")
  projects=$(docker volume create "${tmpfs[@]}")
  # Keep both tmpfs volumes mounted across init and service containers.
  keeper=$(docker run -d "${sandbox[@]}" --network none -v "$volume:/fixture" \
    -v "$projects:/work/materialized" --entrypoint sleep "$image" infinity)
  docker exec "$keeper" mkdir /fixture/home /fixture/cache /fixture/resolver

  # Cloud Build's Docker CLI lacks volume-subpath. The keeper keeps the
  # tmpfs mounted, so the daemon can bind its directories and resolver file.
  local fixture
  fixture=$(docker volume inspect --format '{{.Mountpoint}}' "$volume")
  [[ "$fixture" == /* && "$fixture" != / ]] || exit 1
  local opts=(--rm "${sandbox[@]}" --entrypoint node -e HOME=/home/node -e DESKTOP="$desktop"
    -e OPENCLAW_AGENT_STORE_DSN="$DSN"
    -v "$here/verify-retained-builder-prelaunch.mjs:/tmp/prelaunch.mjs:ro"
    --mount "type=bind,source=$fixture/home,target=/home/node"
    --mount "type=bind,source=$fixture/cache,target=/work/cache"
    -v "$projects:/work/materialized")
  echo "VM init and startup ($desktop, $uid:$uid)"
  docker run "${opts[@]}" --network none \
    --mount "type=bind,source=$fixture/resolver,target=/octogee-secret-resolver" \
    -v "$here/../../../charts/octogee-gateway:/chart:ro" "$image" /tmp/prelaunch.mjs init
  docker run "${opts[@]}" --network "$network" \
    --mount "type=bind,source=$fixture/resolver/secret-resolver.mjs,target=/octogee/scripts/secret-resolver.mjs,readonly" \
    "$image" /tmp/prelaunch.mjs
)
verify_vm omarchy
verify_vm x11
