#!/usr/bin/env bash
set -euo pipefail
BUCKET="${PACKAGE_BUCKET:-gs://octogee-openclaw-fork}"

PIDS=()
CHECKSUMS=()

fetch_pair() {
  local object=$1 dest=$2 sha256=$3
  if [[ -z "$object" ]]; then
    return 0
  fi
  gcloud storage cp "${BUCKET}/${object}" "$dest" &
  PIDS+=($!)
  if [[ -n "$sha256" ]]; then
    CHECKSUMS+=("${sha256}  ${dest}")
  fi
}

while [[ "$#" -ge 3 ]]; do
  fetch_pair "$1" "$2" "$3"
  shift 3
done

STATUS=0
for pid in "${PIDS[@]}"; do
  wait "$pid" || STATUS=$?
done
if [[ "$STATUS" != 0 ]]; then
  exit "$STATUS"
fi

if [[ "${#CHECKSUMS[@]}" -gt 0 ]]; then
  printf '%s\n' "${CHECKSUMS[@]}" | sha256sum -c -
fi
