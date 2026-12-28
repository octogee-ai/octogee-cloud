#!/bin/sh
set -eu
script=$0
while [ -L "$script" ]; do
  link=$(readlink "$script")
  case $link in
    /*) script=$link ;;
    *) script=$(dirname "$script")/$link ;;
  esac
done
root=$(cd -P "$(dirname "$script")/../.." && pwd)
export OCTOGEE_DEPLOYMENT_TARGETS="${OCTOGEE_DEPLOYMENT_TARGETS:-$root/core/go/deploymenttarget/deployment-targets.json}"
binary_dir=$(mktemp -d)
binary_dir=$(cd "$binary_dir" && pwd)
trap 'rm -f "$binary_dir/deployment-target"; rmdir "$binary_dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
go -C "$root/core/go" build -buildvcs=false -o "$binary_dir/deployment-target" ./cmd/deployment-target
"$binary_dir/deployment-target" "$@"
