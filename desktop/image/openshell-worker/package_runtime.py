"""Assemble an offline, unqualified runtime from a private directory of pinned inputs."""
import hashlib
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tarfile
import tempfile
import zipfile

SRC = Path(__file__).resolve().parent
QUAL = SRC / "qualification"
move_exclusive = runpy.run_path(str(SRC / "rollback.py"))["move"]
GATEWAY = "7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5"


def checked(path, expected, snapshot):
    # Validate exactly the private copy used by the extractor or compiler.
    # A replaced path or a write to the original inode cannot change it.
    shutil.copyfile(path, snapshot)
    with snapshot.open("rb") as stream:
        if hashlib.file_digest(stream, "sha256").hexdigest() != expected:
            raise ValueError(f"unexpected digest for {path.name}")
    return snapshot


def assemble(inputs, target):
    if target.exists() or target.is_symlink():
        raise FileExistsError(target)
    # Only the four locked wheels and six pinned definitions may contribute
    # files. Do not resolve any dependency or execute code in the input dir.
    with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
        scratch = Path(tmp)
        runtime = scratch / "runtime"
        runtime.mkdir()
        tools = scratch / "tools"
        for line in (SRC / "runtime-requirements.txt").read_text().splitlines():
            if not line or line.startswith("#"):
                continue
            spec, sha = line.split(" --hash=sha256:")
            name, version = spec.replace("-", "_").split("==")
            wheel, = inputs.glob(f"{name}-{version}-*.whl")
            with zipfile.ZipFile(checked(wheel, sha, scratch / f"{name}.whl")) as z:
                z.extractall(tools if name == "grpcio_tools" else runtime)
        gateway = checked(inputs / "gateway.tgz", GATEWAY, scratch / "gateway.tgz")
        with tarfile.open(gateway, "r:gz") as archive:
            member = archive.getmember("openshell-gateway")
            if not member.isfile():
                raise ValueError("missing gateway")
            with archive.extractfile(member) as source, (runtime / "openshell-gateway").open("xb") as out:
                shutil.copyfileobj(source, out)
        names = []
        for line in (QUAL / "proto.sha256").read_text().splitlines():
            sha, name = line.split()
            checked(inputs / name, sha, scratch / name)
            names.append(name)
        subprocess.run([sys.executable, "-BS", "-m", "grpc_tools.protoc", "-I.",
                        "--python_out=runtime", "--grpc_python_out=runtime", *names],
                       cwd=scratch, env={"PYTHONPATH": os.pathsep.join((tools.name, runtime.name))}, check=True)
        for module in ("worker_runtime.py", "workspace_driver.py", "workspace_runtime.py"):
            shutil.copyfile(QUAL / module, runtime / module)
        for path in runtime.rglob("*"):
            path.chmod(0o755 if path.is_dir() or path.name == "openshell-gateway" else 0o644)
        runtime.chmod(0o755)
        template = SRC / "runtime_entry.py"
        digest = runpy.run_path(str(template))["digest"](runtime, os.getuid())
        entry = runtime / "entry.py"
        entry.write_bytes(template.read_bytes() + f"\nstart('{digest}')\n".encode())
        entry.chmod(0o644)
        pin = hashlib.sha256(entry.read_bytes()).hexdigest()
        # The early check saves an unnecessary build. Only an atomic
        # no-replace rename can protect a concurrent publisher.
        parent = os.open(target.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            move_exclusive(parent, os.path.join(scratch.name, runtime.name), parent, target.name)
        finally:
            os.close(parent)
        return pin


if __name__ == "__main__":
    if (len(sys.argv) != 3 or sys.version_info[:2] != (3, 13) or os.getuid() == 0 or
            sys.platform != "linux" or os.uname().machine != "x86_64"):
        sys.exit("Run unprivileged with Linux amd64 Python 3.13 and INPUT_DIRECTORY NEW_OUTPUT_DIRECTORY.")
    print("Unqualified entry SHA-256", assemble(Path(sys.argv[1]).resolve(strict=True), Path(sys.argv[2]).absolute()))
