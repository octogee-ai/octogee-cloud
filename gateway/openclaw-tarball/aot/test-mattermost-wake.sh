#!/usr/bin/env bash
# Run against a trusted, patched OpenClaw checkout with its test dependencies installed.
set -euo pipefail
if [[ $# != 1 ]]; then
  echo "Usage: test-mattermost-wake.sh <openclaw-checkout-dir>" >&2
  exit 2
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd -- "$1"
git apply --reverse --check "$script_dir/patches/0010-confirm-mattermost-socket-after-wake.patch"

# The common transport tests expect a single protocol heartbeat. Start
# every worker in cluster mode. Only the VM cases opt into gce-vm via
# vi.stubEnv, independently of the host running this suite.
export GATEWAY_RUNTIME_KIND=cluster
exec node scripts/run-vitest.mjs \
  extensions/mattermost/src/channel-actions-setup-status.contract.test.ts \
  extensions/mattermost/src/mattermost/monitor-websocket.capture.test.ts \
  extensions/mattermost/src/mattermost/monitor-websocket.test.ts \
  --maxWorkers=1
