#!/usr/bin/env bash
# Runs inside a built gateway image: write the class config through the real pre-boot writers, validate it natively,
# compare the isolated Doctor strictly, and exercise the plugin registry, Codex hooks, Skills and Memory workers.
set -euo pipefail
: "${EXPECTED_SHA:?EXPECTED_SHA is required}"
: "${CLASS:?CLASS is required}"
: "${TEMPLATE:?TEMPLATE is required}"
: "${DSN:?DSN is required}"

if [ -d "${OPENCLAW_AOT_ROOT:-/opt/openclaw-aot}/runtime" ]; then
  OPENCLAW_INSTALL_ROOT="${OPENCLAW_AOT_ROOT:-/opt/openclaw-aot}"
  OPENCLAW_RUNTIME_ROOT="$OPENCLAW_INSTALL_ROOT/runtime"
else
  OPENCLAW_INSTALL_ROOT="/usr/local/lib/node_modules/openclaw"
  OPENCLAW_RUNTIME_ROOT="/usr/local/lib/node_modules/openclaw"
fi

cat "$OPENCLAW_INSTALL_ROOT/dist/build-info.json"
ACTUAL_SHA=$(node -p 'require(process.argv[1]).commit' "$OPENCLAW_INSTALL_ROOT/dist/build-info.json")
test "$ACTUAL_SHA" = "$EXPECTED_SHA"
openclaw --version

HOME_DIR=/home/node
STATE_DIR="$HOME_DIR/.openclaw"
AGENT=octogee-refresh-fixture-coach
mkdir -p "$STATE_DIR/secrets" "$HOME_DIR/customers/refresh-fixture/workspace" "$HOME_DIR/customers/refresh-fixture/.openclaw-agent"
ln -sfn /octogee/extensions "$STATE_DIR/extensions"
ln -sfn /opt/openclaw-runtime-deps/npm "$STATE_DIR/npm"
cp "/octogee/gateway/$TEMPLATE" "$STATE_DIR/openclaw.json"
printf '%s' '{}' > "$STATE_DIR/secrets/mattermost-accounts.json"
printf '%s' 'qual-sa-token' > "$HOME_DIR/broker-token"
chmod 600 "$HOME_DIR/broker-token" "$STATE_DIR/secrets/mattermost-accounts.json"

node - "$STATE_DIR/openclaw.json" "$CLASS" "$AGENT" <<'NODE'
const fs = require("node:fs");
const [file, cls, agent] = process.argv.slice(2);
const cfg = JSON.parse(fs.readFileSync(file, "utf8"));
cfg.database ??= {};
cfg.database.postgres ??= {};
cfg.database.postgres.schemaPrefix = `qual_${cls}`;
cfg.agents ??= {};
cfg.agents.entries ??= {};
cfg.agents.entries[agent] = {
  name: "Refresh Fixture Coach",
  workspace: "/home/node/customers/refresh-fixture/workspace",
  agentDir: "/home/node/customers/refresh-fixture/.openclaw-agent",
};
cfg.channels ??= {};
cfg.channels.mattermost ??= {};
cfg.channels.mattermost.accounts ??= {};
cfg.channels.mattermost.accounts[agent] = { enabled: true, botToken: "fixture-bot-token", baseUrl: "http://127.0.0.1:8065" };
fs.writeFileSync(file, JSON.stringify(cfg, null, 2));
NODE

export HOME="$HOME_DIR"
export OPENCLAW_STATE_DIR="$STATE_DIR"
export OPENCLAW_CONFIG_PATH="$STATE_DIR/openclaw.json"
export OPENCLAW_OFFLINE=1
export OPENCLAW_AGENT_STORE_DSN="$DSN"
export MM_URL="http://127.0.0.1:8065"
export MM_SITE_URL="http://127.0.0.1:8065"
export MM_INTERACTIONS_CALLBACK_BASE_URL="http://127.0.0.1:3000"
export MM_INTERACTIONS_ALLOWED_SOURCE_IPS="127.0.0.1/32"
export FLEET_BROKER_URL="http://127.0.0.1:3001/internal/fleet"
export OCTOGEE_API_SA_TOKEN_PATH="$HOME_DIR/broker-token"
export CUSTOMERS_DIR="$HOME_DIR/customers"
export GATEWAY_CLASS="$CLASS"
export GATEWAY_ID="refresh-qualification"
export USER_SLUG="refresh-fixture"
export USER_NAME="refresh-fixture"
export USER_EMAIL="refresh-fixture@example.invalid"

/octogee/gateway/bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/pre-boot-config.ts
node /octogee/gateway/apply-gateway-class-policy.mjs

if ! openclaw config validate --json > /tmp/validate.json 2> /tmp/validate.err; then
  echo "=== config validate FAILED ===" >&2
  cat /tmp/validate.json /tmp/validate.err >&2
  exit 1
fi
node -e 'const r = JSON.parse(require("fs").readFileSync("/tmp/validate.json", "utf8")); if (r.valid !== true) { console.error(r); process.exit(1); }'
echo "Native config validate passed for $CLASS"

if [[ "$CLASS" == isolated ]]; then
  cp "$STATE_DIR/openclaw.json" /tmp/before-doctor.json
  DOCTOR_STATUS=0
  openclaw doctor --fix --non-interactive --skip-recovery-backups > /tmp/doctor.log 2>&1 || DOCTOR_STATUS=$?
  cat /tmp/doctor.log
  echo "Doctor exited $DOCTOR_STATUS"
  grep -q "Doctor complete." /tmp/doctor.log || { echo "Doctor did not run to completion" >&2; exit 1; }
  node - /tmp/before-doctor.json "$STATE_DIR/openclaw.json" <<'NODE'
const fs = require("node:fs");
const [beforeFile, afterFile] = process.argv.slice(2);
const before = JSON.parse(fs.readFileSync(beforeFile, "utf8"));
const after = JSON.parse(fs.readFileSync(afterFile, "utf8"));
const normalize = cfg => {
  const copy = JSON.parse(JSON.stringify(cfg));
  if (copy.meta) delete copy.meta.lastTouchedVersion;
  for (const id of Object.keys(copy.agents?.defaults?.models ?? {})) {
    if (id.startsWith("platform-openrouter/")) delete copy.agents.defaults.models[id];
  }
  return copy;
};
const strictKeys = ["agents", "channels", "gateway", "database", "tools", "models", "auth", "secrets", "browser", "bindings", "discovery", "meta"];
const b = normalize(before), a = normalize(after);
const mutated = strictKeys.filter(key => JSON.stringify(b[key]) !== JSON.stringify(a[key]));
for (const key of mutated) console.error(`Doctor mutated default key ${key}:\n  before ${JSON.stringify(b[key])}\n  after  ${JSON.stringify(a[key])}`);
for (const key of new Set([...Object.keys(before), ...Object.keys(after)])) {
  if (!strictKeys.includes(key) && JSON.stringify(before[key]) !== JSON.stringify(after[key])) console.log(`Doctor changed non-authored key ${key}`);
}
if (mutated.length) throw new Error(`Strict isolated Doctor comparison failed on ${mutated.join(", ")}`);
console.log("Strict isolated Doctor comparison passed with no default key mutations");
NODE
  cp /tmp/before-doctor.json "$STATE_DIR/openclaw.json"
fi

openclaw plugins registry --refresh
openclaw plugins list --json > /tmp/plugins.json
node -e '
const data = JSON.parse(require("fs").readFileSync("/tmp/plugins.json", "utf8"));
const list = Array.isArray(data) ? data : (data.plugins || []);
if (list.length < 50) throw new Error(`Too few plugins indexed: ${list.length}`);
for (const id of ["mattermost", "codex", "parallel"]) if (!list.some(p => p.id === id)) throw new Error(`Missing bundled plugin ${id}`);
console.log(`Plugin registry lists ${list.length} plugins`);
'
if [ "$OPENCLAW_RUNTIME_ROOT" = "$OPENCLAW_INSTALL_ROOT" ]; then
  node /tmp/verify-codex-native-hook-runtime.mjs "$OPENCLAW_RUNTIME_ROOT/dist/extensions/codex/package.json"
else
  # The AOT binary holds the Codex modules, so there are no files to import; its own report must name the bundled plugin.
  openclaw plugins inspect codex --json > /tmp/codex-inspect.json
  node - /tmp/codex-inspect.json "$OPENCLAW_RUNTIME_ROOT/dist/extensions/codex" <<'NODE'
const fs = require("node:fs");
const [file, expectedRoot] = process.argv.slice(2);
const raw = JSON.parse(fs.readFileSync(file, "utf8"));
const plugin = raw.plugin ?? raw;
if (plugin.id !== "codex" || plugin.origin !== "bundled" || plugin.trust?.reason !== "bundled" || plugin.trust.origin !== "bundled") {
  throw new Error(`Expected bundled Codex, received ${JSON.stringify({ id: plugin.id, origin: plugin.origin, trust: plugin.trust })}`);
}
if (plugin.rootDir !== expectedRoot) throw new Error(`Codex resolved outside the AOT runtime: ${plugin.rootDir}`);
console.log(`Codex AOT gate: PASS (bundled ${plugin.version} at ${plugin.rootDir})`);
NODE
  # AOT embeds the modules. Probe in a fresh state directory because Shared disables Codex.
  probe=$(mktemp -d)
  printf '%s\n' '{"plugins":{"allow":["codex"],"entries":{"codex":{"enabled":true}}}}' > "$probe/openclaw.json"
  OPENCLAW_STATE_DIR="$probe" OPENCLAW_CONFIG_PATH="$probe/openclaw.json" \
    "$OPENCLAW_INSTALL_ROOT/openclaw" plugins inspect codex --runtime --json \
    | node /tmp/verify-codex-aot.mjs "$OPENCLAW_INSTALL_ROOT/manifest.json"
fi

openclaw skills list --agent "$AGENT" --json > /tmp/skills.json
node -e '
const data = JSON.parse(require("fs").readFileSync("/tmp/skills.json", "utf8"));
const list = Array.isArray(data) ? data : (data.skills || []);
if (list.length === 0) throw new Error("The Skills worker returned no skills");
console.log(`Skills worker returned ${list.length} entries`);
'
openclaw memory status --agent "$AGENT" --json > /tmp/memory.json
echo "Memory worker answered"
echo "Runtime qualification passed for $CLASS"
