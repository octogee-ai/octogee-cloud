#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/../.." && pwd)
binary_dir=$(mktemp -d)
trap 'rm -f "$binary_dir/refresh-model-catalog"; rmdir "$binary_dir"' EXIT
go -C "$root/scripts/go" build -o "$binary_dir/refresh-model-catalog" ./cmd/refresh-model-catalog
"$binary_dir/refresh-model-catalog" --root="$root" "$@"
