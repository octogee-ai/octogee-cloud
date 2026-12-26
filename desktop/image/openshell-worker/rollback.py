"""Claim a rollback candidate before deciding whether it may be removed."""

import ctypes
from contextlib import contextmanager
import errno
import os
import stat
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


class RestoreError(OSError):
    """A claimed entry could not be restored."""


class RestoreConflict(RestoreError, FileExistsError):
    """The public name was reused. The retained entry needs recovery."""


def _private_dir(info):
    return info.st_uid == os.geteuid() and stat.S_ISDIR(info.st_mode) and not info.st_mode & 0o077


def _open_workspace(base, scratch, *, repair_owner):
    try:
        return os.open(scratch, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base), None
    except PermissionError:
        if not repair_owner:
            raise
        if hasattr(os, "O_PATH"):
            pinned = os.open(scratch, os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base)
            try:
                expected = os.fstat(pinned)
                if not _private_dir(expected):
                    raise PermissionError("rollback directory is not private")
                os.chmod(f"/proc/self/fd/{pinned}", 0o700)
                return os.open(scratch, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base), expected
            finally:
                os.close(pinned)
        elif os.chmod in os.supports_follow_symlinks and os.chmod in os.supports_dir_fd:
            expected = os.stat(scratch, dir_fd=base, follow_symlinks=False)
            if not _private_dir(expected):
                raise PermissionError("rollback directory is not private")
            os.chmod(scratch, 0o700, dir_fd=base, follow_symlinks=False)
            return os.open(scratch, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=base), expected
        else:
            raise


@contextmanager
def workspace(base, *, adjust_mask=True):
    scratch = ".rollback-" + os.urandom(16).hex()
    # Single-threaded bootstrap tools can set the mask at creation.
    # Threaded callers avoid mutating process umask and repair owner bits.
    previous = os.umask(0o077) if adjust_mask else None
    try:
        os.mkdir(scratch, 0o700, dir_fd=base)
    finally:
        if previous is not None:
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
        private, expected = _open_workspace(base, scratch, repair_owner=not adjust_mask)
    except BaseException:
        try:
            current = os.stat(scratch, dir_fd=base, follow_symlinks=False)
            if _private_dir(current):
                os.rmdir(scratch, dir_fd=base)
        except OSError:
            pass
        raise
    active_exc = None
    try:
        info = os.fstat(private)
        if expected is not None and not os.path.samestat(expected, info):
            cleanup = False
            raise PermissionError("rollback directory changed")
        if not _private_dir(info):
            cleanup = False
            raise PermissionError("rollback directory is not private")
        if info.st_mode & 0o777 != 0o700:
            if adjust_mask:
                raise PermissionError("rollback directory is not private")
            os.fchmod(private, 0o700)
            info = os.fstat(private)
            if info.st_uid != os.geteuid() or info.st_mode & 0o777 != 0o700:
                raise PermissionError("rollback directory is not private")
        yield private, finish
    except BaseException as exc:
        active_exc = exc
        # Annotate any RestoreError in the exception chain with its
        # scratch-relative path and keep the directory when retained.
        seen = set()
        pending = [exc]
        retained = False
        while pending:
            current = pending.pop()
            if current is None or id(current) in seen:
                continue
            seen.add(id(current))
            if isinstance(current, RestoreError):
                retained = True
                if current.filename and not current.filename.startswith(scratch + os.sep):
                    current.filename = os.path.join(scratch, current.filename)
            pending.append(current.__cause__)
            pending.append(current.__context__)
            if isinstance(current, BaseExceptionGroup):
                pending.extend(current.exceptions)
        if retained:
            cleanup = False
        raise
    finally:
        try:
            if cleanup:
                try:
                    finish()
                except OSError as error:
                    if active_exc is None or error.errno not in (errno.ENOTEMPTY, errno.EEXIST):
                        raise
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
        except OSError as error:
            failure = RestoreConflict if isinstance(error, FileExistsError) else RestoreError
            raise failure(error.errno, f"cannot restore {name!r}, recover retained entry", entry) from error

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
