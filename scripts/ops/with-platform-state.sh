#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/../.." && pwd)
case "${OCTOGEE_DEPLOYMENT_TARGETS:-}" in
  "") OCTOGEE_DEPLOYMENT_TARGETS="$(dirname "$root")/product/shared/deployment-targets.json" ;;
  /*) ;;
  *) OCTOGEE_DEPLOYMENT_TARGETS="$PWD/$OCTOGEE_DEPLOYMENT_TARGETS" ;;
esac
export OCTOGEE_DEPLOYMENT_TARGETS
# go run maps every non-zero exit to 1. The built command replaces this shell, so it receives signals and returns its own status.
binary_dir=$(mktemp -d "${TMPDIR:-/tmp}/with-platform-state.XXXXXX")
trap 'rm -rf "$binary_dir"' EXIT
go -C "$root/core/go" build -o "$binary_dir/with-platform-state" ./cmd/with-platform-state
WITH_PLATFORM_STATE_BUILD="$binary_dir/with-platform-state" exec "$binary_dir/with-platform-state" "$@"
