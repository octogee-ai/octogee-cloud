#!/bin/sh
set -eu
# go run maps every non-zero exit to 1. Preserve the wrapped command's status.
binary_dir=$(mktemp -d)
trap 'rm -f "$binary_dir/with-platform-state"; rmdir "$binary_dir"' EXIT
go -C "$(dirname "$0")/../../core/go" build -o "$binary_dir/with-platform-state" ./cmd/with-platform-state
"$binary_dir/with-platform-state" "$@"
