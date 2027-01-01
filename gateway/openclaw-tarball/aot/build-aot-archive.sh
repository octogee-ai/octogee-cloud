#!/usr/bin/env bash
# Package a deterministic Linux x64 OpenClaw Bun AOT archive on a GitHub-hosted ubuntu-24.04 runner.
set -euo pipefail

if [[ $# -lt 3 ]]; then
  echo "Usage: build-aot-archive.sh <openclaw-checkout-dir> <output-dir> <carry-patches.json>" >&2
  exit 2
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
checkout_dir="$(cd "$1" && pwd)"
output_dir="$(mkdir -p "$2" && cd "$2" && pwd)"
carry_patches="$(jq -ce 'objects' "$3")"

export CI=true
export DEBIAN_FRONTEND=noninteractive

BUN_VERSION="1.5.0"
BUN_REVISION="1.5.0+9749a871a"
BUN_ZIP_SHA256="a88270d43012c3dd0bf41f1977af753851c383b179c889ae1dba822c43533b8e"
BUN_SHA256="323303f7f3d43ff465f76d452a6a3a4a95c1493f76a4441b3f819f9a4e197f63"

GIT_COMMIT="$(git -C "$checkout_dir" rev-parse HEAD)"
[[ "$GIT_COMMIT" =~ ^[a-f0-9]{40}$ ]] || { echo "Invalid OpenClaw HEAD commit: $GIT_COMMIT" >&2; exit 1; }
export GIT_COMMIT
commit_epoch="$(git -C "$checkout_dir" show -s --format=%ct HEAD)"
export OPENCLAW_BUILD_TIMESTAMP="${OPENCLAW_BUILD_TIMESTAMP:-$(node -p "new Date(Number(process.argv[1]) * 1000).toISOString()" "$commit_epoch")}"

work_tmp="$(mktemp -d /tmp/openclaw-aot-build-XXXXXX)"
support_out="/tmp/support-out"
standalone_out="/tmp/standalone-aot-out"
rm -rf "$support_out" "$standalone_out"
trap 'rm -rf "$work_tmp" "$support_out" "$standalone_out"' EXIT

if ! command -v pnpm >/dev/null 2>&1; then
  pnpm_spec="$(node -e 'const pkg = JSON.parse(require("node:fs").readFileSync(process.argv[1], "utf8")); process.stdout.write(pkg.packageManager || "pnpm@12.31.0");' "$checkout_dir/package.json")"
  npm install --global "$pnpm_spec" --no-audit --no-fund >/dev/null
fi

mkdir -p "$work_tmp/bun-tools"
curl -fsSL --retry 3 --retry-all-errors \
  "https://github.com/oven-sh/bun/releases/download/bun-v${BUN_VERSION}/bun-linux-x64.zip" \
  -o "$work_tmp/bun-tools/bun-linux-x64.zip"
printf '%s  %s\n' "$BUN_ZIP_SHA256" "$work_tmp/bun-tools/bun-linux-x64.zip" | sha256sum -c -
unzip -q "$work_tmp/bun-tools/bun-linux-x64.zip" -d "$work_tmp/bun-tools"
bun="$work_tmp/bun-tools/bun-linux-x64/bun"
printf '%s  %s\n' "$BUN_SHA256" "$bun" | sha256sum -c -
test "$("$bun" --revision)" = "$BUN_REVISION"

cd "$checkout_dir"
pnpm install --frozen-lockfile
NODE_OPTIONS=--max-old-space-size=4096 pnpm build
NODE_OPTIONS=--max-old-space-size=4096 pnpm ui:build
jq -e '.commit == env.GIT_COMMIT' dist/build-info.json >/dev/null

plugins="$(grep -v '^[[:space:]]*$' "$script_dir/plugins.txt" | grep -v '^[[:space:]]*#' | paste -sd, -)"
compile=("$bun" scripts/build-bun-standalone.mjs "$standalone_out" --compile-aot --support-output "$support_out" --plugins "$plugins")
if [[ -x /usr/bin/time ]]; then
  compile=(/usr/bin/time -v "${compile[@]}")
fi
# Bun 1.5 sizes the bundler pool from UV_THREADPOOL_SIZE. Scan/link aborted twice on the 32-vCPU builder.
UV_THREADPOOL_SIZE=4 "${compile[@]}"

test -x "$support_out/debug/bin/bun"
test -x "$standalone_out/openclaw"
cp "$support_out/manifest.json" "$output_dir/support-manifest.json"
jq --argjson carryPatches "$carry_patches" '. + {$carryPatches}' "$standalone_out/manifest.json" > "$work_tmp/manifest.json"
cp "$work_tmp/manifest.json" "$standalone_out/manifest.json"
chmod -R a+rX "$standalone_out"
cp "$standalone_out/manifest.json" "$output_dir/manifest.json"

(
  cd "$standalone_out"
  ./openclaw --version
  find openclaw runtime manifest.json -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum > "$output_dir/runtime-checksums.sha256"
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@0" -cf - openclaw runtime manifest.json | gzip -n -1 > "$output_dir/openclaw-aot-linux-x64.tar.gz"
)

(
  cd "$output_dir"
  sha256sum openclaw-aot-linux-x64.tar.gz runtime-checksums.sha256 manifest.json support-manifest.json > SHA256SUMS
  sha256sum -c SHA256SUMS
)

node "$script_dir/verify-aot-archive.mjs" \
  --dir="$output_dir" \
  --source-sha="$GIT_COMMIT" \
  --bun-sha256="$BUN_SHA256" \
  --plugins-file="$script_dir/plugins.txt"

aot_sha256="$(awk '$2 == "openclaw-aot-linux-x64.tar.gz" { print $1 }' "$output_dir/SHA256SUMS")"
[[ "$aot_sha256" =~ ^[a-f0-9]{64}$ ]] || { echo "Missing archive SHA-256 in SHA256SUMS" >&2; exit 1; }
cp "$output_dir/openclaw-aot-linux-x64.tar.gz" "$output_dir/openclaw-aot-${aot_sha256:0:8}.tgz"

mkdir -p "$work_tmp/check-aot"
tar -xzf "$output_dir/openclaw-aot-linux-x64.tar.gz" -C "$work_tmp/check-aot"
(
  cd "$work_tmp/check-aot"
  sha256sum --quiet -c "$output_dir/runtime-checksums.sha256"
  cmp manifest.json "$output_dir/manifest.json"
  ./openclaw --version
)
