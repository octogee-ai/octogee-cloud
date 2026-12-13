#!/bin/sh
set -eu

export NODE_OPTIONS="${NODE_OPTIONS:+$NODE_OPTIONS }--v8-pool-size=1"
export UV_THREADPOOL_SIZE=1
export GOMAXPROCS=1

case "${1:-}" in
  /octogee/scripts/entrypoints/*.ts) entrypoint=${1##*/} ;;
  *) printf 'Expected a Shared runner entrypoint\n' >&2; exit 2 ;;
esac
stem=${entrypoint%.ts}
supervisor_bin="${OCTOGEE_SUPERVISOR_BIN:-/usr/local/bin/octogee-supervisor}"
if [ -x "$supervisor_bin" ] && "$supervisor_bin" --supports "$stem" >/dev/null 2>&1; then
  shift
  exec "$supervisor_bin" "$stem" "$@"
fi
shift
exec node "/octogee/scripts/shared-runners/${stem}.mjs" "$@"
