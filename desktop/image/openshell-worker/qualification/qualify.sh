#!/usr/bin/env bash
# Disposable, non-serving qualification fixture. No cloud access or Docker.
set -euo pipefail
umask 077
src=$(cd "$(dirname "$0")" && pwd -P)
repo=$(cd "$src/../../../.." && pwd -P)
work=$(mktemp -d /tmp/openshell-proof.XXXXXXXX)
cd "$work"
work=$PWD
cleanup() (
  # The parent records cancellation. Protect pg_ctl and removal against
  # signals sent to the foreground process group during teardown.
  trap '' TERM HUP INT
  if [[ -e db/postmaster.pid ]]; then
    pg_ctl -D "$work/db" -m fast -w -t 2 stop >/dev/null ||
      pg_ctl -D "$work/db" -m immediate -w -t 1 stop >/dev/null || return 1
  fi
  if [[ -e lifetime.lock ]] && ! python3 -I "$src/lifetime.py" lifetime.lock; then
    echo "Proof descendants may still be active. Preserving $work" >&2
    return 1
  fi
  rm -rf -- "$work"
)
trap cleanup EXIT
case "$(uname -sm)" in
  'Linux x86_64')
    cli=x86_64-unknown-linux-musl
    gateway=x86_64-unknown-linux-gnu
    cli_sha=c7a405a031cd2900d04a6489980a01653b6adac003b821dba0d5cc0e46240b5d
    gateway_sha=7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5 ;;
  'Darwin arm64')
    if ! python3 -I -c 'import os, sys; sys.exit(not (sys.version_info >= (3, 13) and hasattr(os, "waitid")))'; then
      echo "Darwin qualification requires Python 3.13 or newer with os.waitid" >&2
      exit 1
    fi
    cli=aarch64-apple-darwin
    gateway=$cli
    cli_sha=d0d13a5a7b8e7b6d9d2a51ea626325c5fbb4f061b01b822d45310346c2677041
    gateway_sha=5b38d9f77a8ed0eee448dea8d2266dae0f4bbc880f6769e7604bf595c93ef6cc ;;
  *) echo "Unsupported qualification host" >&2; exit 1 ;;
esac
fetch() {
  curl --proto '=https' --proto-redir '=https' --connect-timeout 10 --max-time 120 --retry-max-time 240 --retry 5 --retry-all-errors -fsSL -o "$2" "$1"
}
base=https://github.com/ai-openshell/openshell/releases/download/v0.1.12
fetch "$base/openshell-$cli.tar.gz" cli.tgz
fetch "$base/openshell-gateway-$gateway.tar.gz" gateway.tgz
printf '%s  cli.tgz\n%s  gateway.tgz\n' "$cli_sha" "$gateway_sha" | sha256sum -c -
tar -xzf cli.tgz openshell
tar -xzf gateway.tgz openshell-gateway
mkdir proto socket
while read -r _ name; do
  fetch "https://raw.githubusercontent.com/ai-openshell/openshell/v0.1.12/proto/$name" "$name"
done < "$src/proto.sha256"
sha256sum -c "$src/proto.sha256"
python3 -m venv venv
venv/bin/python -I -m pip install --only-binary=:all: --disable-pip-version-check \
  grpcio-tools==1.86.1 grpcio==1.86.1 protobuf==7.37.1 cryptography==51.0.1
venv/bin/python -I -m grpc_tools.protoc -I. --python_out=proto --grpc_python_out=proto ./*.proto
export PYTHONPATH="$work/proto:$src"
venv/bin/python -B -m unittest test_workspace_driver test_workspace_runtime test_qualification
(cd "$repo/core/go" && go build -mod=readonly -o "$work/cycle" "$src/cycle.go")
unset PGSERVICE PGHOSTADDR PGOPTIONS PGDATABASE PGUSER
export PGHOST="$work/socket" PGPORT=54830
initdb -D db -A trust --no-locale -E UTF8 >/dev/null
# Defer cancellation through creation of the postmaster PID file.
interrupted=0
trap 'interrupted=143' TERM
trap 'interrupted=130' INT
trap 'interrupted=129' HUP
(
  trap '' TERM HUP INT
  pg_ctl -D db -o "-k $PGHOST -h '' -p $PGPORT" -l "$work/pg.log" -w start
)
if (( interrupted )); then exit "$interrupted"; fi
createdb -h "$PGHOST" -p "$PGPORT" openshell_pool_test
if (( interrupted )); then exit "$interrupted"; fi
# Only this private fixture owns the maintenance database.
psql -X -h "$PGHOST" -p "$PGPORT" -v ON_ERROR_STOP=1 -d postgres -c 'REVOKE CONNECT ON DATABASE postgres, template1 FROM PUBLIC'
# Test the client behavior separately from the bootstrap's own error policy.
# A failed statement must terminate the script before the lifecycle runs.
bootstrap() {
  psql -X -v ON_ERROR_STOP=1 -d openshell_pool_test -f "$1"
}
if (( interrupted )); then exit "$interrupted"; fi
printf 'SELECT 1/0;\nSELECT 1;\n' > fail.sql
status=0
bootstrap fail.sql > fail.log 2>&1 || status=$?
[[ "$status" == 3 ]] || { echo "Unexpected bootstrap error handling" >&2; exit 1; }
if (( interrupted )); then exit "$interrupted"; fi
bootstrap "$repo/terraform/openshell-test/bootstrap.sql"
# The proof is the only background job. Signal the shell's job, never a
# saved numeric PID that could have been reaped and recycled. A trapped
# signal interrupts wait, so wait again before EXIT cleans up its state.
forward() {
  interrupted=$1
  kill -TERM %+ 2>/dev/null || true
}
trap 'forward 143' TERM
trap 'forward 130' INT
trap 'forward 129' HUP
if (( interrupted )); then exit "$interrupted"; fi
python3 -I "$src/lifetime.py" "$$" "" venv/bin/python -B "$src/prove.py" &
proof=$!
if (( interrupted )); then forward "$interrupted"; fi
status=0
wait "$proof" || status=$?
if (( interrupted )); then
  trap '' TERM INT HUP
  wait "$proof" 2>/dev/null || true
  exit "$interrupted"
fi
# Propagate cleanup failures on the normal path too. The EXIT trap
# handles signals and setup failures before this point.
trap - EXIT
# The proof has been reaped. A cancellation while pg_ctl is stopping must
# still fail qualification, but must not interrupt removal of temporary state.
trap 'interrupted=143' TERM
trap 'interrupted=130' INT
trap 'interrupted=129' HUP
cleanup
trap - TERM INT HUP
if (( interrupted )); then exit "$interrupted"; fi
exit "$status"
