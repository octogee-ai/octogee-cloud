import base64
import datetime as dt
import errno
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
            "instance/name": "openshell-test-alpha",
            "instance/network-interfaces/0/ip": "10.128.0.44",
            "instance/service-accounts/default/email": "os-test-alpha@example-test.iam.gserviceaccount.com",
            "instance/attributes/octogee-worker-id": "alpha",
            "instance/attributes/octogee-worker-realm": "test-alpha",
            "instance/attributes/octogee-worker-mode": "workspace-only",
            "instance/attributes/octogee-state-device": "openshell-state",
            "instance/attributes/octogee-bootstrap-version": self.resource,
        }
        self.identity = dict(project="example-test", worker="alpha", realm="test-alpha", stateUUID=self.disk)
        root = certificate("fixture authority")
        server, key = certificate("fixture worker", root)
        self.bundle = dict(
            **self.identity,
            address="10.128.0.44",
            serverCA=pem(root[0]),
            controllerSHA256="ab" * 32,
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

    def test_metadata_mismatch(self):
        for key, bad in [
            ("project/project-id", "prod"),
            ("instance/name", "other"),
            ("instance/network-interfaces/0/ip", "10.128.16.4"),
            ("instance/attributes/octogee-worker-mode", "builder"),
            ("instance/attributes/octogee-bootstrap-version", self.resource.replace("7", "latest")),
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
            ("realm", "other"),
            ("address", "10.128.0.43"),
            ("serverKey", "malformed"),
            ("controllerSHA256", "wrong"),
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

        def fstat(fd):
            st = list(original_fstat(fd))
            st[4] = 0
            return os.stat_result(st)

        record = f"50 25 {os.major(dev)}:{os.minor(dev)} / {path} rw,nodev,nosuid,noexec - ext4 /dev/disk rw"
        self.enterContext(mock.patch.object(os, "stat", stat))
        self.enterContext(mock.patch.object(os, "fstat", fstat))
        self.enterContext(mock.patch.object(os, "listxattr", return_value=[], create=True))
        table = self.enterContext(mock.patch.object(worker, "MOUNTINFO"))
        table.read_text.return_value = record
        return self.enterContext(mock.patch.object(worker, "mount_id", return_value=50))

    def test_prepare_refuses_inaccessible_or_substituted_volume_before_writing(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            mounted = self.simulate_volume(path)
            for mode, identifier in ((0o700, 50), (0o755, 51)):
                path.chmod(mode)
                mounted.return_value = identifier
                with self.subTest(mode=mode, identifier=identifier), self.assertRaises(ValueError):
                    worker.initialize(path, self.identity, os.getuid())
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
                worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(list(path.iterdir()), [])
            self.assertTrue((original / "data").is_dir())
            with worker.directory(original) as root:
                original.rename(Path(p) / "moved")
                original.mkdir()
                (original / "identity.json").write_text("{}")
                self.assertEqual(worker.read_identity(root), self.identity)

    def test_marker_must_be_on_the_same_mount_and_not_a_link(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            mounted = self.simulate_volume(path)
            worker.initialize(path, self.identity, os.getuid())
            with worker.directory(path, traverse=True) as root:
                mounted.side_effect = lambda fd: 50 if fd == root else 51
                with self.assertRaises(ValueError):
                    worker.read_identity(root)
                mounted.side_effect = None
                marker = path / "identity.json"
                marker.rename(path / "other")
                marker.symlink_to("other")
                with self.assertRaises(OSError):
                    worker.read_identity(root)

    def test_prepare_refuses_redirected_data_before_chown(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            mounted = self.simulate_volume(path)
            mounted.side_effect = lambda fd: 50 if os.path.samestat(os.fstat(fd), path.stat()) else 51
            with mock.patch.object(os, "fchown") as chown, self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            chown.assert_not_called()
            self.assertFalse((path / "identity.json").exists())

    def test_prepare_refuses_unrelated_or_already_bound_disk(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            other = path / "foreign-data"
            other.write_text("preserve")
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(other.read_text(), "preserve")
            other.unlink()
            recovered = path / "lost+found"
            recovered.mkdir()
            fragment = recovered / "record"
            fragment.write_text("preserve")
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            fragment.unlink()
            worker.initialize(path, self.identity, os.getuid())
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity | {"realm": "other"}, os.getuid())
            self.assertEqual(json.loads((path / "identity.json").read_text()), self.identity)

    def test_binding_rejects_volume_acls_before_writing(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            # A named UID entry can deny search even on a 0755 volume.
            for acl in ("system.posix_acl_access", "system.posix_acl_default"):
                with self.subTest(acl=acl):
                    os.listxattr.return_value = [acl]
                    with mock.patch.object(os, "mkdir", wraps=os.mkdir) as mkdir, self.assertRaises(ValueError):
                        worker.initialize(path, self.identity, os.getuid())
                    mkdir.assert_not_called()
                    self.assertEqual(list(path.iterdir()), [])

    def test_binding_failed_chown_and_partial_write_are_retryable(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            recovered = path / "lost+found"
            recovered.mkdir()

            def partial(binding, stream, **kwargs):
                stream.write('{"project":')
                raise OSError(errno.ENOSPC, "partial marker")

            for obj, method, failure in ((os, "fchown", PermissionError()), (json, "dump", partial)):
                with self.subTest(method=method):
                    with mock.patch.object(obj, method, side_effect=failure) as injected, self.assertRaises(OSError):
                        worker.initialize(path, self.identity, os.getuid())
                    self.assertTrue(injected.called)
                    self.assertEqual(list(path.iterdir()), [recovered])
            worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(json.loads((path / "identity.json").read_text()), self.identity)
            self.assertEqual((path / "data").stat().st_mode & 0o777, 0o700)

    def test_failed_directory_cleanup_retains_binding(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            with (
                mock.patch.object(os, "fchown", side_effect=PermissionError),
                mock.patch.object(os, "rmdir", side_effect=OSError),
                self.assertRaises(OSError),
            ):
                worker.initialize(path, self.identity, os.getuid())
            self.assertTrue((path / "data").is_dir())
            self.assertEqual(json.loads((path / worker.PENDING).read_text()), self.identity)
            worker.initialize(path, self.identity, os.getuid())
            self.assertTrue((path / worker.MARKER).exists())

    def test_binding_rollback_preserves_substituted_directory(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)

            def substitute(*args):
                (path / "data").rename(path / "original")
                (path / "data").mkdir()
                raise PermissionError()

            with mock.patch.object(os, "fchown", side_effect=substitute), self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            self.assertTrue((path / "data").is_dir())
            self.assertTrue((path / "original").is_dir())
            self.assertFalse((path / "identity.json").exists())

    def test_interrupted_after_publication_preserves_data(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            publish = worker.publish

            def interrupted(root):
                publish(root)
                raise KeyboardInterrupt

            with mock.patch.object(worker, "publish", interrupted), self.assertRaises(KeyboardInterrupt):
                worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(json.loads((path / worker.MARKER).read_text()), self.identity)
            self.assertTrue((path / "data").is_dir())

    def test_binding_publication_never_replaces_an_existing_marker(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            marker = path / "identity.json"
            publish = worker.publish

            def compete(root):
                marker.write_text("keep")
                publish(root)

            with mock.patch.object(worker, "publish", compete), self.assertRaises(FileExistsError):
                worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(list(path.iterdir()), [marker])
            self.assertEqual(marker.read_text(), "keep")

    def test_binding_resumes_only_a_matching_empty_interruption(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            pending = path / ".identity.pending"
            data = path / "data"
            data.mkdir(mode=0o700)
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            pending.write_text(json.dumps(self.identity, sort_keys=True))
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            pending.chmod(0o444)
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity | {"realm": "different"}, os.getuid())
            foreign = data / "unexpected"
            foreign.write_text("keep")
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(foreign.read_text(), "keep")
            foreign.unlink()
            worker.initialize(path, self.identity, os.getuid())
            self.assertEqual(set(os.listdir(path)), {"identity.json", "data"})
            self.assertEqual(json.loads((path / "identity.json").read_text()), self.identity)
            with self.assertRaises(ValueError):
                worker.initialize(path, self.identity, os.getuid())

    def test_default_gate_never_fetches_credentials_or_launches(self):
        with mock.patch("worker.metadata") as metadata, mock.patch("os.execve") as start:
            with self.assertRaises(ValueError):
                worker.serve()
            metadata.assert_not_called()
            start.assert_not_called()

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

        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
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
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
            self.simulate_volume(path)
            root = worker.MOUNTINFO.read_text.return_value.replace("rw,nodev", "ro,nodev")
            device = root.split()[2]
            data = f"51 50 {device} /data {path}/data rw,nodev,nosuid,noexec - ext4 /dev/disk rw"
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
