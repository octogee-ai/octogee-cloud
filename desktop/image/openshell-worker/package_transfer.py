"""Private pipes for offline worker package reproduction without host mounts."""
import hashlib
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
            if hashlib.file_digest(source, "sha256").hexdigest() != digest:
                continue
            source.seek(0)
            info = tarfile.TarInfo("inputs/" + path.name)
            info.size = meta.st_size
            stream.addfile(info, source)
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


def extract(dest):
    # Cumulative limits cover the 0.1.12 binary and locked Python modules.
    # No links, devices, metadata overrides or paths outside runtime/.
    remaining = 256 << 20
    if any(dest.iterdir()):
        raise ValueError("expected empty output directory")
    os.umask(0o022)
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as stream:
        for count, item in enumerate(stream, 1):
            path = Path(item.name)
            remaining -= item.size
            if (count > 4096 or remaining < 0 or item.size < 0 or
                    not path.is_relative_to("runtime") or ".." in path.parts or
                    not (item.isdir() or item.isreg()) or item.issparse() or
                    item.mode not in (0o644, 0o755) or (dest / path).exists()):
                raise ValueError("unexpected runtime archive member")
            stream.extract(item, path=dest, filter="data")


if __name__ == "__main__":
    match sys.argv[1:]:
        case ["pack", recipe, inputs, archive]:
            pack(Path(recipe), Path(inputs), Path(archive))
        case ["extract", dest]:
            extract(Path(dest))
        case _:
            sys.exit("expected pack or extract")
