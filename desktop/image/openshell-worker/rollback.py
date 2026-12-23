"""Claim a rollback candidate before deciding whether it may be removed."""

import os
import sys


def move(base, source, destination, name):
    # Python's os.rename replaces existing targets. Even a competing
    # binder must never overwrite an existing identity. Use the native
    # exclusive rename on Debian and on Darwin for offline tests.
    import ctypes

    libc = ctypes.CDLL(None, use_errno=True)
    if sys.platform == "darwin":
        rename, exclusive = libc.renameatx_np, 4  # RENAME_EXCL
    else:
        rename, exclusive = libc.renameat2, 1  # RENAME_NOREPLACE
    if rename(base, os.fsencode(source), destination, os.fsencode(name), exclusive):
        number = ctypes.get_errno()
        raise OSError(number, os.strerror(number))


def discard(base, name, expected, remove):
    # All public names are mutable. Only inspect or remove the candidate
    # inside a private directory. Never overwrite a later public entry.
    scratch = ".rollback-" + os.urandom(16).hex()
    os.mkdir(scratch, 0o700, dir_fd=base)
    try:
        private = os.open(scratch, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base)
        try:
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
        finally:
            os.close(private)
    finally:
        # A conflicting restoration leaves the entry for manual recovery.
        os.rmdir(scratch, dir_fd=base)
