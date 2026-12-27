"""Temporary local files and ephemeral authorities only."""
import hashlib
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path
import tempfile
import unittest
from unittest import mock
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

import release_kit as kit
import stage_image


class Release(unittest.TestCase):
    def provenance(self):
        # A stand-in for the trusted gh executable. Validate the offline CLI
        # contract and sign only synthetic input to exercise byte binding.
        self.signer = Ed25519PrivateKey.generate()
        self.roots = self.base / "roots"
        self.roots.write_bytes(self.signer.public_key().public_bytes_raw())
        self.build = "a" * 40
        verifier = self.base / "gh"
        verifier.write_text(f"#!{sys.executable} -I\n" + """
import sys
from pathlib import Path
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
assert sys.argv[1:3] == ['attestation', 'verify']
cmd = sys.argv[4:]
def flag(name):
    return cmd[cmd.index(name)+1]
assert '--deny-self-hosted-runners' in cmd
assert flag('--repo') == 'octogee-ai/octogee-cloud'
assert flag('--source-ref') == 'refs/heads/main'
assert flag('--source-digest') == 'a'*40
assert flag('--cert-identity') == 'https://github.com/octogee-ai/octogee-cloud/.github/workflows/openshell-package.yml@refs/heads/main'
assert flag('--predicate-type') == 'https://slsa.dev/provenance/v1'
key = Ed25519PublicKey.from_public_bytes(Path(flag('--custom-trusted-root')).read_bytes())
key.verify(Path(flag('--bundle')).read_bytes(), Path(sys.argv[3]).read_bytes())
if '--format=json' in cmd:
    import json
    cert = dict(sourceRepositoryIdentifier="1449543405", sourceRepositoryOwnerIdentifier="268220204",
                buildTrigger="push", buildSignerDigest=flag('--source-digest'))
    override = Path(__file__).with_name("claims")
    if override.is_file():
        cert.update(json.loads(override.read_text()))
    print(json.dumps([dict(verificationResult=dict(signature=dict(certificate=cert)))]))
""")
        verifier.chmod(0o700)
        self.enterContext(mock.patch.dict(os.environ, PATH=str(self.base) + os.pathsep + os.environ["PATH"]))
        return self.signer, (self.build, self.roots)

    def setUp(self):
        self.base = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.inputs = dict(project="example-test", worker="alpha", realm="test-alpha",
                           stateUUID="34c35dbf-cab4-47be-8812-c94c15067dd3", stateDiskID="1001",
                           address="10.128.1.2", sentinelName="inventory-marker",
                           sentinelId="provider-id", generation=1)
        self.out = self.base / "one"

    def package_pair(self):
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
        return other, seal

    def test_compare_binds_entry_payload_and_source(self):
        other, seal = self.package_pair()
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

    def test_review_requires_build_provenance_for_this_candidate(self):
        other, seal = self.package_pair()
        source, toolchain = "1" * 40, "2" * 64

        # Exercise the command against an unpinned fixture even after the
        # repository launcher moves to a separately reviewed release pin.
        recipe = self.base / "review"
        shutil.copytree(kit.HERE, recipe)
        launcher = recipe / "worker.py"
        launcher.write_bytes(b"def require(ok):\n    if not ok: raise ValueError()\nQUALIFIED_SHA256 = None\n")
        original = launcher.read_bytes()

        def invoke(*args, accept=True):
            result = subprocess.run([sys.executable, "-IB", recipe / "release_kit.py", *args], timeout=10, capture_output=True)
            if accept:
                self.assertEqual(result.returncode, 0, result.stderr)
            else:
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, b"")
            return result.stdout

        request = invoke("request-review", self.out, other, source, toolchain)
        self.assertEqual(request, invoke("request-review", other, self.out, source, toolchain))
        body = json.loads(request)
        self.assertEqual(body["scope"], "octogee/openshell/test/workspace-entry-review/v1")
        self.assertEqual(body["manifestSHA256"], hashlib.sha256(invoke("compare", self.out, other)).hexdigest())
        self.assertEqual(body["manifest"]["entrySHA256"], hashlib.sha256((other / "entry.py").read_bytes()).hexdigest())
        invoke("request-review", self.out, self.out, source, toolchain, accept=False)
        invoke("request-review", self.out, other, "main", toolchain, accept=False)

        signer, evidence = self.provenance()
        signature = self.base / "approval.sig"
        verify = ("verify-review", other, source, toolchain, *evidence, signature)
        invoke(*verify, accept=False)
        signature.write_bytes(signer.sign(request))
        invoke(*verify)
        claims = self.base / "claims"
        for field, bad in (("sourceRepositoryIdentifier", "9999"), ("sourceRepositoryOwnerIdentifier", "8888"),
                           ("buildTrigger", "pull_request"), ("buildSignerDigest", "f" * 40)):
            claims.write_text(json.dumps({field:bad}))
            with self.subTest(field=field):
                invoke(*verify, accept=False)
        claims.unlink()
        invoke("verify-review", other, source, toolchain, "b"*40, self.roots, signature, accept=False)
        invoke("verify-review", other, source, toolchain, "main", self.roots, signature, accept=False)
        invoke("verify-review", other, source, toolchain, self.build, signature, signature, accept=False)
        propose = ("propose-pin", self.out, other, source, toolchain, *evidence, signature)
        proposal = json.loads(invoke(*propose))
        self.assertEqual(proposal["cloudBuildSHA"], self.build)
        self.assertEqual(proposal["requestSHA256"], hashlib.sha256(request).hexdigest())
        self.assertEqual(launcher.read_bytes(), original)
        before, after = proposal["change"].splitlines()
        self.assertEqual(before, "-QUALIFIED_SHA256 = None")
        self.assertEqual(after, f'+QUALIFIED_SHA256 = "{body["manifest"]["entrySHA256"]}"')
        launcher.write_bytes(original.replace(before[1:].encode(), after[1:].encode()))
        final = invoke("compare", self.out, other)
        self.assertEqual(proposal["proposedManifest"], json.loads(final))
        self.assertEqual(proposal["proposedManifestSHA256"], hashlib.sha256(final).hexdigest())
        signature.write_bytes(signer.sign(invoke("request-review", self.out, other, source, toolchain)))
        invoke(*propose, accept=False)
        launcher.write_bytes(original + b"QUALIFIED_SHA256 = None\n")
        signature.write_bytes(signer.sign(invoke("request-review", self.out, other, source, toolchain)))
        invoke(*propose, accept=False)
        launcher.write_bytes(original)
        signature.write_bytes(signer.sign(request))
        invoke("verify-review", other, "3"*40, toolchain, *evidence, signature, accept=False)
        invoke("verify-review", other, source, "4"*64, *evidence, signature, accept=False)
        signature.write_bytes(Ed25519PrivateKey.generate().sign(request))
        invoke(*verify, accept=False)
        invoke(*propose, accept=False)
        signature.write_bytes(signer.sign(invoke("compare", self.out, other)))
        invoke(*verify, accept=False)
        signature.write_bytes(signer.sign(request))
        (other / "openshell-gateway").write_bytes(b"different runtime")
        seal(other)
        invoke(*verify, accept=False)
        invoke(*propose, accept=False)
        self.assertEqual(launcher.read_bytes(), original)

    def test_staged_release_requires_both_reviews_and_exact_installed_outputs(self):
        other, seal = self.package_pair()
        recipe = self.base / "recipe"
        shutil.copytree(kit.HERE, recipe)
        self.enterContext(mock.patch.object(kit, "HERE", recipe))
        # Use a synthetic launcher. The staged code must never be executed.
        launcher = recipe / "worker.py"
        launcher.write_bytes(b'raise RuntimeError()\r\nQUALIFIED_SHA256 = None\r\n')
        candidate = kit.compare(self.out, other)
        source, toolchain = "1" * 40, "2" * 64
        signer, evidence = self.provenance()
        signature = self.base / "approval.sig"
        signature.write_bytes(signer.sign(kit.review_request(candidate, source, toolchain)))

        root = self.base / "image"
        units = root / stage_image.UNITS
        install = root / stage_image.WORKER
        wants = root / stage_image.WANTS
        wants.mkdir(parents=True)
        install.mkdir(parents=True)
        for path in (root, *root.rglob("*")):
            path.chmod(0o755)
        for name in stage_image.MASKS:
            (units / name).symlink_to("/dev/null")
        (wants / "openshell-worker.service").symlink_to("../openshell-worker.service")
        for folder, names in stage_image.FILES.items():
            for name in names:
                shutil.copyfile(recipe / name, root / folder / name)
                (root / folder / name).chmod(0o644)
        runtime = install / "runtime"
        shutil.copytree(other, runtime)

        def verify(pin):
            return kit.verify_staged(root, pin, source, toolchain, *evidence, signature)

        def final_digest():
            return hashlib.sha256(kit.encode(kit.material(self.out))).hexdigest()

        with self.assertRaises(ValueError):
            verify(final_digest())
        proposal = kit.propose_pin(candidate, source, toolchain, *evidence, signature)
        pinned = f'raise RuntimeError()\r\nQUALIFIED_SHA256 = "{candidate["entrySHA256"]}"\r\n'.encode()
        self.assertEqual(proposal["change"].count("\r\n"), 2)
        deployed = install / "worker.py"
        for path in (launcher, deployed):
            path.write_bytes(pinned)
        digest = final_digest()
        self.assertEqual(proposal["proposedManifestSHA256"], digest)
        # systemd must resolve both numeric IDs before it can run Python.
        identity = "openshell-worker:x:59243:59243:OpenShell worker:/nonexistent:/usr/sbin/nologin\n"
        records = {
            "passwd": identity,
            "group": "openshell-worker:x:59243:\n",
            "shadow": "openshell-worker:!*:20800::::::\n",
        }
        for name, line in records.items():
            account = root / "etc" / name
            account.write_text(line)
            account.chmod(0o640 if name == "shadow" else 0o644)
        verify(digest)
        for name, bad in [
            ("passwd", ""), ("group", ""), ("shadow", ""),
            ("passwd", identity.replace("/usr/sbin/nologin", "/bin/sh")),
            ("passwd", identity + "other:x:0059243:1000::/:/bin/sh\n"),
            ("passwd", identity + "other:x:1000:59243::/:/bin/sh\n"),
            ("passwd", "other:x:1000:1000::/:/bin/sh\r" + identity),
            ("passwd", identity.replace("\n", "\r\n")),
            ("passwd", identity + "other:x:+59243:1000::/:/bin/sh\n"),
            ("passwd", identity + "other:x:1000: 59243::/:/bin/sh\n"),
            ("passwd", identity + "other:x:4295026539:1000::/:/bin/sh\n"),
            ("passwd", identity + "other:x:1000:4294967295::/:/bin/sh\n"),
            ("group", records["group"] + "extra:x:4295026539:\n"),
            ("group", records["group"] + "extra:x:1000:openshell-worker\n"),
            ("group", records["group"] + "extra:x:1000:other, openshell-worker\n"),
            ("group", records["group"] + "extra:x:+59243:\n"),
            ("group", records["group"] + "extra:x: 59243:\n"),
            ("group", "openshell-worker:x:59243:other\n"),
            ("shadow", "openshell-worker::20800::::::\n"),
            ("shadow", "openshell-worker:!*:invalid::::::\n"),
            ("shadow", "openshell-worker:!*:20800:::invalid:::\n"),
            ("shadow", "openshell-worker:!*:20800:::::9223372036854775808:\n"),
            ("shadow", "openshell-worker:!*:20800::::::invalid\n"),
        ]:
            account = root / "etc" / name
            account.write_text(bad)
            with self.subTest(account=name, case=bad), self.assertRaises(ValueError):
                verify(digest)
            account.write_text(records[name])
        if os.geteuid() == 0:
            protected = root / "etc/shadow"
            saved = protected.stat().st_gid
            os.chown(protected, -1, 59243)
            with self.subTest(case="worker-readable shadow"), self.assertRaises(ValueError):
                verify(digest)
            os.chown(protected, -1, saved)
        verify(digest)
        moved = install.with_name("retired")
        install.rename(moved)
        install.symlink_to(moved, target_is_directory=True)
        with self.assertRaises(OSError):
            verify(digest)
        install.unlink()
        moved.rename(install)
        deployed.chmod(0o600)
        with self.assertRaises(ValueError):
            verify(digest)
        deployed.chmod(0o644)
        with self.assertRaises(ValueError):
            verify("0" * 64)
        # A second recipe change, even with a matching final digest, is
        # outside the approval of the original candidate.
        for path in (launcher, deployed):
            path.write_bytes(pinned + b"# unrelated change\n")
        with self.assertRaises(ValueError):
            verify(final_digest())
        for path in (launcher, deployed):
            path.write_bytes(pinned)
        for path in (deployed, install / "rollback.py", units / "openshell-worker.service"):
            before = path.read_bytes()
            path.write_bytes(b"altered")
            with self.subTest(path=path), self.assertRaises(ValueError):
                verify(digest)
            path.write_bytes(before)
        mask = units / "ssh.service"
        mask.unlink()
        mask.symlink_to("../elsewhere")
        with self.assertRaises(ValueError):
            verify(digest)
        mask.unlink()
        mask.symlink_to("/dev/null")
        verify(digest)
        (runtime / "openshell-gateway").write_bytes(b"other")
        seal(runtime)
        with self.assertRaises(ValueError):
            verify(digest)

    def test_signature_replaced_by_symlink_at_open(self):
        other, _ = self.package_pair()
        source, toolchain = "1" * 40, "2" * 64
        signer, evidence = self.provenance()
        request = kit.review_request(kit.compare(self.out, other), source, toolchain)
        good = self.base / "review.sig"
        good.write_bytes(signer.sign(request))
        signature = self.base / "candidate.sig"
        signature.write_bytes(bytes(64))
        # Schedule the replacement immediately before the file opens. Use
        # a child interpreter so the audit hook cannot affect other tests.
        run = """
import os, runpy, sys
from pathlib import Path
sys.argv = sys.argv[1:]
path = Path(sys.argv[-1])
def replace(event, args):
    if event == "open" and args[0] == str(path) and not path.is_symlink():
        path.unlink()
        path.symlink_to(path.with_name("review.sig"))
sys.addaudithook(replace)
runpy.run_path(sys.argv[0], run_name="__main__")
"""
        result = subprocess.run([sys.executable, "-IB", "-c", run, kit.__file__, "verify-review",
                                 other, source, toolchain, *evidence, signature], timeout=10, capture_output=True)
        self.assertTrue(signature.is_symlink())
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn(b"Offline candidate rejected", result.stderr)
        self.assertEqual(result.stdout, b"")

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
