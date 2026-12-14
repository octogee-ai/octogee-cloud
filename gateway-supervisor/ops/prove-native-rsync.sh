#!/usr/bin/env bash
# Run on a non-root Linux fixture with Go, Git, Node 24, /usr/bin/rsync 3.x and OpenSSL.
# The transfer cases use only disposable directories and loopback sockets.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ "$(uname -s)" != Linux || "$EUID" == 0 || ! -x /usr/bin/rsync || ! -x /usr/bin/openssl ]] || ! command -v git >/dev/null; then
  echo 'Use a non-root Linux fixture with Git, rsync and OpenSSL installed.' >&2
  exit 1
fi
peer_dir="$(mktemp -d)"
trap 'rm -f "$peer_dir/peer.mjs"; rmdir "$peer_dir"' EXIT
export OCTOGEE_RSYNC_TS_PEER="$peer_dir/peer.mjs"
node_modules/.bin/esbuild __tests__/fixtures/rsync-peer.ts \
  --bundle --platform=node --target=node24 --format=esm \
  --banner:js='import {createRequire} from "node:module";const require=createRequire(import.meta.url);' \
  --outfile="$OCTOGEE_RSYNC_TS_PEER"
cd go
go test -race -count=1 -run 'Test(NativeRsync|Rsync)' -timeout 60s -v ./internal/provisioner
