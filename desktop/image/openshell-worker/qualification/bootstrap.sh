#!/usr/bin/env bash
# Run only under the independent fixture supervisor.
set -euo pipefail
# Let a foreground client finish before cancellation. The outer supervisor
# enforces the deadline even if that client never returns.
trap 'exit 143' TERM
repo=$1
src=$2
export PGOPTIONS="-c statement_timeout=5000 -c lock_timeout=3000"
createdb -h "$PGHOST" -p "$PGPORT" openshell_pool_test
# Only this private fixture owns the maintenance database.
psql -X -h "$PGHOST" -p "$PGPORT" -v ON_ERROR_STOP=1 -d postgres -c 'REVOKE CONNECT ON DATABASE postgres, template1 FROM PUBLIC'
# Test the client behavior separately from the bootstrap's own error policy.
# A failed statement must terminate the script before the lifecycle runs.
bootstrap() {
  psql -X -v ON_ERROR_STOP=1 -d openshell_pool_test -f "$1"
}
printf 'SELECT 1/0;\nSELECT 1;\n' > fail.sql
status=0
bootstrap fail.sql > fail.log 2>&1 || status=$?
[[ "$status" == 3 ]] || { echo "Unexpected bootstrap error handling" >&2; exit 1; }
bootstrap "$repo/terraform/openshell-test/bootstrap.sql"
unset PGOPTIONS
# Keep the packaged modules ahead of the fixture source directory.
exec venv/bin/python -BP "$src/prove.py"
