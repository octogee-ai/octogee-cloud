#!/usr/bin/env bash
# Install the root and Mattermost archives together and check build-info, versions and the npm distribution patch.
set -euo pipefail
: "${SOURCE_SHA:?SOURCE_SHA is required}"
: "${VERSION:?VERSION is required}"
TARBALL=gateway/openclaw-tarball

if [[ "${SKIP_STAGED_NPM_EXTRACT:-0}" != "1" ]]; then
  echo "=== Staging vendored npm from the root archive ==="
  bash "$TARBALL/extract-npm.sh" "$TARBALL/openclaw-fork.tgz"
  STAGED_NPM=$(mktemp -d)
  tar -xzf "$TARBALL/npm-fork.tgz" -C "$STAGED_NPM" --strip-components=1
  node "$TARBALL/npm-distribution.test.mjs" "$STAGED_NPM"
  rm -rf "$STAGED_NPM"
fi

echo "=== Installing the root and Mattermost pair in one prefix ==="
PREFIX=$(mktemp -d)
npm install -g --prefix "$PREFIX" --no-audit --no-fund "./$TARBALL/openclaw-fork.tgz"
npm install -g --prefix "$PREFIX" --no-audit --no-fund "./$TARBALL/openclaw-mattermost-fork.tgz"

echo "=== Checking installed build-info for core, Codex, Parallel and Mattermost ==="
node - "$PREFIX" "$SOURCE_SHA" "$VERSION" <<'NODE'
const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const { createRequire } = require("node:module");
const [prefix, expectedSha, expectedVersion] = process.argv.slice(2);
const root = path.join(prefix, "lib/node_modules/openclaw");
const info = JSON.parse(fs.readFileSync(path.join(root, "dist/build-info.json"), "utf8"));
const readPackage = file => JSON.parse(fs.readFileSync(file, "utf8"));
const readVendored = tgz => JSON.parse(execFileSync("tar", ["-xOf", tgz, "package/package.json"], { encoding: "utf8" }));
const versions = {
  core: readPackage(path.join(root, "package.json")).version,
  mattermost: readPackage(path.join(prefix, "lib/node_modules/@openclaw/mattermost/package.json")).version,
  codex: readVendored(path.join(root, "vendor/openclaw-codex.tgz")).version,
  parallel: readVendored(path.join(root, "vendor/openclaw-parallel-plugin.tgz")).version,
};
console.log(JSON.stringify({ info, versions }));
if (info.commit !== expectedSha) throw new Error(`build-info commit ${info.commit} is not ${expectedSha}`);
for (const [name, version] of Object.entries(versions)) {
  if (version !== expectedVersion) throw new Error(`${name} version ${version} is not ${expectedVersion}`);
}
console.log("PASS: the installed pair reports one build");
const requireOpenClaw = createRequire(path.join(root, "package.json"));
requireOpenClaw("@homebridge/ciao/native.js");
const { Ajv } = requireOpenClaw("@modelcontextprotocol/client/validators/ajv");
const validate = new Ajv().compile({ type: "string" });
if (!validate("installed") || validate(1)) throw new Error("Installed MCP schema validation failed");
console.log("PASS: installed Ciao and MCP schema validation load their runtime dependencies");
NODE

echo "=== Checking the nested installed npm distribution ==="
NESTED="$PREFIX/lib/node_modules/openclaw/node_modules/npm"
test -d "$NESTED" || { echo "The installed root package has no nested npm distribution at $NESTED" >&2; exit 1; }
node "$TARBALL/npm-distribution.test.mjs" "$NESTED"
rm -rf "$PREFIX"
