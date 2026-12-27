#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
targets="${OCTOGEE_DEPLOYMENT_TARGETS:-$root/../product/shared/deployment-targets.json}"
if [[ "$targets" != /* ]]; then targets="$PWD/$targets"; fi
if [[ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" && "$GOOGLE_APPLICATION_CREDENTIALS" != /* ]]; then
  export GOOGLE_APPLICATION_CREDENTIALS="$PWD/$GOOGLE_APPLICATION_CREDENTIALS"
fi
export OCTOGEE_DEPLOYMENT_TARGETS="$targets"
exec go -C "$root/fleet-controller/go" run ./cmd/render-release-helm-values "$@"
