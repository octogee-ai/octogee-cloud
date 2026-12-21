#!/usr/bin/env bash
set -euo pipefail

SANDBOX_ROOT="${OPENSHELL_VERIFY_SANDBOX_ROOT:-/sandbox}"
EXPECTED_OWNER="${OPENSHELL_VERIFY_EXPECTED_OWNER:-1000660000:1000660000}"

fail() {
  echo "openshell-sandbox verify failed: $*" >&2
  exit 1
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || fail "missing required command: $1"
}

for cmd in sh sleep node python3 git jq rg ps find stat readlink mkdir mv rm rmdir; do
  require_cmd "$cmd"
done

test -x /bin/sh || fail "missing /bin/sh"
node --version >/dev/null || fail "node --version failed"
python3 --version >/dev/null || fail "python3 --version failed"
git --version >/dev/null || fail "git --version failed"
jq --version >/dev/null || fail "jq --version failed"
rg --version >/dev/null || fail "rg --version failed"

hooks_path="$(git config --system --get core.hooksPath 2>/dev/null || true)"
[[ "$hooks_path" == "/dev/null" ]] || fail "expected git system core.hooksPath=/dev/null, got '${hooks_path}'"

resolved_root="$(readlink -f "$SANDBOX_ROOT")" || fail "readlink -f failed for ${SANDBOX_ROOT}"
[[ -n "$resolved_root" ]] || fail "readlink -f returned empty path for ${SANDBOX_ROOT}"

for dir in "$SANDBOX_ROOT" "${SANDBOX_ROOT}/workspace" "${SANDBOX_ROOT}/agent"; do
  [[ -d "$dir" ]] || fail "missing required directory: ${dir}"
  owner="$(stat -c '%u:%g' "$dir" 2>/dev/null)" || fail "GNU stat -c failed for ${dir}"
  [[ "$owner" == "$EXPECTED_OWNER" ]] || fail "directory ${dir} owned by ${owner}, expected ${EXPECTED_OWNER}"
done

find "$SANDBOX_ROOT" -maxdepth 1 >/dev/null || fail "find failed on ${SANDBOX_ROOT}"

for forbidden in curl wget ssh nc netcat ncat; do
  if command -v "$forbidden" >/dev/null 2>&1; then
    fail "forbidden network binary present on PATH: ${forbidden}"
  fi
done

echo "openshell-sandbox contract verified"
