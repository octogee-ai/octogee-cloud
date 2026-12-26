"""Isolated package boundaries. No worker image, credentials or cloud calls."""
import os
from pathlib import Path
import tempfile
import unittest

import runtime_entry


class Payload(unittest.TestCase):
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
        owner = os.getuid()
        pinned = runtime_entry.digest(payload, owner)
        for target in (module, gateway, payload / "sitecustomize.py"):
            original = target.read_bytes() if target.exists() else None
            target.write_bytes(b"unqualified")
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
