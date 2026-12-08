#!/usr/bin/env bash
# Plan a local (--load) amd64 bake of the Shared and Builder images, with the gateway bases built in the same run.
set -euo pipefail
: "${CLOUD_SHA:?CLOUD_SHA is required}"
: "${REGISTRY:?REGISTRY is required}"
node scripts/ci/cloud-build.mjs plan \
  --registry="$REGISTRY" --sha="$CLOUD_SHA" --platform=linux/amd64 --root=. --context=. \
  --images=octogee-gateway,octogee-gateway-builder --load --cache=registry --tag-prefix="$REGISTRY/" \
  > gateway/openclaw-tarball/qualify/bake.json
cat gateway/openclaw-tarball/qualify/bake.json
