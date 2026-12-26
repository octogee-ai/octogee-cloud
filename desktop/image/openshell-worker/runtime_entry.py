"""Template for entry.py. The reviewed launcher pins this script by its own hash."""
import hashlib
import importlib.util
import os
from pathlib import Path
import stat
import sys


def digest(root, owner, *, directory_fd=None):
    """Hash names, modes and bytes in a fixed order, excluding only the pinned entry."""
    result = hashlib.sha256()

    def visit(path):
        info = os.fstat(directory_fd) if path == root and directory_fd is not None else path.lstat()
        if info.st_uid != owner or info.st_mode & 0o022:
            raise ValueError("runtime must be immutable to the service")
        directory = stat.S_ISDIR(info.st_mode)
        if not directory and (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1):
            raise ValueError("expected private runtime files")
        if not directory and path == root / "entry.py":
            return
        result.update(b"D" if directory else b"F")
        result.update(os.fsencode(path.relative_to(root)) + b"\0")
        result.update(stat.S_IMODE(info.st_mode).to_bytes(2, "big"))
        if directory:
            for child in sorted(path.iterdir()):
                visit(child)
        else:
            with path.open("rb") as stream:
                result.update(hashlib.file_digest(stream, "sha256").digest())

    visit(root)
    return result.hexdigest()


def start(expected):
    directory = None
    try:
        install = Path(__file__).resolve(strict=True).parent
        if (install != Path("/usr/lib/openshell-worker/runtime") or
                not sys.flags.isolated or not sys.flags.no_site or not sys.flags.dont_write_bytecode or
                sys.version_info[:2] != (3, 13)):
            raise ValueError("unverified runtime")
        # Keep the same immutable tree through hashing, lazy imports and both
        # gateway subprocesses even if the install directory is renamed.
        directory = os.open(install, os.O_DIRECTORY | os.O_RDONLY | os.O_NOFOLLOW)
        root = Path(f"/proc/self/fd/{directory}")
        if directory <= 2 or digest(root, 0, directory_fd=directory) != expected:
            raise ValueError("unverified runtime")
        # The launcher is the one module we need from the trusted base
        # directory. Never expose its unpinned siblings to module search.
        sys.path.extend((str(root), "/usr/lib/python3/dist-packages"))
        spec = importlib.util.spec_from_file_location("worker", install.parent / "worker.py")
        if spec is None or spec.loader is None:
            raise ImportError("missing launcher")
        worker = importlib.util.module_from_spec(spec)
        sys.modules["worker"] = worker
        spec.loader.exec_module(worker)
        # Offline initialization and recovery can change persistent state.
        # They use the same verified launcher handoff as serving.
        fd = int(Path(sys.argv[0]).name)
        worker.require(fd > 2 and sys.argv[0] == f"/proc/self/fd/{fd}")
        with os.fdopen(fd, "rb") as entry:
            worker.require(worker.QUALIFIED_SHA256)
            worker.require(os.path.samestat(os.fstat(fd), (root / "entry.py").lstat()))
            entry.seek(0)
            worker.require(hashlib.file_digest(entry, "sha256").hexdigest() == worker.QUALIFIED_SHA256)
        import worker_runtime
        worker_runtime.main()
    except Exception:
        sys.exit("OpenShell workspace runtime refused startup or stopped.")
    finally:
        if directory is not None:
            os.close(directory)
