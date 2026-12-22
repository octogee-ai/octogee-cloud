#!/bin/bash
# Apply to a clean, trusted, separately mounted Debian 13 GCE root filesystem.
# This prepares a non-serving candidate. Never publish it as a worker image.
set -euo pipefail
[[ $# -eq 1 && $EUID -eq 0 ]] || { echo "Expected a root-owned offline image mount." >&2; exit 1; }
umask 022
exec /usr/bin/python3 -IBS -- "$(dirname -- "$0")/stage_image.py" "$1"
