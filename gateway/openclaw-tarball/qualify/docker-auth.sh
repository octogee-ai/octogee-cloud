#!/usr/bin/env bash
set -euo pipefail
: "${DOCKER_CONFIG:?DOCKER_CONFIG is required}"
REGISTRY_HOST="${1:-${REGISTRY:-}}"
REGISTRY_HOST="${REGISTRY_HOST%%/*}"
: "${REGISTRY_HOST:?registry host is required}"
mkdir -p "$DOCKER_CONFIG"
TOKEN="$(gcloud auth print-access-token)"
AUTH="$(printf 'oauth2accesstoken:%s' "$TOKEN" | base64 | tr -d '\n')"
printf '{"auths":{"%s":{"auth":"%s"}}}\n' "$REGISTRY_HOST" "$AUTH" > "$DOCKER_CONFIG/config.json"
chmod 600 "$DOCKER_CONFIG/config.json"
