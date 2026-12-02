#!/usr/bin/env bash
# Qualify the routine catalog from the native DDL, then roll retained state from the oldest pin to the new build.
set -euo pipefail
: "${SOURCE_SHA:?SOURCE_SHA is required}"
: "${PREVIOUS_SHA:?PREVIOUS_SHA is required}"
: "${DSN:?DSN is required}"

echo "=== 1. Qualify agent-store routines against PostgreSQL 16 with pgvector 0.8.7 ==="
npm ci --prefix tests --no-audit --no-fund
ln -s ../tests/node_modules core/node_modules
OCTOGEE_TEST_POSTGRES_DSN="$DSN" node core/qualify-agent-store-routines.mjs --ddl=native-ddl.json --source-sha="$SOURCE_SHA" --write

echo "=== 2. Install the oldest retained pin and the new build ==="
mkdir -p /tmp/previous-prefix /tmp/new-prefix
npm install -g --prefix /tmp/previous-prefix --no-audit --no-fund ./previous-openclaw.tgz
npm install -g --prefix /tmp/new-prefix --no-audit --no-fund ./new-openclaw.tgz
INSTALLED_PREVIOUS=$(node -p 'require("/tmp/previous-prefix/lib/node_modules/openclaw/dist/build-info.json").commit')
INSTALLED_NEW=$(node -p 'require("/tmp/new-prefix/lib/node_modules/openclaw/dist/build-info.json").commit')
echo "previous=$INSTALLED_PREVIOUS new=$INSTALLED_NEW"
test "$INSTALLED_PREVIOUS" = "$PREVIOUS_SHA"
test "$INSTALLED_NEW" = "$SOURCE_SHA"

echo "=== 3. Roll retained state from the oldest pin to the new build ==="
OCTOGEE_TEST_OPENCLAW_PREVIOUS_BIN=/tmp/previous-prefix/bin/openclaw \
OCTOGEE_TEST_OPENCLAW_PREVIOUS_SHA="$PREVIOUS_SHA" \
OCTOGEE_TEST_OPENCLAW_BIN=/tmp/new-prefix/bin/openclaw \
OCTOGEE_TEST_POSTGRES_DSN="$DSN" \
npx --prefix tests vitest run --config tests/vitest.config.ts tests/specs/openclaw-state-pin-roll.spec.ts
