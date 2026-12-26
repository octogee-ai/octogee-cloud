"""Temporary local files and ephemeral authorities only."""
import hashlib
import json
import os
import shutil
from pathlib import Path
import tempfile
import unittest
from cryptography.exceptions import InvalidSignature

import release_kit as kit


class Release(unittest.TestCase):
    def setUp(self):
        self.base = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.inputs = dict(project="example-test", worker="alpha", realm="test-alpha",
                           stateUUID="34c35dbf-cab4-47be-8812-c94c15067dd3", stateDiskID="1001",
                           address="10.128.1.2", sentinelName="inventory-marker",
                           sentinelId="provider-id", generation=1)
        self.out = self.base / "one"

    def test_compare_binds_entry_payload_and_source(self):
        self.out.mkdir(mode=0o755)
        for name in ("worker_runtime.py", "workspace_runtime.py", "workspace_driver.py"):
            shutil.copyfile(kit.HERE / "qualification" / name, self.out / name)
            (self.out / name).chmod(0o644)
        binary = self.out / "openshell-gateway"
        binary.write_bytes(b"fixture")
        binary.chmod(0o755)

        def seal(folder):
            digest = kit.runtime_entry.digest(folder, os.getuid())
            path = folder / "entry.py"
            path.write_bytes((kit.HERE / "runtime_entry.py").read_bytes() + f"\nstart('{digest}')\n".encode())
            path.chmod(0o644)

        seal(self.out)
        other = self.base / "second"
        shutil.copytree(self.out, other)
        pin = hashlib.sha256(kit.encode(kit.compare(self.out, other))).hexdigest()
        kit.verify_release(other, pin)
        with self.assertRaises(ValueError):
            kit.compare(self.out, self.out)
        (other / "entry.py").write_bytes(b"altered")
        with self.assertRaises(ValueError):
            kit.compare(self.out, other)
        (other / "openshell-gateway").write_bytes(b"changed")
        seal(other)
        with self.assertRaises(ValueError):
            kit.verify_release(other, pin)
        with self.assertRaises(ValueError):
            kit.compare(self.out, other)
        for folder in (self.out, other):
            (folder / "worker_runtime.py").write_bytes(b"unexpected")
            seal(folder)
            with self.assertRaises(ValueError):
                kit.material(folder)

    def test_rotate_no_overwrite_or_cross_role_trust(self):
        kit.prepare(self.inputs, self.out)
        pin = kit.check(self.inputs, self.out)
        with self.assertRaises(FileExistsError):
            kit.prepare(self.inputs, self.out)
        other = self.base / "two"
        next_record = self.inputs | {"generation": 2}
        kit.prepare(next_record, other)
        self.assertNotEqual(pin, kit.check(next_record, other))
        with self.assertRaises(ValueError):
            kit.check(next_record, self.out)
        for name in ("admin/tls.key", "admin/tls.crt", "admin/ca.crt", "admin/admin-ca.crt",
                     "bootstrap.json", "route.json"):
            path = self.out / name
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            original = path.read_bytes()
            path.write_bytes((other / name).read_bytes())
            with self.subTest(name=name), self.assertRaises((ValueError, InvalidSignature)):
                kit.check(self.inputs, self.out)
            path.write_bytes(original)
        route = json.loads((self.out / "route.json").read_text())
        self.assertEqual(route["routeAuth"]["alpha"]["adminSHA256"], pin)
        self.assertNotIn("PRIVATE", str(route))

    def test_refuse_rebinding_and_unsafe_material(self):
        kit.prepare(self.inputs, self.out)
        for changes in ({"project":"example-prod"}, {"stateDiskID":"1002"}, {"realm":"another"},
                        {"address":"10.128.2.3"}, {"sentinelId":"other"}):
            with self.assertRaises(ValueError):
                kit.check(self.inputs | changes, self.out)
        for changes in ({"project":"example-prod"}, {"stateDiskID":"010"}, {"generation": True},
                        {"address":"10.128.15.254"}, {"sentinelName":"default"}, {"extra":"field"}):
            with self.assertRaises(ValueError):
                kit.prepare(self.inputs | changes, self.base / "bad")
            self.assertFalse((self.base / "bad").exists())
        key = self.out / "admin/tls.key"
        key.chmod(0o640)
        with self.assertRaises(ValueError):
            kit.check(self.inputs, self.out)
        key.rename(self.base / "key")
        key.symlink_to(self.base / "key")
        with self.assertRaises(ValueError):
            kit.check(self.inputs, self.out)
