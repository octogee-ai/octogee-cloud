"""Private pipes for offline worker package reproduction without host mounts."""
import hashlib
import io
import os
from pathlib import Path
import stat
import sys
import tarfile


GATEWAY = "7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5"


def add_locked(stream, candidates, digest):
    for path in candidates:
        flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
        with os.fdopen(os.open(path, flags), "rb") as source:
            meta = os.fstat(source.fileno())
            if not stat.S_ISREG(meta.st_mode):
                raise ValueError("expected regular input")
            # The pinned gateway archive is under 48 MB. Snapshot once so
            # a wheel refresh cannot change bytes between hashing and copying.
            if meta.st_size > 64 << 20:
                continue
            data = source.read(meta.st_size + 1)
        if len(data) != meta.st_size or hashlib.sha256(data).hexdigest() != digest:
            continue
        info = tarfile.TarInfo("inputs/" + path.name)
        info.size = len(data)
        stream.addfile(info, io.BytesIO(data))
        return
    raise ValueError("missing or mismatched input")


def pack(recipe, inputs, archive):
    # Do not send unrelated files from the reviewer's input directory.
    with tarfile.open(archive, "x") as stream:
        stream.add(recipe, arcname="recipe")
        add_locked(stream, [inputs / "gateway.tgz"], GATEWAY)
        for line in (recipe / "qualification/proto.sha256").read_text().splitlines():
            digest, name = line.split()
            add_locked(stream, [inputs / name], digest)
        for line in (recipe / "runtime-requirements.txt").read_text().splitlines():
            if not line or line.startswith("#"):
                continue
            spec, digest = line.split(" --hash=sha256:")
            name, version = spec.replace("-", "_").split("==")
            add_locked(stream, sorted(inputs.glob(f"{name}-{version}-*.whl")), digest)


def exact(size):
    data = sys.stdin.buffer.read(size)
    if len(data) != size:
        raise ValueError("incomplete runtime archive")
    return data


def extract(dest):
    # The producer uses uncompressed USTAR with one block per record.
    # Inspect a single fixed header before accepting a member. The general
    # tar reader processes PAX and GNU extensions before yielding a member.
    remaining = 256 << 20
    if any(dest.iterdir()):
        raise ValueError("expected empty output directory")
    os.umask(0o022)
    for count in range(4097):
        header = exact(512)
        if header == bytes(512):
            if not count or exact(512) != bytes(512) or sys.stdin.buffer.read(1):
                raise ValueError("invalid runtime trailer")
            return
        if (count == 4096 or header[257:265] != tarfile.POSIX_MAGIC or
                header[156:157] not in (tarfile.REGTYPE, tarfile.DIRTYPE)):
            raise ValueError("unexpected runtime archive member")
        item = tarfile.TarInfo.frombuf(header, "utf-8", "strict")
        path = Path(item.name)
        # This release uses only short, canonical names. Reject USTAR
        # prefixes and aliases instead of normalizing them on the host.
        name = (path.as_posix() + ("/" if item.isdir() else "")).encode()
        mode = 0o755 if item.isdir() or item.name == "runtime/openshell-gateway" else 0o644
        remaining -= item.size
        output = dest / path
        if (remaining < 0 or item.size < 0 or (item.isdir() and item.size) or
                not path.is_relative_to("runtime") or ".." in path.parts or
                header[:100] != name.ljust(100, b"\0") or any(header[345:500]) or
                item.mode != mode or output.exists()):
            raise ValueError("unexpected runtime archive member")
        if item.isdir():
            output.mkdir(mode=item.mode)
            continue
        with output.open("xb") as target:
            left = item.size
            while left:
                chunk = exact(min(left, 1 << 20))
                target.write(chunk)
                left -= len(chunk)
            os.fchmod(target.fileno(), item.mode)
        if any(exact(-item.size % 512)):
            raise ValueError("invalid runtime padding")


if __name__ == "__main__":
    match sys.argv[1:]:
        case ["pack", recipe, inputs, archive]:
            pack(Path(recipe), Path(inputs), Path(archive))
        case ["extract", dest]:
            extract(Path(dest))
        case _:
            sys.exit("expected pack or extract")
