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


class RestoreConflict(FileExistsError):
    """The public name was reused. The retained entry needs recovery."""


@contextmanager
def workspace(base):
    scratch = ".rollback-" + os.urandom(16).hex()
    # Both callers are single-threaded bootstrap tools. Set the mode at
    # creation so no path-based chmod is needed, even on older Linux.
    previous = os.umask(0o077)
    try:
        os.mkdir(scratch, 0o700, dir_fd=base)
    finally:
        os.umask(previous)
    cleanup = True

    def finish(check=None):
        nonlocal cleanup
        if not os.path.samestat(os.fstat(private), os.stat(scratch, dir_fd=base, follow_symlinks=False)):
            raise RuntimeError("rollback directory changed")
        if check is not None:
            check()
        os.rmdir(scratch, dir_fd=base)
        cleanup = False

    try:
        private = os.open(scratch, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base)
    except BaseException:
        os.rmdir(scratch, dir_fd=base)
        raise
    try:
        info = os.fstat(private)
        if info.st_uid != os.geteuid() or info.st_mode & 0o777 != 0o700:
            raise PermissionError("rollback directory is not private")
        yield private, finish
    except RestoreConflict as conflict:
        # Retain the claimed entry and report its path relative to base.
        # Removing the nonempty directory would mask the rename error.
        cleanup = False
        conflict.filename = os.path.join(scratch, conflict.filename)
        raise
    finally:
        try:
            if cleanup:
                finish()
        finally:
            os.close(private)


def discard(base, name, expected, remove, private=None, entry="entry"):
    if private is None:
        with workspace(base) as (fd, _):
            return discard(base, name, expected, remove, fd, entry)

    def matches(directory, candidate):
        current = os.stat(candidate, dir_fd=directory, follow_symlinks=False)
        return expected(current) if callable(expected) else os.path.samestat(current, expected)

    def restore():
        try:
            move(private, entry, base, name)
        except FileExistsError as error:
            raise RestoreConflict(error.errno, f"cannot restore {name!r}, recover retained entry", entry) from error

    # Skip known replacements. Check again after claiming because a writer
    # may replace the public entry between the first stat and the move.
    try:
        if not matches(base, name):
            return False
        move(base, name, private, entry)
    except FileNotFoundError:
        return False
    try:
        if matches(private, entry):
            remove(entry, dir_fd=private)
            return True
    except BaseException:
        restore()
        raise
    restore()
    return False
