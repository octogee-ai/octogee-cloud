"""Isolated package boundaries. No worker image, credentials or cloud calls."""
import hashlib
import io
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
import unittest.mock
import zipfile

import package_runtime
import runtime_entry


class Payload(unittest.TestCase):
    def test_entry_uses_only_pinned_runtime_and_base_launcher(self):
        base = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        runtime = base / "runtime"
        runtime.mkdir()
        runtime.chmod(0o755)
        shutil.copyfile(Path(runtime_entry.__file__), runtime / "entry.py")
        (base / "worker.py").write_text("identity = 'trusted base'")
        (runtime / "worker.py").write_text("raise RuntimeError('shadow launcher')")
        for name in ("worker_runtime.py", "workspace_runtime.py"):
            (base / name).write_text("raise RuntimeError('unverified sibling')")
        (runtime / "workspace_runtime.py").write_text("identity = 'pinned runtime'")
        (runtime / "worker_runtime.py").write_text(
            "import worker, workspace_runtime\n"
            "def main():\n"
            "    print(worker.identity, workspace_runtime.identity)\n"
        )
        for module in runtime.iterdir():
            module.chmod(0o644)
        # Map the fixed install path and root UID to this unprivileged test
        # directory. Use a fresh isolated interpreter with no cached modules.
        run = """
import os, runpy, sys
from pathlib import Path
from types import SimpleNamespace
root = Path(sys.argv[1])
entry = runpy.run_path(str(root / "entry.py"))
start, digest = entry["start"], entry["digest"]
start.__globals__.update(
    Path=lambda p: root if p == "/usr/lib/openshell-worker/runtime" else Path(p),
    sys=SimpleNamespace(argv=["entry.py", "initialize"], flags=sys.flags, path=sys.path,
                        modules=sys.modules, version_info=(3, 13), exit=sys.exit),
    digest=lambda path, owner: digest(path, os.getuid()),
)
start(sys.argv[2])
"""
        result = subprocess.run([sys.executable, "-IBS", "-c", run, runtime, runtime_entry.digest(runtime, os.getuid())],
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), "trusted base pinned runtime")

    def test_concurrent_destination_is_never_replaced(self):
        self.assemble_fixture(race=True)

    def test_package_uses_only_verified_bytes_when_inputs_change(self):
        self.assemble_fixture(race=False)

    def assemble_fixture(self, *, race):
        # Use a tiny compiler wheel to exercise all three input types on
        # any developer host without downloading platform binaries.
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        shutil.copyfile(Path(runtime_entry.__file__), root / "runtime_entry.py")
        wheel = root / "grpcio_tools-1-fixture.whl"
        with zipfile.ZipFile(wheel, "w") as z:
            z.writestr("grpc_tools/__init__.py", "")
            z.writestr("grpc_tools/protoc.py", "import shutil; shutil.copyfile('data.proto', 'runtime/data.py')")
        archive = root / "gateway.tgz"
        with tarfile.open(archive, "w:gz") as tar:
            entry = tarfile.TarInfo("openshell-gateway")
            entry.size = 7
            tar.addfile(entry, io.BytesIO(b"gateway"))
        proto = root / "data.proto"
        proto.write_bytes(b"original")
        for module in ("worker_runtime.py", "workspace_driver.py", "workspace_runtime.py"):
            (root / module).touch()
        hashes = {hashlib.sha256(p.read_bytes()).hexdigest(): p for p in (wheel, archive, proto)}
        compiler_sha, gateway_sha, proto_sha = hashes
        (root / "runtime-requirements.txt").write_text(f"grpcio-tools==1 --hash=sha256:{compiler_sha}\n")
        (root / "proto.sha256").write_text(f"{proto_sha}  data.proto\n")
        original = hashlib.file_digest

        def swap(stream, algorithm):
            value = original(stream, algorithm)
            if value.hexdigest() not in hashes:
                return value
            changed = root / "replacement"
            changed.write_bytes(b"replaced")
            changed.replace(hashes.pop(value.hexdigest()))
            return value

        # The private build directory need not be a safe PYTHONPATH entry.
        output = root / "build:private" / "payload"
        output.parent.mkdir()
        with unittest.mock.patch.multiple(package_runtime, SRC=root, QUAL=root, GATEWAY=gateway_sha), \
                unittest.mock.patch.object(hashlib, "file_digest", side_effect=swap):
            if race:
                # A competing publisher wins after the last absence check.
                # Exercise the real filesystem operation on an empty target.
                exists = Path.exists
                created = []

                def compete(path):
                    present = exists(path)
                    if path == output and not present:
                        output.mkdir(mode=0o700)
                        created.append(output.stat())
                    return present

                with unittest.mock.patch.object(Path, "exists", compete), self.assertRaises(FileExistsError):
                    package_runtime.assemble(root, output)
                self.assertTrue(os.path.samestat(output.stat(), created[0]))
                self.assertEqual(list(output.iterdir()), [])
                return
            package_runtime.assemble(root, output)
        self.assertFalse(hashes)
        self.assertEqual((output / "data.py").read_bytes(), b"original")
        self.assertEqual((output / "openshell-gateway").read_bytes(), b"gateway")
        self.assertFalse((output / "grpc_tools").exists())

    def test_rejects_unpinned_code_before_import(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        payload = root / "runtime"
        payload.mkdir()
        (payload / "entry.py").write_text("# verified separately by the launcher")
        gateway = payload / "openshell-gateway"
        gateway.write_text("original")
        gateway.chmod(0o755)
        lib = payload / "grpc"
        lib.mkdir()
        module = lib / "native.so"
        module.write_bytes(b"module")
        # Match the deployed modes regardless of the developer's umask.
        for folder in (payload, lib):
            folder.chmod(0o755)
        for file in (payload / "entry.py", module):
            file.chmod(0o644)
        owner = os.getuid()
        pinned = runtime_entry.digest(payload, owner)
        for target in (module, gateway, payload / "sitecustomize.py"):
            original = target.read_bytes() if target.exists() else None
            target.write_bytes(b"unqualified")
            if original is None:
                target.chmod(0o644)
            self.assertNotEqual(runtime_entry.digest(payload, owner), pinned)
            if original is None:
                target.unlink()
            else:
                target.write_bytes(original)
        self.assertEqual(runtime_entry.digest(payload, owner), pinned)
        with self.assertRaises(ValueError):
            runtime_entry.digest(payload, owner + 1)
        gateway.chmod(0o777)
        with self.assertRaises(ValueError):
            runtime_entry.digest(payload, owner)
        gateway.chmod(0o755)
        module.unlink()
        module.symlink_to(gateway)
        with self.assertRaises(ValueError):
            runtime_entry.digest(payload, owner)
        module.unlink()
        os.link(gateway, module)
        with self.assertRaises(ValueError):
            runtime_entry.digest(payload, owner)
