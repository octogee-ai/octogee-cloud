#!/usr/bin/env python3
import hashlib
import os
import stat
import sys


def compute_base_fingerprint(root: str, iso_version: str, release_version: str, iso_sha: str, disk_gb: str) -> str:
    h = hashlib.sha256()
    for part in (iso_version, release_version, iso_sha, disk_gb):
        h.update(part.encode())
        h.update(b"\0")
    files = []
    for dirpath, _, filenames in os.walk(root):
        for name in filenames:
            full = os.path.join(dirpath, name)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            files.append((rel, full))
    for rel, full in sorted(files):
        mode = stat.S_IMODE(os.lstat(full).st_mode) & 0o111
        h.update(rel.encode())
        h.update(b"\0")
        h.update(str(mode).encode())
        h.update(b"\0")
        if os.path.islink(full):
            h.update(b"L")
            h.update(os.readlink(full).encode())
        else:
            with open(full, "rb") as f:
                h.update(f.read())
        h.update(b"\0")
    return h.hexdigest()


if __name__ == "__main__":
    if len(sys.argv) != 6:
        sys.exit("usage: base-fingerprint.py <payload-dir> <iso-version> <release-version> <iso-sha256> <disk-gb>")
    print(compute_base_fingerprint(*sys.argv[1:]))
