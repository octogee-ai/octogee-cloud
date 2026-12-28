#!/usr/bin/env bash
# Roll retained state from the oldest pin to the new build.
set -euo pipefail
: "${SOURCE_SHA:?SOURCE_SHA is required}"
: "${PREVIOUS_SHA:?PREVIOUS_SHA is required}"
: "${DSN:?DSN is required}"

echo "=== 1. Install the oldest retained pin and the new build in parallel ==="
mkdir -p /tmp/previous-prefix /tmp/new-prefix
PREV_LOG=$(mktemp)
NEW_LOG=$(mktemp)
trap 'rm -f "$PREV_LOG" "$NEW_LOG"' EXIT

npm install -g --prefix /tmp/previous-prefix --no-audit --no-fund ./previous-openclaw.tgz >"$PREV_LOG" 2>&1 &
PID_PREV=$!
npm install -g --prefix /tmp/new-prefix --no-audit --no-fund ./new-openclaw.tgz >"$NEW_LOG" 2>&1 &
PID_NEW=$!

PREV_STATUS=0
NEW_STATUS=0
wait "$PID_PREV" || PREV_STATUS=$?
wait "$PID_NEW" || NEW_STATUS=$?
cat "$PREV_LOG"
cat "$NEW_LOG"
if [[ "$PREV_STATUS" != 0 || "$NEW_STATUS" != 0 ]]; then
  echo "Global OpenClaw install failed (previous=$PREV_STATUS new=$NEW_STATUS)" >&2
  exit 1
fi

INSTALLED_PREVIOUS=$(node -p 'require("/tmp/previous-prefix/lib/node_modules/openclaw/dist/build-info.json").commit')
INSTALLED_NEW=$(node -p 'require("/tmp/new-prefix/lib/node_modules/openclaw/dist/build-info.json").commit')
echo "previous=$INSTALLED_PREVIOUS new=$INSTALLED_NEW"
test "$INSTALLED_PREVIOUS" = "$PREVIOUS_SHA"
test "$INSTALLED_NEW" = "$SOURCE_SHA"

echo "=== 2. Roll retained state from the oldest pin to the new build and rebuild agent memory ==="
export OCTOGEE_TEST_OPENCLAW_PREVIOUS_BIN=/tmp/previous-prefix/bin/openclaw
export OCTOGEE_TEST_OPENCLAW_BIN=/tmp/new-prefix/bin/openclaw
export OCTOGEE_TEST_POSTGRES_DSN="$DSN"
cd gateway-supervisor/go/internal/runtimerestore
chmod +x native.test
./native.test -test.v -test.timeout 20m -test.run '^TestNative(StateRolls|Memory)'
