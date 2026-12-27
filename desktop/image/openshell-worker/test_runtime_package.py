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
import package_transfer
import runtime_entry


class Payload(unittest.TestCase):
    def test_entry_uses_only_pinned_runtime_and_base_launcher(self):
        self.invoke_entry("initialize")

    def test_entry_requires_disabled_bytecode(self):
        self.invoke_entry("write-bytecode")

    def test_offline_operations_require_qualified_entry(self):
        for mode in ("initialize-mismatch", "recover-mismatch", "initialize-unset", "recover-unset", "recover"):
            with self.subTest(mode=mode):
                self.invoke_entry(mode)

    @unittest.skipUnless(sys.platform == "linux", "Linux descriptor paths")
    def test_serving_entry_pin_and_descriptor(self):
        for mode in ("match", "swap", "mismatch", "unset", "ordinary-path"):
            with self.subTest(mode=mode):
                self.invoke_entry(mode)

    def invoke_entry(self, mode):
        base = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        runtime = base / "runtime"
        runtime.mkdir()
        runtime.chmod(0o755)
        shutil.copyfile(Path(runtime_entry.__file__), runtime / "entry.py")
        pin = hashlib.sha256((runtime / "entry.py").read_bytes()).hexdigest()
        if mode.endswith(("mismatch", "unset")):
            pin = None if mode.endswith("unset") else "0" * 64
        (base / "worker.py").write_text(
            f"QUALIFIED_SHA256 = {pin!r}\nidentity = 'trusted base'\n"
            "def require(ok):\n"
            "    if not ok: raise ValueError('rejected')\n"
        )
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
import errno, fcntl, os, runpy, sys
from pathlib import Path
from types import SimpleNamespace
root = Path(sys.argv[1])
mode = sys.argv[3]
path = str(root / "entry.py")
fd = None
if mode != "ordinary-path":
    with open(path, "rb") as stream:
        fd = fcntl.fcntl(stream, fcntl.F_DUPFD, 32)
    path = f"/proc/self/fd/{fd}"
command = ["--bootstrap-fd"]
if mode.startswith(("initialize", "recover", "write-bytecode")):
    command = ["initialize"]
    if mode.startswith("recover"):
        command.append("--recover")
entry = runpy.run_path(path if sys.platform == "linux" else str(root / "entry.py"))
start, digest = entry["start"], entry["digest"]
def mapped(p):
    if p == "/usr/lib/openshell-worker/runtime":
        return root
    if sys.platform != "linux" and str(p).startswith("/proc/self/fd/") and str(p) != path:
        return root
    return Path(p)

class Swap:
    def find_spec(self, fullname, *args):
        if fullname == "worker_runtime":
            root.rename(root.with_name("retired"))
            root.mkdir()
            (root / "worker_runtime.py").write_text("raise RuntimeError('unverified replacement')")
        return None

if mode == "swap":
    sys.meta_path.insert(0, Swap())
start.__globals__.update(
    Path=mapped,
    sys=SimpleNamespace(argv=[path, *command], flags=sys.flags, path=sys.path,
                        modules=sys.modules, version_info=(3, 13), exit=sys.exit),
    digest=lambda path, owner, **kwargs: digest(path, os.getuid(), **kwargs),
)
start(sys.argv[2])
if fd is not None:
    try:
        os.fstat(fd)
    except OSError as err:
        if err.errno != errno.EBADF:
            raise
    else:
        raise AssertionError("entry descriptor leaked")
"""
        flags = "-IS" if mode == "write-bytecode" else "-IBS"
        result = subprocess.run([sys.executable, flags, "-c", run, runtime, runtime_entry.digest(runtime, os.getuid()), mode],
                                capture_output=True, text=True, timeout=10)
        if mode in ("initialize", "recover", "match", "swap"):
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "trusted base pinned runtime")
            if mode == "swap":
                self.assertTrue((base / "retired").is_dir())
        else:
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("refused startup", result.stderr)
            self.assertEqual(result.stdout, "")
        self.assertFalse((runtime / "__pycache__").exists())

    def test_digest_binds_directories(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        blank = runtime_entry.digest(root, os.getuid())
        folder = root / "empty"
        folder.mkdir()
        folder.chmod(0o755)
        pinned = runtime_entry.digest(root, os.getuid())
        self.assertNotEqual(blank, pinned)
        for mode in (0o700, 0o750):
            folder.chmod(mode)
            self.assertNotEqual(runtime_entry.digest(root, os.getuid()), pinned)
        folder.chmod(0o755)
        folder.rename(root / "renamed")
        self.assertNotEqual(runtime_entry.digest(root, os.getuid()), pinned)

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


class BuildTransfer(unittest.TestCase):
    def test_bundle_includes_only_the_locked_platform_wheel(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp)
            recipe, inputs = base / "recipe", base / "inputs"
            (recipe / "qualification").mkdir(parents=True)
            (recipe / "qualification/proto.sha256").write_text("")
            inputs.mkdir()
            (inputs / "gateway.tgz").write_bytes(b"gateway")
            (inputs / "grpcio-1.86.1-arm.whl").write_bytes(b"other")
            wheel = inputs / "grpcio-1.86.1-x86.whl"
            wheel.write_bytes(b"expected")
            digest = hashlib.sha256(wheel.read_bytes()).hexdigest()
            (recipe / "runtime-requirements.txt").write_text(f"grpcio==1.86.1 --hash=sha256:{digest}\n")
            archive = base / "bundle.tar"
            with unittest.mock.patch.object(package_transfer, "GATEWAY", hashlib.sha256(b"gateway").hexdigest()):
                package_transfer.pack(recipe, inputs, archive)
                with tarfile.open(archive) as bundle:
                    self.assertEqual([n for n in bundle.getnames() if n.endswith(".whl")], ["inputs/" + wheel.name])
                wheel.unlink()
                with self.assertRaises(ValueError):
                    package_transfer.pack(recipe, inputs, base / "missing.tar")

    def test_add_locked_uses_one_snapshot_when_a_build_refreshes_the_input(self):
        with tempfile.TemporaryDirectory() as temp:
            source = Path(temp) / "wheel.whl"
            source.write_bytes(b"earlier")
            received = io.BytesIO()

            class RefreshOnCopy:
                def addfile(self, info, content):
                    source.write_bytes(b"updated")
                    received.write(content.read(info.size))

            package_transfer.add_locked(RefreshOnCopy(), [source], hashlib.sha256(b"earlier").hexdigest())
            self.assertEqual(received.getvalue(), b"earlier")

    def test_extractor_rejects_links_duplicates_and_non_runtime_members(self):
        with tempfile.TemporaryDirectory() as temp:
            for kind, name in ((tarfile.SYMTYPE, "runtime/link"), (tarfile.REGTYPE, "runtime/file"),
                               (tarfile.REGTYPE, "unexpected"), (tarfile.REGTYPE, "runtime/metadata")):
                with self.subTest(kind=kind, name=name):
                    out = Path(temp) / name.replace("/", "-")
                    out.mkdir()
                    archive = io.BytesIO()
                    with tarfile.open(fileobj=archive, mode="w") as stream:
                        directory = tarfile.TarInfo("runtime")
                        directory.type, directory.mode = tarfile.DIRTYPE, 0o755
                        stream.addfile(directory)
                        stream.addfile(tarfile.TarInfo("runtime/file"))
                        item = tarfile.TarInfo(name)
                        item.type = kind
                        if name == "runtime/metadata":
                            item.pax_headers = {"comment": "note" * 1024}
                        stream.addfile(item)
                    result = subprocess.run([sys.executable, "-IB", Path(__file__).with_name("package_transfer.py"),
                                             "extract", out], input=archive.getvalue(), capture_output=True, timeout=10)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(b"unexpected runtime archive member", result.stderr)
                    self.assertTrue((out / "runtime/file").is_file())
