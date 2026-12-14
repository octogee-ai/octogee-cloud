#!/usr/bin/env bash
# Run on a non-root Linux fixture with Go, Git, Node 24, /usr/bin/rsync 3.x and OpenSSL.
# The transfer cases use only disposable directories and loopback sockets.
set -euo pipefail
cd "$(dirname "$0")/.."
suite() (
  cd go
  # Exercise the shipped implementation with the peer fixture. Also verify
  # that an explicit fallback build leaves provisioner dispatch to the bundle.
  go test -race -tags kind_native_provisioner -timeout 60s ./...
  go test -race -run '^TestResolveDispatch$' -timeout 60s .
)
case "${1:-}" in
  --suite)
    # Local package checks must also work on developers' Macs.
    if [[ "$(uname -s)" != Linux ]]; then suite; exit; fi
    ;;
  "") ;;
  *) echo "Usage: $0 [--suite]" >&2; exit 2 ;;
esac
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
if [[ "${1:-}" == --suite ]]; then
  # Exercise both peers in the regular package run, without a second pass.
  suite
else
  cd go
  go test -race -tags kind_native_provisioner -count=1 -run 'Test(NativeRsync|Rsync)' -timeout 60s -v ./internal/provisioner
fi
