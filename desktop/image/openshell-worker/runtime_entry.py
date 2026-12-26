"""Template for entry.py. The reviewed launcher pins this script by its own hash."""
import hashlib
import os
from pathlib import Path
import stat
import sys


def digest(root, owner):
    """Hash names, modes and bytes in a fixed order, excluding only the pinned entry."""
    result = hashlib.sha256()

    def visit(path):
        info = path.lstat()
        if info.st_uid != owner or info.st_mode & 0o022:
            raise ValueError("runtime must be immutable to the service")
        if stat.S_ISDIR(info.st_mode):
            for child in sorted(path.iterdir()):
                visit(child)
        elif not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise ValueError("expected private runtime files")
        elif path != root / "entry.py":
            result.update(os.fsencode(path.relative_to(root)) + b"\0")
            result.update(stat.S_IMODE(info.st_mode).to_bytes(2, "big"))
            with path.open("rb") as stream:
                result.update(hashlib.file_digest(stream, "sha256").digest())

    visit(root)
    return result.hexdigest()


def start(expected):
    try:
        root = Path(__file__).resolve(strict=True).parent
        if (root != Path("/usr/lib/openshell-worker/runtime") or
                not sys.flags.isolated or not sys.flags.no_site or sys.version_info[:2] != (3, 13) or
                digest(root, 0) != expected):
            raise ValueError("unverified runtime")
        # Debian's cryptography package and the root-owned launcher are part
        # of the trusted base. Never import from the current or state directory.
        sys.path.extend((str(root.parent), str(root), "/usr/lib/python3/dist-packages"))
        if sys.argv[1:2] != ["initialize"]:
            import worker
            worker.require(sys.argv[0].startswith("/proc/self/fd/") and worker.QUALIFIED_SHA256)
            with open(sys.argv[0], "rb") as entry:
                worker.require(hashlib.file_digest(entry, "sha256").hexdigest() == worker.QUALIFIED_SHA256)
            os.close(int(Path(sys.argv[0]).name))
        import worker_runtime
        worker_runtime.main()
    except Exception:
        sys.exit("OpenShell workspace runtime refused startup or stopped.")
