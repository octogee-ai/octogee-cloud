#!/usr/bin/env bash
# Run with Go (and on Linux for live rsync tests: Git, /usr/bin/rsync 3.x and OpenSSL).
# The transfer cases use only disposable directories and loopback sockets.
set -euo pipefail
cd "$(dirname "$0")/.."
suite() (
  cd go
  go test -race -count=1 -tags kind_native_provisioner -timeout 120s . ./internal/provisioner
  go test -race -count=1 -run '^TestResolveDispatch$' -timeout 60s .
)
case "${1:-}" in
  --suite)
    suite
    exit
    ;;
  "") ;;
  *) echo "Usage: $0 [--suite]" >&2; exit 2 ;;
esac
if [[ "$(uname -s)" != Linux || "$EUID" == 0 || ! -x /usr/bin/rsync || ! -x /usr/bin/openssl ]] || ! command -v git >/dev/null; then
  echo 'Use a non-root Linux fixture with Git, rsync and OpenSSL installed.' >&2
  exit 1
fi
cd go
go test -race -tags kind_native_provisioner -count=1 -run 'Test(NativeRsync|Rsync)' -timeout 60s -v ./internal/provisioner
