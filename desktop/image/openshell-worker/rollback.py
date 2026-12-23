"""Claim a rollback candidate before deciding whether it may be removed."""

import ctypes
from contextlib import contextmanager
import os
import sys


# Resolve the native operation before staging can exhaust descriptors.
libc = ctypes.CDLL(None, use_errno=True)
if sys.platform == "darwin":
    rename, exclusive = libc.renameatx_np, 4  # RENAME_EXCL
else:
    rename, exclusive = libc.renameat2, 1  # RENAME_NOREPLACE


def move(base, source, destination, name):
    if rename(base, os.fsencode(source), destination, os.fsencode(name), exclusive):
        number = ctypes.get_errno()
        raise OSError(number, os.strerror(number))


@contextmanager
def workspace(base):
    scratch = ".rollback-" + os.urandom(16).hex()
    os.mkdir(scratch, 0o700, dir_fd=base)
    try:
        private = os.open(scratch, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base)
        try:
            yield private
        finally:
            os.close(private)
    finally:
        # A conflicting restoration leaves the entry for manual recovery.
        os.rmdir(scratch, dir_fd=base)


def discard(base, name, expected, remove, private=None):
    if private is None:
        with workspace(base) as fd:
            return discard(base, name, expected, remove, fd)
    # Claim the name before inspecting the candidate. Restore unrelated
    # entries without replacing a concurrent writer's new public entry.
    try:
        move(base, name, private, "entry")
    except FileNotFoundError:
        return False
    try:
        current = os.stat("entry", dir_fd=private, follow_symlinks=False)
        if os.path.samestat(current, expected):
            remove("entry", dir_fd=private)
            return True
    except BaseException:
        move(private, "entry", base, name)
        raise
    move(private, "entry", base, name)
    return False
