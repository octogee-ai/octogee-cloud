#!/usr/bin/env bash
set -euo pipefail

profile="${1:?image profile required: gateway or isolated}"
desktop_profile="${BUILDER_DESKTOP_PROFILE:-workstation}"
runtime_root="${OPENCLAW_RUNTIME_DEPS_ROOT:-/opt/openclaw-runtime-deps/npm}"
global_root="${NPM_GLOBAL_ROOT:-$(npm root -g)}"
aot_root="${OPENCLAW_AOT_ROOT:-/opt/openclaw-aot}"
tool_bin="${OCTOGEE_TOOL_BIN_DIR:-/usr/local/bin}"
chromium_bin="${OCTOGEE_CHROMIUM_BIN:-/usr/bin/chromium}"
gh_bin="${OCTOGEE_GH_BIN:-$(command -v gh || true)}"

fail() {
  echo "FATAL: $*" >&2
  exit 1
}

session_bus_daemons() {
  pgrep -f '(^|/)dbus-daemon( |$)' | wc -l | tr -d ' ' || true
}

staged_plugin() {
  [ -n "$(find "$runtime_root" -type d -path "*/node_modules/@openclaw/$1" -print -quit)" ]
}

case "$profile" in
  gateway|isolated) ;;
  *) fail "unknown image profile: $profile" ;;
esac

case "$desktop_profile" in
  workstation|headless) ;;
  *) fail "unknown BUILDER_DESKTOP_PROFILE: $desktop_profile" ;;
esac

test -d "$runtime_root" || fail "OpenClaw runtime dependency root is absent: $runtime_root"

octogee_root="${OCTOGEE_ROOT:-/octogee}"
node_openclaw_root="$global_root/openclaw"
test -d "$aot_root/runtime/dist/extensions" \
  || fail "OpenClaw AOT bundled extensions root is absent: $aot_root/runtime/dist/extensions"
bundled_extensions_root="$aot_root/runtime/dist/extensions"
test -x "$aot_root/openclaw" || fail "OpenClaw AOT binary is not executable: $aot_root/openclaw"
test -f "$aot_root/manifest.json" || fail "OpenClaw AOT manifest.json is absent: $aot_root/manifest.json"
node -e 'const fs = require("node:fs"); const m = JSON.parse(fs.readFileSync(process.argv[1], "utf8")); if (m.mode !== "aot") process.exit(1);' "$aot_root/manifest.json" \
  || fail "OpenClaw AOT manifest.json does not declare mode=aot"
test ! -e "$node_openclaw_root" || fail "Node OpenClaw root must not coexist with Bun AOT runtime: $node_openclaw_root"
test ! -e "$octogee_root/node_modules" || fail "Gateway runtime must not ship $octogee_root/node_modules"
test ! -e "$octogee_root/core" || fail "Gateway runtime must not ship $octogee_root/core"

test -f "$bundled_extensions_root/mattermost/package.json" \
  || fail "Mattermost is not bundled under $bundled_extensions_root"
! staged_plugin mattermost || fail "@openclaw/mattermost must not be staged under $runtime_root"
test -f "$bundled_extensions_root/codex/package.json" \
  || fail "Codex is not bundled under $bundled_extensions_root"
! staged_plugin codex || fail "@openclaw/codex must not be staged under $runtime_root"
test -f "$bundled_extensions_root/parallel/package.json" \
  || fail "Parallel is not bundled under $bundled_extensions_root"
! staged_plugin parallel-plugin || fail "@openclaw/parallel-plugin must not be staged under $runtime_root"
test -f "$bundled_extensions_root/openshell/package.json" \
  || fail "OpenShell is not bundled under $bundled_extensions_root"
! staged_plugin openshell || fail "@openclaw/openshell must not be staged under $runtime_root"

test -x "$tool_bin/openshell" || fail "$tool_bin/openshell is not executable"
"$tool_bin/openshell" --version >/dev/null || fail "openshell --version failed"
test ! -e "$global_root/@sparticuz/chromium" || fail "@sparticuz/chromium must not be installed under $global_root"

if [ "$profile" = gateway ]; then
  test ! -e "$tool_bin/claude" || fail "Shared gateway image must not ship $tool_bin/claude"
  test ! -e "$tool_bin/codex" || fail "Shared gateway image must not ship $tool_bin/codex"
  test ! -x "$chromium_bin" || fail "Shared gateway image must not ship executable $chromium_bin"
fi

if [ "$profile" = isolated ]; then
  test -e "$global_root/@anthropic-ai/claude-code" || fail "@anthropic-ai/claude-code is absent from $global_root"
  test -e "$global_root/@openai/codex" || fail "@openai/codex is absent from $global_root"
  test -x "$tool_bin/claude" || fail "$tool_bin/claude is not executable"
  "$tool_bin/claude" --version >/dev/null || fail "claude --version failed"
  test -x "$tool_bin/codex" || fail "$tool_bin/codex is not executable"
  "$tool_bin/codex" --version >/dev/null || fail "codex --version failed"
  if [ "$desktop_profile" = workstation ]; then
    test -x "$chromium_bin" || fail "$chromium_bin is not executable"
  else
    test ! -x "$chromium_bin" || fail "Headless isolated image must not ship executable $chromium_bin"
  fi
  test -x "$gh_bin" || fail "gh is not executable: ${gh_bin:-not on PATH}"
  command -v pgrep >/dev/null || fail "pgrep is required to count dbus-daemon processes"
  gh_home="$(mktemp -d)"
  buses_before="$(session_bus_daemons)"
  for _ in 1 2 3; do
    env -u GH_TOKEN -u GITHUB_TOKEN HOME="$gh_home" "$gh_bin" auth token --hostname github.com >/dev/null 2>&1 || true
  done
  buses_after="$(session_bus_daemons)"
  rm -rf "$gh_home"
  [ "$buses_after" -le "$buses_before" ] \
    || fail "gh auth token leaves dbus-daemon processes behind ($buses_before before three runs, $buses_after after)"

  for name in \
    OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256 \
    OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH \
    OCTOGEE_BUILDER_TOOL_GROUPS_SHA256 \
    OCTOGEE_BUILDER_TOOL_GROUPS_PATH; do
    test -n "${!name:-}" || fail "$name is unset in the isolated image"
  done
  echo "$OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256  $OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH" | sha256sum -c - >/dev/null \
    || fail "Isolated toolchain lock does not match OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256"
  echo "$OCTOGEE_BUILDER_TOOL_GROUPS_SHA256  $OCTOGEE_BUILDER_TOOL_GROUPS_PATH" | sha256sum -c - >/dev/null \
    || fail "Isolated tool groups do not match OCTOGEE_BUILDER_TOOL_GROUPS_SHA256"
fi

echo "OpenClaw runtime image gate: PASS ($profile)"
