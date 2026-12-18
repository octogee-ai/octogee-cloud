#!/bin/sh
set -eu

supervisor_bin="${OCTOGEE_SUPERVISOR_BIN:-/usr/local/bin/octogee-supervisor}"

case "${1:-}" in
  */entrypoints/*.ts)
    scripts_root=${1%/entrypoints/*.ts}
    entrypoint=${1##*/}
    stem=${entrypoint%.ts}
    if [ -x "$supervisor_bin" ] && "$supervisor_bin" --supports "$stem" >/dev/null 2>&1; then
      shift
      exec "$supervisor_bin" "$stem" "$@"
    fi
    for dir in "${scripts_root}/bundled-entrypoints" "${scripts_root}/shared-runners"; do
      bundled="${dir}/${stem}.mjs"
      if [ -f "$bundled" ]; then
        shift
        exec node "$bundled" "$@"
      fi
    done
    if [ -x "$1" ]; then
      exec "$@"
    fi
    ;;
esac
exec "$@"
