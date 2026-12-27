import base64
import datetime as dt
import errno
import fcntl
import http.client
import io
import json
import os
from pathlib import Path
import ssl
import tempfile
import unittest
import uuid
from unittest import mock

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

import worker


def certificate(name, issuer=None, address="10.128.0.44", key=None):
    now = dt.datetime.now(dt.timezone.utc)
    key = key or ec.generate_private_key(ec.SECP256R1())
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, name)])
    signer, signing_key = (issuer[0].subject, issuer[1]) if issuer else (subject, key)
    builder = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(signer)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - dt.timedelta(minutes=1))
        .not_valid_after(now + dt.timedelta(days=2))
        .add_extension(x509.BasicConstraints(ca=not issuer, path_length=None), True)
    )
    if issuer:
        builder = builder.add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), False)
        builder = builder.add_extension(
            x509.SubjectAlternativeName([x509.IPAddress(worker.ip_address(address))]), False
        )
    return builder.sign(signing_key, hashes.SHA256()), key


def pem(cert):
    return cert.public_bytes(serialization.Encoding.PEM).decode()


class Worker(unittest.TestCase):
    def setUp(self):
        self.disk = str(uuid.uuid4())
        self.resource = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
        self.metadata = {
            "project/project-id": "example-test",
            "project/numeric-project-id": "123456789",
            "instance/zone": "projects/123456789/zones/us-central1-a",
            "instance/attributes/octogee-state-disk-id": "654321",
            "instance/name": "openshell-test-alpha",
            "instance/network-interfaces/0/ip": "10.128.0.44",
            "instance/service-accounts/default/email": "os-test-alpha@example-test.iam.gserviceaccount.com",
            "instance/attributes/octogee-worker-id": "alpha",
            "instance/attributes/octogee-worker-realm": "test-alpha",
            "instance/attributes/octogee-worker-mode": "workspace-only",
            "instance/attributes/octogee-state-device": "openshell-state",
            "instance/attributes/octogee-bootstrap-version": self.resource,
        }
        self.identity = dict(project="example-test", worker="alpha", realm="test-alpha", stateUUID=self.disk, stateDiskID="654321")
        root = certificate("fixture authority")
        server, key = certificate("fixture worker", root)
        self.bundle = dict(
            **self.identity,
            address="10.128.0.44",
            serverCA=pem(root[0]),
            controllerSHA256="ab" * 32,
            sentinelName="inventory-marker",
            sentinelId="realm-marker-a",
            clientCA=pem(certificate("clients")[0]),
            serverCert=pem(server),
            serverKey=key.private_bytes(
                serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()
            ).decode(),
        )

    def test_vm_and_bundle_bound_to_numeric_secret(self):
        vm = worker.metadata(self.metadata.__getitem__)
        reply = dict(
            name=self.resource.replace("example-test", "123456789"),
            payload=dict(data=base64.b64encode(json.dumps(self.bundle).encode()).decode()),
        )
        self.assertEqual(worker.payload(reply, vm), self.bundle)
        reply["name"] = reply["name"].replace("versions/1", "versions/2")
        with self.assertRaises(ValueError):
            worker.payload(reply, vm)
        worker.validate(vm, self.identity, self.bundle)

    def test_live_disk_identity_and_attachment(self):
        vm = worker.metadata(self.metadata.__getitem__)
        users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"]
        disk = dict(id="654321", users=users)
        source = users[0].replace("/instances/", "/disks/") + "-state"
        state = dict(boot=False, deviceName="openshell-state", source=source, mode="READ_WRITE")
        vm_info = dict(id="345", disks=[dict(boot=True), state])
        with mock.patch.object(worker, "google_get") as get, mock.patch.object(worker, "gce", return_value="345"):
            get.side_effect = [disk, vm_info]
            with mock.patch.object(worker, "gce", side_effect=[TimeoutError(), "345"]) as lookup, mock.patch.object(worker.time, "sleep"):
                worker.check_attachment(vm)
                self.assertEqual(lookup.call_args_list, [mock.call("instance/id")] * 2)
            for other in (dict(id="1", users=users), dict(id="654321", users=users * 2),
                          dict(id="654321", users=[users[0] + "-other"])):
                get.side_effect = [other]
                with self.assertRaises(ValueError):
                    worker.check_attachment(vm)
            clone = state | dict(source=source + "-clone")
            for disks in ([clone], [clone, state | dict(deviceName="extra")]):
                get.side_effect = [disk, dict(id="345", disks=disks)]
                with self.assertRaises(ValueError):
                    worker.check_attachment(vm)

    def test_offline_initializer_uses_verified_descriptor_without_metadata(self):
        runtime = Path(self.enterContext(tempfile.TemporaryDirectory())) / "entry.py"
        runtime.write_bytes(b"qualified")
        self.enterContext(mock.patch.multiple(worker, RUNTIME=runtime, UID=os.getuid()))
        self.enterContext(mock.patch.multiple(os, getgid=os.getuid, getegid=os.getuid))
        metadata = self.enterContext(mock.patch.object(worker, "metadata"))
        args = ["initialize", "--recover", "--worker", "alpha", "--sentinel-name", "inventory-marker"]
        self.enterContext(mock.patch.object(worker.sys, "argv", ["worker.py", *args]))

        def verify(program, argv, env):
            fd = int(Path(argv[2]).name)
            self.assertEqual(argv, [program, "-IBS", f"/proc/self/fd/{fd}", *args])
            self.assertTrue(os.get_inheritable(fd))
            self.assertEqual(os.pread(fd, 32, 0), b"qualified")
            self.assertEqual(env, {})

        with mock.patch.object(os, "execve", side_effect=verify) as start:
            for pin in (None, "0" * 64):
                with mock.patch.object(worker, "QUALIFIED_SHA256", pin), self.assertRaises(ValueError):
                    worker.main()
            start.assert_not_called()
            with mock.patch.object(worker, "QUALIFIED_SHA256", worker.hashlib.sha256(b"qualified").hexdigest()):
                worker.main()
            start.assert_called_once()
            metadata.assert_not_called()

    def test_runtime_descriptor_and_late_expiry(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        runtime = root / "runtime"
        runtime.write_bytes(b"original")
        vm = worker.metadata(self.metadata.__getitem__)
        self.enterContext(mock.patch.object(worker, "RUNTIME", runtime))
        digest = worker.hashlib.sha256(b"original").hexdigest()
        self.enterContext(mock.patch.object(worker, "QUALIFIED_SHA256", digest))
        self.enterContext(mock.patch.object(worker, "UID", os.getuid()))
        self.enterContext(mock.patch.object(worker, "metadata", return_value=vm))
        self.enterContext(mock.patch.object(worker, "directory", return_value=worker.ExitStack()))
        self.enterContext(mock.patch.object(worker, "state_device", return_value=55))
        self.enterContext(mock.patch.object(worker, "read_identity", return_value=self.identity))
        self.enterContext(mock.patch.object(worker, "check_uuid"))
        info = mock.Mock(st_uid=os.getuid(), st_mode=0o700)
        self.enterContext(mock.patch.object(worker, "checked_child", return_value=info))
        self.enterContext(mock.patch.object(worker, "require_no_acl"))
        self.enterContext(mock.patch.object(worker, "fetch", return_value=self.bundle))
        clock = self.enterContext(mock.patch.object(worker, "datetime", wraps=dt.datetime))
        for failure in ("", "permissions", "expiry"):
            info.st_mode = 0o700
            runtime.write_bytes(b"original")

            def rotate(*_):
                temp = root / "new"
                temp.write_bytes(b"replacement")
                temp.replace(runtime)
                if failure == "permissions":
                    info.st_mode = 0o705
                if failure == "expiry":
                    clock.now.return_value = dt.datetime.now(dt.timezone.utc) + dt.timedelta(days=400)

            def launch(fd, *_):
                self.assertEqual(os.pread(fd, 16, 0), b"original")

            calls = iter([lambda *_: None, rotate])
            with mock.patch.object(worker, "check_attachment", side_effect=lambda vm: next(calls)(vm)), \
                 mock.patch.object(worker, "launch", side_effect=launch) as start:
                if failure:
                    with self.assertRaises(ValueError):
                        worker.serve()
                    start.assert_not_called()
                else:
                    worker.serve()
                    start.assert_called_once()

    def test_metadata_mismatch(self):
        for key, bad in [
            ("project/project-id", "prod"),
            ("instance/name", "other"),
            ("instance/network-interfaces/0/ip", "10.128.16.4"),
            ("instance/attributes/octogee-worker-mode", "builder"),
            ("instance/attributes/octogee-bootstrap-version", self.resource.replace("versions/1", "versions/latest")),
            ("instance/attributes/octogee-bootstrap-version", self.resource.replace("versions/1","versions/2")),
            ("instance/attributes/octogee-bootstrap-version", self.resource.replace("alpha", "other")),
            ("instance/attributes/octogee-state-device", "boot"),
            ("instance/service-accounts/default/email", "other"),
        ]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                worker.metadata((self.metadata | {key: bad}).__getitem__)

    def test_untrusted_material(self):
        vm = worker.metadata(self.metadata.__getitem__)
        for key, value in [
            ("stateUUID", str(uuid.uuid4())),
            ("stateDiskID", "999"),
            ("realm", "other"),
            ("address", "10.128.0.43"),
            ("serverKey", "malformed"),
            ("serverKey", self.bundle["serverKey"] * 2),
            ("serverKey", self.bundle["serverKey"] + self.bundle["clientCA"]),
            ("controllerSHA256", "wrong"),
            ("sentinelName", "default"),
            ("sentinelName", "ocw-" + "a" * 15),
            ("sentinelId", ""),
            ("sentinelId", "another/realm"),
            ("clientCA", self.bundle["serverCert"]),
            ("serverCA", pem(certificate("other")[0])),
            ("startup-script", "anything"),
        ]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                worker.validate(vm, self.identity, self.bundle | {key: value})
        with self.assertRaises(ValueError):
            worker.validate(
                vm | {"address": "10.128.0.42"}, self.identity, self.bundle | {"address": "10.128.0.42"}
            )

    def test_crlf_is_still_one_certificate(self):
        ca = self.bundle["serverCA"].replace("\n", "\r\n")
        worker.certificate(ca, True)
        with self.assertRaises(ValueError):
            worker.certificate(ca + ca, True)

    def test_leaf_must_have_its_own_key(self):
        vm = worker.metadata(self.metadata.__getitem__)
        root, clients = certificate("server CA"), certificate("client CA")
        for name, ca in (("server", root), ("client", clients)):
            leaf, key = certificate("fixture worker", root, key=ca[1])
            bundle = dict(
                self.bundle,
                serverCA=pem(root[0]),
                clientCA=pem(clients[0]),
                serverCert=pem(leaf),
                serverKey=key.private_bytes(
                    serialization.Encoding.PEM,
                    serialization.PrivateFormat.PKCS8,
                    serialization.NoEncryption(),
                ).decode(),
            )
            with self.subTest(ca=name), self.assertRaises(ValueError):
                worker.validate(vm, self.identity, bundle)

    def volume(self):
        path = Path(self.enterContext(tempfile.TemporaryDirectory(prefix="worker volume ")))
        return path, self.simulate_volume(path)

    def initialize(self, path):
        worker.initialize(path, self.identity, os.getuid())

    def simulate_volume(self, path):
        # Simulate Linux mount metadata and root ownership around real files.
        from types import SimpleNamespace

        path.chmod(0o755)
        dev = path.stat().st_dev
        disk = SimpleNamespace(st_mode=worker.stat.S_IFBLK, st_rdev=dev)
        original_stat, original_fstat = os.stat, os.fstat

        def stat(item, *args, **kwargs):
            if item in (Path("/dev/disk/by-id/google-openshell-state"), Path("/dev/disk/by-uuid") / self.disk):
                return disk
            if item == ".." and kwargs.get("dir_fd") is not None:
                return SimpleNamespace(st_dev=dev + 1)
            return original_stat(item, *args, **kwargs)

        # Simulate the root-only write to the read-only marker inode on
        # hosts without Linux user xattrs or bootstrap privileges.
        attrs = {}
        def pin(fd, key, value, flags):
            ino = original_fstat(fd).st_ino
            if (ino, key) in attrs:
                raise FileExistsError()
            attrs[ino, key] = value

        self.enterContext(mock.patch.object(os, "setxattr", pin, create=True))
        def attr(fd, key):
            try:
                return attrs[original_fstat(fd).st_ino, key]
            except KeyError:
                raise OSError(errno.ENODATA, "no pin") from None
        self.enterContext(mock.patch.object(os, "getxattr", attr, create=True))
        self.enterContext(mock.patch.object(os, "XATTR_CREATE", 1, create=True))
        owners = {}
        chown = os.fchown

        def assign(fd, uid, gid):
            chown(fd, uid, gid)
            st = original_fstat(fd)
            owners[st.st_dev, st.st_ino] = uid

        def fstat(fd):
            st = original_fstat(fd)
            fields = list(st)
            fields[4] = owners.get((st.st_dev, st.st_ino), 0)
            return os.stat_result(fields)

        self.enterContext(mock.patch.object(os, "fchown", assign))
        mountpoint = str(path).replace("\\", r"\134").replace(" ", r"\040").replace("\t", r"\011").replace("\n", r"\012")
        record = f"50 25 {os.major(dev)}:{os.minor(dev)} / {mountpoint} rw,nodev,nosuid,noexec - ext4 /dev/disk rw"
        self.enterContext(mock.patch.object(os, "stat", stat))
        self.enterContext(mock.patch.object(os, "fstat", fstat))
        self.enterContext(mock.patch.object(os, "geteuid", return_value=0))
        self.enterContext(mock.patch.object(os, "listxattr", return_value=[], create=True))
        table = self.enterContext(mock.patch.object(worker, "MOUNTINFO"))
        table.read_text.return_value = record
        return self.enterContext(mock.patch.object(worker, "mount_id", return_value=50))

    def test_prepare_refuses_inaccessible_or_substituted_volume_before_writing(self):
        path, mounted = self.volume()
        for mode, identifier in ((0o700, 50), (0o755, 51)):
            path.chmod(mode)
            mounted.return_value = identifier
            with self.subTest(mode=mode, identifier=identifier), self.assertRaises(ValueError):
                self.initialize(path)
            self.assertEqual(list(path.iterdir()), [])

    def test_mount_replaced_after_validation_cannot_redirect_writes_or_reads(self):
        with tempfile.TemporaryDirectory() as p:
            path, original = Path(p) / "volume", Path(p) / "original"
            path.mkdir()
            self.simulate_volume(path)
            validate = worker.state_device

            def replace(*args, **kwargs):
                result = validate(*args, **kwargs)
                path.rename(original)
                path.mkdir()
                return result

            with mock.patch.object(worker, "state_device", replace):
                self.initialize(path)
            self.assertEqual(list(path.iterdir()), [])
            self.assertTrue((original / "data").is_dir())
            with worker.directory(original) as root:
                original.rename(Path(p) / "moved")
                original.mkdir()
                (original / "identity.json").write_text("{}")
                with worker.directory("data", root) as data:
                    self.assertEqual(worker.read_identity(root, data), self.identity)

    def test_marker_must_be_on_the_same_mount_and_not_a_link(self):
        path, mounted = self.volume()
        self.initialize(path)
        with worker.directory(path, traverse=True) as root, worker.directory("data", root) as data:
            self.assertEqual(worker.read_identity(root, data), self.identity)
            mounted.side_effect = lambda fd: 50 if fd in (root, data) else 51
            with self.assertRaises(ValueError):
                worker.read_identity(root, data)
            mounted.side_effect = None
            marker = path / "identity.json"
            marker.rename(path / "other")
            marker.symlink_to("other")
            with self.assertRaises(OSError):
                worker.read_identity(root, data)

    def test_binding_private_creation_and_mask(self):
        path, _ = self.volume()
        previous = os.umask(0o777)
        try:
            self.initialize(path)
        finally:
            observed = os.umask(previous)
        self.assertEqual(observed, 0o777)
        self.assertTrue((path / worker.MARKER).exists())

    def test_data_changed_at_publication(self):
        path, _ = self.volume()
        move = worker.rollback_ops["move"]

        def replace(base, name, dest, target):
            move(base, name, dest, target)
            if target == "data":
                (path / target).rename(path / "original")
                (path / target).mkdir(mode=0o755)
                (path / target).chmod(0o755)

        with mock.patch.dict(worker.rollback_ops, move=replace), mock.patch.object(os, "fchown") as chown, self.assertRaises(ValueError):
            self.initialize(path)
        chown.assert_not_called()
        self.assertEqual((path / "data").stat().st_mode & 0o777, 0o755)
        self.assertFalse((path / worker.MARKER).exists())

    def test_prepare_refuses_redirected_data_before_chown(self):
        path, mounted = self.volume()
        checked = []

        def mount(fd):
            data = path / "data"
            if data.exists() and os.path.samestat(os.fstat(fd), data.stat()):
                checked.append(fd)
                return 51
            return 50

        mounted.side_effect = mount
        with mock.patch.object(os, "fchown") as chown, self.assertRaises(ValueError):
            self.initialize(path)
        self.assertTrue(checked)
        chown.assert_not_called()
        self.assertFalse((path / "identity.json").exists())

    def test_prepare_refuses_unrelated_or_already_bound_disk(self):
        path, _ = self.volume()
        other = path / "foreign-data"
        other.write_text("preserve")
        with self.assertRaises(ValueError):
            self.initialize(path)
        self.assertEqual(other.read_text(), "preserve")
        other.unlink()
        recovered = path / "lost+found"
        recovered.mkdir()
        fragment = recovered / "record"
        fragment.write_text("preserve")
        with self.assertRaises(ValueError):
            self.initialize(path)
        fragment.unlink()
        self.initialize(path)
        with self.assertRaises(ValueError):
            worker.initialize(path, self.identity | {"realm": "other"}, os.getuid())
        self.assertEqual(json.loads((path / "identity.json").read_text()), self.identity)

    def test_binding_rejects_volume_acls_before_writing(self):
        path, _ = self.volume()
        # A named UID entry can deny search even on a 0755 volume.
        for acl in ("system.posix_acl_access", "system.posix_acl_default"):
            with self.subTest(acl=acl):
                os.listxattr.return_value = [acl]
                with mock.patch.object(os, "mkdir", wraps=os.mkdir) as mkdir, self.assertRaises(ValueError):
                    self.initialize(path)
                mkdir.assert_not_called()
                self.assertEqual(list(path.iterdir()), [])

    def test_binding_failed_chown_and_partial_write_are_retryable(self):
        path, _ = self.volume()
        recovered = path / "lost+found"
        recovered.mkdir()

        def partial(binding, stream, **kwargs):
            stream.write('{"project":')
            raise OSError(errno.ENOSPC, "partial marker")

        for obj, method, failure in ((os, "fchown", PermissionError()), (json, "dump", partial)):
            with self.subTest(method=method):
                with mock.patch.object(obj, method, side_effect=failure) as injected, self.assertRaises(OSError):
                    self.initialize(path)
                self.assertTrue(injected.called)
                self.assertEqual(list(path.iterdir()), [recovered])
        self.initialize(path)
        self.assertEqual(json.loads((path / "identity.json").read_text()), self.identity)
        self.assertEqual((path / "data").stat().st_mode & 0o777, 0o700)

    def test_binding_interrupted_before_publish(self):
        path, _ = self.volume()

        def interrupt(binding, stream, **kwargs):
            stream.write("{")
            stream.flush()
            self.assertFalse((path / worker.PENDING).exists())
            raise KeyboardInterrupt

        with mock.patch.object(json, "dump", side_effect=interrupt), self.assertRaises(KeyboardInterrupt):
            self.initialize(path)
        self.assertEqual(list(path.iterdir()), [])
        self.initialize(path)
        self.assertEqual(json.loads((path / worker.MARKER).read_text()), self.identity)

    def test_failed_directory_cleanup_retains_binding(self):
        path, _ = self.volume()
        rmdir = os.rmdir

        def fail_data(name, **kwargs):
            if name == "entry":
                raise OSError()
            rmdir(name, **kwargs)

        with (
            mock.patch.object(os, "fchown", side_effect=PermissionError),
            mock.patch.object(os, "rmdir", side_effect=fail_data),
            self.assertRaises(OSError),
        ):
            self.initialize(path)
        self.assertTrue((path / "data").is_dir())
        self.assertEqual(json.loads((path / worker.PENDING).read_text()), self.identity)
        self.initialize(path)
        self.assertTrue((path / worker.MARKER).exists())

    def test_pending_replaced_immediately_before_rollback(self):
        path, _ = self.volume()
        ops = worker.rollback_ops["discard"].__globals__
        move = ops["move"]

        def substitute(base, name, dest, target):
            if name == worker.PENDING:
                (path / name).rename(path / "original")
                (path / name).write_text("keep")
            move(base, name, dest, target)

        with mock.patch.dict(ops, move=substitute), mock.patch.object(os, "fchown", side_effect=PermissionError), self.assertRaises(ValueError):
            self.initialize(path)
        self.assertEqual((path / worker.PENDING).read_text(), "keep")

    def test_commit_interruption_boundaries(self):
        for point in ("mkdir","move","restore"):
            with self.subTest(point=point):
                path, _ = self.volume()
                move = worker.rollback_ops["move"]
                mkdir = os.mkdir
                def interrupted(name, *args, **kwargs):
                    mkdir(name, *args, **kwargs)
                    if name == worker.COMMIT and point == "mkdir":
                        raise KeyboardInterrupt
                def transfer(base, name, dest, target):
                    if point == "restore" and name == "intent":
                        raise OSError("rename failed")
                    move(base, name, dest, target)
                    if point == "move" and target == "intent":
                        raise KeyboardInterrupt
                with mock.patch.object(os,"mkdir",interrupted), mock.patch.dict(worker.rollback_ops,move=transfer), self.assertRaises((KeyboardInterrupt,OSError)):
                    self.initialize(path)
                self.initialize(path)
                self.assertEqual(set(os.listdir(path)), {worker.MARKER, "data"})

    def test_resume_claimed_intent(self):
        path, _ = self.volume()
        (path / "data").mkdir(mode=0o700)
        private = path / worker.COMMIT
        private.mkdir(mode=0o700)
        intent = private / "intent"
        intent.write_text(json.dumps(self.identity, sort_keys=True))
        intent.chmod(0o444)
        with self.assertRaises(ValueError):
            worker.initialize(path, self.identity | {"realm": "different"}, os.getuid())
        self.assertTrue(intent.exists())
        self.initialize(path)
        self.assertEqual(set(os.listdir(path)), {worker.MARKER, "data"})

    def test_final_rename_substitution_cannot_start(self):
        path, _ = self.volume()
        move = worker.rollback_ops["move"]

        def replace(base, name, dest, target):
            if target == worker.MARKER:
                (path / "data").rename(path / "saved")
                (path / "data").mkdir(mode=0o700)
                (path / "data/foreign").touch()
            move(base, name, dest, target)

        with mock.patch.dict(worker.rollback_ops, move=replace), self.assertRaises(ValueError):
            self.initialize(path)
        with worker.directory(path) as root, worker.directory("data", root) as data:
            with self.assertRaises(ValueError):
                worker.read_identity(root, data)
        self.assertTrue((path / "data/foreign").exists())

    def test_resume_pending_preserves_directory_after_pin(self):
        path, _ = self.volume()
        intent = path / worker.PENDING
        intent.write_text(json.dumps(self.identity, sort_keys=True))
        intent.chmod(0o444)
        data = path / "data"
        with mock.patch.object(worker, "publish", side_effect=OSError), self.assertRaises(OSError):
            self.initialize(path)
        outside = Path(self.enterContext(tempfile.TemporaryDirectory(dir=path.parent)))
        data.rename(outside / "pinned")
        data.mkdir(mode=0o700)
        with mock.patch.object(os, "fchown") as change_owner, mock.patch.object(os, "fchmod") as change_mode, self.assertRaises(ValueError):
            self.initialize(path)
        change_owner.assert_not_called()
        change_mode.assert_not_called()
        data.rmdir()
        (outside / "pinned").rename(data)
        self.initialize(path)
        self.assertTrue((path / worker.MARKER).exists())

    def test_data_replaced_during_intent_claim(self):
        path, _ = self.volume()
        move = worker.rollback_ops["move"]

        def replace(base, name, dest, target):
            move(base, name, dest, target)
            if target == "intent":
                (path / "data").rename(path / "saved")
                (path / "data").mkdir(mode=0o700)
                (path / "data/foreign").touch()

        with mock.patch.dict(worker.rollback_ops, move=replace), self.assertRaises(ValueError):
            self.initialize(path)
        self.assertFalse((path / worker.MARKER).exists())
        self.assertTrue((path / "data/foreign").exists())

    def test_pending_substitution_at_publication(self):
        path, _ = self.volume()
        move = worker.rollback_ops["move"]

        def substitute(base, name, dest, target):
            if name == worker.PENDING:
                (path / name).rename(path / "saved")
                (path / name).write_text("replacement")
            move(base, name, dest, target)

        with mock.patch.dict(worker.rollback_ops, move=substitute), self.assertRaises(ValueError):
            self.initialize(path)
        self.assertFalse((path / worker.MARKER).exists())
        self.assertEqual((path / worker.PENDING).read_text(), "replacement")

    def test_binding_rollback_preserves_substituted_directory(self):
        path, _ = self.volume()

        def substitute(*args):
            (path / "data").rename(path / "original")
            (path / "data").mkdir()
            raise PermissionError()

        with mock.patch.object(os, "fchown", side_effect=substitute), self.assertRaises(ValueError):
            self.initialize(path)
        self.assertTrue((path / "data").is_dir())
        self.assertTrue((path / "original").is_dir())
        self.assertFalse((path / "identity.json").exists())

    def test_interrupted_after_publication_preserves_data(self):
        path, _ = self.volume()
        publish = worker.publish

        def interrupted(*args):
            publish(*args)
            (path / worker.PENDING).write_text("foreign")
            raise KeyboardInterrupt

        with mock.patch.object(worker, "publish", interrupted), self.assertRaises(KeyboardInterrupt):
            self.initialize(path)
        self.assertEqual(json.loads((path / worker.MARKER).read_text()), self.identity)
        self.assertTrue((path / "data").is_dir())
        self.assertEqual((path / worker.PENDING).read_text(), "foreign")

    def test_fresh_pin_survives_publication_failure(self):
        path, _ = self.volume()
        pending = path / worker.PENDING
        data = path / "data"
        with (
            mock.patch.object(worker, "publish", side_effect=OSError("publication failed")),
            mock.patch.object(worker, "undo_created", side_effect=KeyboardInterrupt) as undo,
            self.assertRaisesRegex(OSError, "publication failed"),
        ):
            self.initialize(path)
        undo.assert_not_called()
        before = pending.stat(), data.stat()
        self.initialize(path)
        self.assertTrue(os.path.samestat(before[0], (path / worker.MARKER).stat()))
        self.assertTrue(os.path.samestat(before[1], data.stat()))

    def test_binding_publication_never_replaces_an_existing_marker(self):
        path, _ = self.volume()
        marker = path / "identity.json"
        publish = worker.publish

        def compete(*args):
            marker.write_text("keep")
            publish(*args)

        with mock.patch.object(worker, "publish", compete), self.assertRaises(FileExistsError):
            self.initialize(path)
        self.assertEqual(set(path.iterdir()), {marker, path / worker.PENDING, path / "data"})
        self.assertEqual(marker.read_text(), "keep")

    def test_binding_resumes_only_a_matching_empty_interruption(self):
        path, _ = self.volume()
        pending = path / ".identity.pending"
        data = path / "data"
        data.mkdir(mode=0o700)
        with self.assertRaises(ValueError):
            self.initialize(path)
        pending.write_text(json.dumps(self.identity, sort_keys=True))
        with self.assertRaises(ValueError):
            self.initialize(path)
        pending.chmod(0o444)
        with self.assertRaises(ValueError):
            worker.initialize(path, self.identity | {"realm": "different"}, os.getuid())
        foreign = data / "unexpected"
        foreign.write_text("keep")
        with self.assertRaises(ValueError):
            self.initialize(path)
        self.assertEqual(foreign.read_text(), "keep")
        foreign.unlink()
        data.chmod(0o2700)
        self.initialize(path)
        self.assertEqual(data.stat().st_mode & 0o7777, 0o700)
        self.assertEqual(set(os.listdir(path)), {"identity.json", "data"})
        self.assertEqual(json.loads((path / "identity.json").read_text()), self.identity)
        with self.assertRaises(ValueError):
            self.initialize(path)

    def test_unpinned_gate_never_fetches_credentials_or_launches(self):
        self.enterContext(mock.patch.object(worker, "QUALIFIED_SHA256", None))
        with mock.patch("worker.metadata") as metadata, mock.patch("os.execve") as start:
            with self.assertRaises(ValueError):
                worker.serve()
            metadata.assert_not_called()
            start.assert_not_called()

    def test_release_pin_rejects_missing_or_different_entry_before_bootstrap(self):
        entry = Path(self.enterContext(tempfile.TemporaryDirectory())) / "entry.py"
        with mock.patch.object(worker, "RUNTIME", entry), mock.patch.object(worker, "bootstrap") as bootstrap:
            with self.assertRaises(FileNotFoundError):
                worker.serve()
            entry.write_bytes(b"unexpected entry")
            with self.assertRaises(ValueError):
                worker.serve()
            bootstrap.assert_not_called()

    def test_truncated_response_retries_before_parsing(self):
        def response(raw):
            sock = mock.Mock()
            sock.makefile.return_value = io.BytesIO(
                b"HTTP/1.1 200 OK\r\nMetadata-Flavor: Google\r\n" + raw
            )
            reply = http.client.HTTPResponse(sock)
            reply.begin()
            self.addCleanup(reply.close)
            return reply

        for incomplete in (
            b"Content-Length: 6\r\n\r\nshort",
            b"Transfer-Encoding: chunked\r\n\r\n6\r\nshort",
        ):
            with self.subTest(incomplete=incomplete), mock.patch("worker.time.sleep") as wait:
                conn = mock.Mock()
                conn.getresponse.side_effect = [
                    response(incomplete),
                    response(b"Content-Length: 6\r\n\r\nintact"),
                ]
                value = worker.retry(lambda _: worker.request(conn, "/", {}, gce=True))
                self.assertEqual(value, "intact")
                wait.assert_called_once_with(1)
                self.assertEqual(conn.close.call_count, 2)

    def test_retry_budget_exhausted(self):
        vm = worker.metadata(self.metadata.__getitem__)
        with mock.patch("worker.gce", side_effect=ConnectionError()) as gce, mock.patch(
            "worker.time.sleep"
        ) as wait, self.assertRaises(ConnectionError):
            worker.fetch(vm)
        delays = [1, 2, 4, 8, 16] + [30] * 13
        self.assertEqual(gce.call_count, len(delays) + 1)
        self.assertEqual(wait.call_args_list, [mock.call(delay) for delay in delays])

    def test_transient_tls_eof(self):
        response = mock.Mock(status=200)
        response.getheader.return_value = None
        response.read.return_value = b"{}"
        token = json.dumps({"token_type":"Bearer", "access_token":"test"})
        with mock.patch("worker.gce", return_value=token), mock.patch("worker.time.sleep") as wait, \
                mock.patch("worker.ssl.create_default_context") as context, \
                mock.patch("worker.socket.create_connection") as connect, \
                mock.patch("worker.http.client.HTTPSConnection") as conn:
            context.return_value.wrap_socket.side_effect = [ssl.SSLEOFError(), mock.Mock()]
            conn.return_value.getresponse.return_value = response
            worker.google_get(worker.API, "/v1/test")
            wait.assert_called_once_with(1)
            self.assertEqual([c.args[0][0] for c in connect.call_args_list], ["199.36.153.4", "199.36.153.5"])

    def test_transient_route_and_extended_iam_delay_then_recovery(self):
        vm = worker.metadata(self.metadata.__getitem__)
        token = json.dumps({"token_type": "Bearer", "access_token": "test"})
        reply = dict(
            name=self.resource,
            payload=dict(data=base64.b64encode(json.dumps(self.bundle).encode()).decode()),
        )
        success = mock.Mock(status=200)
        success.getheader.return_value = None
        success.read.return_value = json.dumps(reply).encode()
        with mock.patch("worker.gce", return_value=token), mock.patch(
            "worker.socket.create_connection"
        ) as connect, mock.patch("worker.ssl.create_default_context"), mock.patch(
            "worker.http.client.HTTPSConnection"
        ) as conn, mock.patch(
            "worker.time.sleep"
        ) as wait:
            connect.side_effect = [OSError(errno.ENETUNREACH, "network unreachable")] + [mock.DEFAULT] * 11
            conn.return_value.getresponse.side_effect = [mock.Mock(status=403)] * 10 + [success]
            self.assertEqual(worker.fetch(vm), self.bundle)
            self.assertEqual(
                connect.call_args_list,
                [mock.call((f"199.36.153.{4 + i % 4}", 443), timeout=4) for i in range(12)],
            )
            self.assertGreater(sum(call.args[0] for call in wait.call_args_list), 120)

    def test_tls_and_permanent_os_errors_fail_immediately(self):
        vm = worker.metadata(self.metadata.__getitem__)
        token = json.dumps({"token_type": "Bearer", "access_token": "test"})
        for failure in (ssl.SSLCertVerificationError(), PermissionError(errno.EACCES, "denied")):
            with self.subTest(failure=failure), mock.patch("worker.gce", return_value=token), mock.patch(
                "worker.socket.create_connection"
            ), mock.patch("worker.ssl.create_default_context") as context, mock.patch(
                "worker.time.sleep"
            ) as wait:
                context.return_value.wrap_socket.side_effect = failure
                with self.assertRaises(type(failure)):
                    worker.fetch(vm)
                wait.assert_not_called()

    def test_secret_request_has_no_dns_or_redirect_fallback(self):
        vm = worker.metadata(self.metadata.__getitem__)
        token = json.dumps({"token_type": "Bearer", "access_token": "test"})
        with mock.patch("worker.gce", return_value=token), mock.patch(
            "worker.socket.create_connection"
        ) as connect, mock.patch("worker.ssl.create_default_context") as context, mock.patch(
            "worker.http.client.HTTPSConnection"
        ) as conn:
            conn.return_value.getresponse.return_value.status = 302
            with self.assertRaises(ValueError):
                worker.fetch(vm)
            connect.assert_called_once_with(("199.36.153.4", 443), timeout=4)
            self.assertEqual(
                context.return_value.wrap_socket.call_args.kwargs["server_hostname"],
                "secretmanager.googleapis.com",
            )
            self.assertEqual(conn.return_value.request.call_args.args[1], "/v1/" + self.resource + ":access")

    def test_preparation_rejects_wrong_disk_or_mount(self):
        from types import SimpleNamespace

        path, _ = self.volume()
        mount = worker.MOUNTINFO.read_text.return_value
        with worker.directory(path) as root:
            worker.state_device(path, root)
            worker.check_uuid(root, self.disk)
            for wrong in (
                mount.replace("noexec", "exec"),
                mount.replace("rw,nodev", "ro,nodev"),
                mount.replace("/dev/disk rw", "/dev/disk ro"),
                mount.replace("ext4", "xfs"),
                mount.replace(" / /", " /subdir /"),
                mount.replace(mount.split()[2], "8:999"),
            ):
                worker.MOUNTINFO.read_text.return_value = wrong
                with self.subTest(wrong=wrong), self.assertRaises(ValueError):
                    worker.state_device(path, root)
            worker.MOUNTINFO.read_text.return_value = mount
            wrong_disk = SimpleNamespace(st_mode=worker.stat.S_IFBLK, st_rdev=path.stat().st_dev + 1)
            with mock.patch.object(Path, "stat", return_value=wrong_disk):
                with self.assertRaises(ValueError):
                    worker.check_uuid(root, self.disk)
                with self.assertRaises(ValueError):
                    worker.state_device(path, root)

    def test_runtime_requires_rw_data_on_the_state_filesystem(self):
        path, _ = self.volume()
        root = worker.MOUNTINFO.read_text.return_value.replace("rw,nodev", "ro,nodev")
        device = root.split()[2]
        data = f"51 50 {device} /data {root.split()[4]}/data rw,nodev,nosuid,noexec - ext4 /dev/disk rw"
        with worker.directory(path, traverse=True) as fd:
            for anchor, child, valid in (
                (root, data, True),
                (root, "", False),
                (root, data.replace("rw,nodev", "ro,nodev"), False),
                (root.replace("ro,nodev", "rw,nodev"), data.replace("rw,nodev", "ro,nodev"), False),
                (root, data.replace(device, "8:999"), False),
                (root, data.replace(" /data ", " /other "), False),
                (root, data.replace("noexec", "exec"), False),
                (root, data.replace("/dev/disk rw", "/dev/disk ro"), False),
                (root.replace("/dev/disk rw", "/dev/disk ro"), data, False),
            ):
                with self.subTest(anchor=anchor, child=child):
                    worker.MOUNTINFO.read_text.return_value = anchor + "\n" + child
                    if valid:
                        self.assertEqual(worker.state_device(path, fd, serving=True), 51)
                    else:
                        with self.assertRaises(ValueError):
                            worker.state_device(path, fd, serving=True)

    def test_launch_handles_partial_writes_and_rejects_zero_write(self):
        vm = worker.metadata(self.metadata.__getitem__)
        expected = json.dumps(self.bundle).encode()
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        data_fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
        self.addCleanup(os.close, data_fd)
        runtime_fd = self.enterContext(open(__file__, "rb")).fileno()
        seals_op = getattr(fcntl, "F_ADD_SEALS", 1033)
        seal_seal = getattr(fcntl, "F_SEAL_SEAL", 1)
        seal_shrink = getattr(fcntl, "F_SEAL_SHRINK", 2)
        seal_grow = getattr(fcntl, "F_SEAL_GROW", 4)
        seal_write = getattr(fcntl, "F_SEAL_WRITE", 8)
        expected_seals = seal_write | seal_grow | seal_shrink | seal_seal
        mfd_allow_sealing = getattr(os, "MFD_ALLOW_SEALING", 2)

        def open_memfd(name, flags):
            self.assertEqual(name, "bootstrap")
            self.assertEqual(flags, mfd_allow_sealing)
            path = root / f"memfd-{uuid.uuid4().hex}"
            fd = os.open(path, os.O_RDWR | os.O_CREAT | os.O_EXCL, 0o600)
            path.unlink()
            return fd

        real_write = os.write

        with (
            mock.patch.object(os, "MFD_ALLOW_SEALING", mfd_allow_sealing, create=True),
            mock.patch.object(os, "memfd_create", side_effect=open_memfd, create=True),
            mock.patch.object(fcntl, "F_ADD_SEALS", seals_op, create=True),
            mock.patch.object(fcntl, "F_SEAL_SEAL", seal_seal, create=True),
            mock.patch.object(fcntl, "F_SEAL_SHRINK", seal_shrink, create=True),
            mock.patch.object(fcntl, "F_SEAL_GROW", seal_grow, create=True),
            mock.patch.object(fcntl, "F_SEAL_WRITE", seal_write, create=True),
        ):
            memfd = None
            sealed = []
            launched = []
            steps = iter([10, "eintr", 17])

            def partial_write(fd, buf):
                nonlocal memfd
                memfd = fd
                step = next(steps, None)
                if step == "eintr":
                    raise InterruptedError(errno.EINTR, "interrupted")
                if step is not None:
                    return real_write(fd, buf[:step])
                return real_write(fd, buf)

            def add_seals(fd, op, arg):
                self.assertEqual((fd, op, arg), (memfd, seals_op, expected_seals))
                self.assertEqual(os.lseek(fd, 0, os.SEEK_CUR), len(expected))
                sealed.append((fd, op, arg))
                return 0

            def execve(exe_fd, argv, env):
                self.assertEqual(exe_fd, "/usr/bin/python3")
                self.assertTrue(os.get_inheritable(runtime_fd))
                self.assertEqual(
                    argv,
                    [
                        "/usr/bin/python3", "-IBS", f"/proc/self/fd/{runtime_fd}",
                        "--bootstrap-fd",
                        str(memfd),
                        "--listen",
                        vm["address"] + ":17670",
                        "--state",
                        f"/proc/self/fd/{data_fd}",
                    ],
                )
                self.assertEqual(env, {})
                self.assertEqual(len(sealed), 1)
                self.assertTrue(os.get_inheritable(memfd))
                self.assertTrue(os.get_inheritable(data_fd))
                self.assertEqual(os.lseek(memfd, 0, os.SEEK_CUR), 0)
                parts = []
                while chunk := os.read(memfd, 4096):
                    parts.append(chunk)
                payload = b"".join(parts)
                self.assertEqual(payload, expected)
                self.assertEqual(json.loads(payload), self.bundle)
                launched.append(argv)

            self.assertFalse(os.get_inheritable(data_fd))
            try:
                with (
                    mock.patch.object(os, "write", side_effect=partial_write) as write_mock,
                    mock.patch.object(fcntl, "fcntl", side_effect=add_seals),
                    mock.patch.object(os, "execve", side_effect=execve),
                ):
                    worker.launch(runtime_fd, vm, self.bundle, data_fd)
            finally:
                if memfd is not None:
                    try:
                        os.close(memfd)
                    except OSError as exc:
                        if exc.errno != errno.EBADF:
                            raise
            self.assertEqual(write_mock.call_count, 4)
            self.assertEqual(len(launched), 1)

            zero_fd = None
            write_calls = 0

            def zero_write(fd, buf):
                nonlocal zero_fd, write_calls
                zero_fd = fd
                write_calls += 1
                if write_calls == 1:
                    return real_write(fd, buf[:10])
                if write_calls == 2:
                    return 0
                raise AssertionError("launch looped after zero-byte write")

            try:
                with (
                    mock.patch.object(os, "write", side_effect=zero_write),
                    mock.patch.object(fcntl, "fcntl") as fcntl_mock,
                    mock.patch.object(os, "execve") as execve_mock,
                    self.assertRaises(ValueError),
                ):
                    worker.launch(runtime_fd, vm, self.bundle, data_fd)
                self.assertEqual(write_calls, 2)
                fcntl_mock.assert_not_called()
                execve_mock.assert_not_called()
                self.assertIsNotNone(zero_fd)
                with self.assertRaises(OSError) as err:
                    os.fstat(zero_fd)
                self.assertEqual(err.exception.errno, errno.EBADF)
            finally:
                if zero_fd is not None:
                    try:
                        os.close(zero_fd)
                    except OSError as exc:
                        if exc.errno != errno.EBADF:
                            raise
