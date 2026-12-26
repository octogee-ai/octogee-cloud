#!/usr/bin/env bash
# Disposable, non-serving qualification fixture. No cloud access or Docker.
set -euo pipefail
umask 077
src=$(cd "$(dirname "$0")" && pwd -P)
repo=$(cd "$src/../../../.." && pwd -P)

# The private supervisor calls each stage in its own process group.
if (( $# )); then
  work=$PWD
  [[ -f supervised && -n "${PROOF_SUPERVISOR:-}" ]] || exit 1
  case "$1" in
    --build)
      (cd "$repo/core/go" && go build -mod=readonly -o "$work/cycle" "$src/cycle.go")
      initdb -D db -A trust --no-locale -E UTF8 >/dev/null
      exit 0 ;;
    --prepare) ;;
    *) exit 1 ;;
  esac
  case "$(uname -sm)" in
    'Linux x86_64')
      checksum=(sha256sum)
      cli=x86_64-unknown-linux-musl
      gateway=x86_64-unknown-linux-gnu
      cli_sha=c7a405a031cd2900d04a6489980a01653b6adac003b821dba0d5cc0e46240b5d
      gateway_sha=7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5 ;;
    'Darwin arm64')
      checksum=(shasum -a 256)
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
  printf '%s  cli.tgz\n%s  gateway.tgz\n' "$cli_sha" "$gateway_sha" | "${checksum[@]}" -c -
  tar -xzf cli.tgz openshell
  tar -xzf gateway.tgz openshell-gateway
  mkdir proto socket
  while read -r _ name; do
    fetch "https://raw.githubusercontent.com/ai-openshell/openshell/v0.1.12/proto/$name" "$name"
  done < "$src/proto.sha256"
  "${checksum[@]}" -c "$src/proto.sha256"
  python3 -m venv venv
  venv/bin/python -I -m pip install --only-binary=:all: --disable-pip-version-check \
    grpcio-tools==1.86.1 grpcio==1.86.1 protobuf==7.37.1 cryptography==51.0.1
  venv/bin/python -I -m grpc_tools.protoc -I. --python_out=proto --grpc_python_out=proto ./*.proto
  if [[ ${PACKAGE_FIXTURE:-} == 1 ]]; then
    # Exercise the packaged code and native modules entirely on this runner.
    # No VM, image staging, publish, release pin or external listener.
    venv/bin/python -I -m pip download --only-binary=:all: --no-deps --require-hashes \
      --disable-pip-version-check -r "$src/../runtime-requirements.txt"
    python3 -IBS "$src/../package_runtime.py" . runtime
    python3 -IBS "$src/../package_runtime.py" . rebuilt
    venv/bin/python -IB "$src/../release_kit.py" compare runtime rebuilt
    cp "$src/../rollback.py" .
    python3 -IBS -c 'import sys; sys.path.insert(0, "runtime"); import grpc, openshell_pb2, workspace_driver'
  fi
  exit 0
fi

if [[ "$(uname -sm)" = 'Darwin arm64' ]]; then
  if ! python3 -I -c 'import os, sys; sys.exit(not (sys.version_info >= (3, 13) and hasattr(os, "waitid")))'; then
    echo "Darwin qualification requires Python 3.13 or newer with os.waitid" >&2
    exit 1
  fi
fi
work=$(mktemp -d /tmp/openshell-proof.XXXXXXXX)
cd "$work"
work=$PWD
trap 'rm -rf -- "$work"' EXIT
export PYTHONPATH="$work/proto:$src:$src/.."
if [[ ${PACKAGE_FIXTURE:-} == 1 ]]; then
  export PYTHONPATH="$work/runtime:$src:$src/.."
fi
unset PGSERVICE PGHOSTADDR PGOPTIONS PGDATABASE PGUSER
export PGHOST="$work/socket" PGPORT=54830
interrupted=0
# The fixture supervisor is the only background job. Signal the shell's job, never a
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
# Keep the shell responsible through interpreter startup. Only inspect the
# acknowledgment after wait, once the supervisor cannot start a database.
# shellcheck disable=SC2317,SC2329 # EXIT trap after handoff (ShellCheck 0.9 and 0.11)
recover() {
  trap '' TERM INT HUP
  if [[ -e "$work/supervised" ]]; then
    python3 -I "$src/lifetime.py" --recover "$work"
  elif [[ -d "$work" ]]; then
    rm -rf -- "$work"
  fi
}
trap recover EXIT
python3 -I "$src/lifetime.py" --fixture "$$" "$work" "$repo" "$src" --setup &
proof=$!
if (( interrupted )); then forward "$interrupted"; fi
status=0
wait "$proof" || status=$?
if (( interrupted )); then
  trap '' TERM INT HUP
  wait "$proof" 2>/dev/null || true
  exit "$interrupted"
fi
exit "$status"
