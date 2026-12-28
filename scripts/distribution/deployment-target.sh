#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/../.." && pwd)
export OCTOGEE_DEPLOYMENT_TARGETS="${OCTOGEE_DEPLOYMENT_TARGETS:-$root/core/src/deployment-targets.json}"
binary_dir=$(mktemp -d)
trap 'rm -f "$binary_dir/deployment-target"; rmdir "$binary_dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
go -C "$root/core/go" build -buildvcs=false -o "$binary_dir/deployment-target" ./cmd/deployment-target
"$binary_dir/deployment-target" "$@"
