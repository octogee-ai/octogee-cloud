#!/bin/sh
exec /octogee/gateway/bundled-entrypoint-runner.sh \
  /octogee/scripts/entrypoints/isolated-toolchain-command.ts \
  "$(basename "$0")" "$@"
