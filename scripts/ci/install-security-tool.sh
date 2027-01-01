#!/usr/bin/env bash
set -euo pipefail

tool="${1:?tool name required}"
case "$tool" in
  trivy)
    repo=aquasecurity/trivy
    version=v0.77.0
    asset=trivy_0.77.0_Linux-64bit.tar.gz
    checksum=c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6
    ;;
  osv-scanner)
    repo=google/osv-scanner
    version=v2.8.1
    asset=osv-scanner_linux_amd64
    checksum=57f5f728d1d2e5fe74c38e9e900d3ce707316b206360cfc3a798eb997d183b1f
    ;;
  zizmor)
    repo=zizmorcore/zizmor
    version=v1.33.1
    asset=zizmor-x86_64-unknown-linux-gnu.tar.gz
    checksum=3e6a301c7a820a2501915f5a9de8c0486da82bdec7965f068477538a98743d43
    ;;
  *) echo "Unknown security tool: $tool" >&2; exit 2 ;;
esac

destination="${2:?destination directory required}"
mkdir -p "$destination"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
curl -fsSL --retry 4 --retry-all-errors "https://github.com/$repo/releases/download/$version/$asset" -o "$scratch/$asset"
printf '%s  %s\n' "$checksum" "$scratch/$asset" | sha256sum -c -
case "$asset" in
  *.tar.gz)
    tar -xzf "$scratch/$asset" -C "$scratch"
    binary="$(find "$scratch" -type f -name "$tool" -print)"
    [[ -f "$binary" ]] || { echo "Expected one $tool binary in $asset" >&2; exit 1; }
    ;;
  *) binary="$scratch/$asset" ;;
esac
install -m 0755 "$binary" "$destination/$tool"
