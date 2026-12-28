#!/bin/sh
set -eu
# go run maps every non-zero exit to 1. Preserve the verdict and usage statuses.
binary_dir=$(mktemp -d)
trap 'rm -f "$binary_dir/probe"; rmdir "$binary_dir"' EXIT
go -C "$(dirname "$0")/../go" build -o "$binary_dir/probe" ./cmd/qualify-openshell
"$binary_dir/probe" "$@"
