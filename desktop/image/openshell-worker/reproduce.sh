#!/usr/bin/env bash
# Reproduce the historical workspace record. No signing key, publish step or VM.
set -euo pipefail
umask 077
if (( $# < 1 || $# > 2 || EUID == 0 )); then
  echo 'Run unprivileged with SOURCE_CHECKOUT [TRUSTED_OFFLINE_INPUT_DIRECTORY].' >&2
  exit 1
fi
here=$(cd "$(dirname "$0")" && pwd -P)
revision=8f39918468649d42dbf03798c0966349613b7c58
image=e7eb637a371cde6969075753238611dfda78dc9eeea4b5790708ebf4f1addee7
request=e5ab226ec3b3054f9a8d497691a9cf01dc5c8108e9c6357713b22723799a4ed7
record=$here/../../../docs/openshell-releases/workspace-entry-8f3991846.json
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT
recipe=$work/recipe
inputs=$work/inputs
mkdir "$recipe" "$inputs"

# Read the committed tree, not the mutable checkout or a later launcher pin.
git -C "$1" archive --format=tar "$revision:desktop/image/openshell-worker" > "$work/recipe.tar"
tar -xf "$work/recipe.tar" -C "$recipe"
if (( $# == 2 )); then
  inputs=$(cd "$2" && pwd -P)
else
  fetch() {
    curl -q --proto '=https' --proto-redir '=https' --connect-timeout 10 --max-time 120 \
      --retry-max-time 240 --retry 5 --retry-all-errors -fsSL -o "$inputs/$2" "$1"
  }
  base=https://github.com/ai-openshell/openshell/releases/download/v0.1.12
  fetch "$base/openshell-gateway-x86_64-unknown-linux-gnu.tar.gz" gateway.tgz
  while read -r _ name; do
    fetch "https://raw.githubusercontent.com/ai-openshell/openshell/v0.1.12/proto/$name" "$name"
  done < "$recipe/qualification/proto.sha256"
  python3 -IB -m pip download --disable-pip-version-check --only-binary=:all: --no-deps --require-hashes \
    -r "$recipe/runtime-requirements.txt" -d "$inputs"
  docker pull --platform linux/amd64 "python@sha256:$image"
fi

# Rootless Docker maps a nonzero container UID to a different host UID.
# Stream only the pinned build inputs and recipe, never a bind mount.
# Keep the two temporary filesystems private to separate containers.
python3 -IB "$here/package_transfer.py" pack "$recipe" "$inputs" "$work/input.tar"
for build in first second; do
  mkdir "$work/$build"
  docker run --rm -i --platform linux/amd64 --pull=never --network=none --read-only \
    --user 1001:1001 --cap-drop=ALL --security-opt=no-new-privileges \
    --tmpfs /build:rw,nosuid,nodev,exec,size=512m,mode=1777 -w /build \
    "python@sha256:$image" sh -ec '
      umask 077
      mkdir private
      cd private
      tar -xf - --no-same-owner
      python3.13 -IBS recipe/package_runtime.py inputs runtime >&2
      tar --format=ustar --blocking-factor=1 -cf result.tar runtime
      cat result.tar
    ' < "$work/input.tar" | python3 -IB "$here/package_transfer.py" extract "$work/$build"
done

# Test the original stager against disposable trees and simulated mounts.
# Only the verifier is newer. All package and recipe bytes come from the archive.
(umask 022; python3 -IB -m unittest discover -s "$recipe" -p test_stage_image.py)
cp "$here/release_kit.py" "$recipe/release_kit.py"
python3 -IB "$recipe/release_kit.py" request-review "$work/first/runtime" "$work/second/runtime" \
  "$revision" "$image" > "$work/request.json"
(cd "$work" && printf '%s  request.json\n' "$request" | sha256sum -c -)
cmp "$record" "$work/request.json"

python3 -IB - "$work/request.json" "$request" <<'PY'
import json, os, sys
from pathlib import Path

body = json.loads(Path(sys.argv[1]).read_bytes())
summary = """### OpenShell workspace package reproduction

Two isolated Linux amd64 assemblies matched the recorded request. Staging tests used simulated mounts.
This checks reproducibility only. Verify the main build attestation, launcher review and boot evidence separately.

| Input or result | Digest |
| --- | --- |
"""
for name, value in (
    ("Source revision", body["sourceRevision"]),
    ("Packaging image", body["packagingImageSHA256"]),
    ("Gateway archive", body["gatewayArchiveSHA256"]),
    ("Runtime payload", body["manifest"]["payloadSHA256"]),
    ("Entry", body["manifest"]["entrySHA256"]),
    ("Manifest", body["manifestSHA256"]),
    ("Workspace record", sys.argv[2]),
):
    summary += f"| {name} | `{value}` |\n"
print(summary)
if target := os.getenv("GITHUB_STEP_SUMMARY"):
    with open(target, "a", encoding="utf-8") as output:
        output.write(summary)
PY
