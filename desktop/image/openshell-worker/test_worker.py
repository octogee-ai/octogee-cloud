import base64
import datetime as dt
import json
import os
from pathlib import Path
import tempfile
import unittest
import uuid
from unittest import mock

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

import worker


def certificate(name, issuer=None, address="10.128.0.44"):
    now = dt.datetime.now(dt.timezone.utc)
    key = ec.generate_private_key(ec.SECP256R1())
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
        self.resource = "projects/example-test/secrets/openshell-test-alpha-bootstrap/versions/7"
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
            ).decode()
        )

    def test_vm_and_bundle_bound_to_numeric_secret(self):
        vm = worker.metadata(self.metadata.__getitem__)
        reply = dict(
            name=self.resource.replace("example-test", "123456789"),
            payload=dict(data=base64.b64encode(json.dumps(self.bundle).encode()).decode()),
        )
        self.assertEqual(worker.payload(reply, vm), self.bundle)
        reply["name"] = reply["name"].replace("versions/7", "versions/8")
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

    def test_prepare_refuses_unrelated_or_already_bound_disk(self):
        with tempfile.TemporaryDirectory() as p:
            path = Path(p)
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

    def test_default_gate_never_fetches_credentials_or_launches(self):
        with mock.patch("worker.metadata") as metadata, mock.patch("os.execve") as start:
            with self.assertRaises(ValueError):
                worker.serve()
            metadata.assert_not_called()
            start.assert_not_called()

    def test_retry_budget_exhausted(self):
        vm = worker.metadata(self.metadata.__getitem__)
        with mock.patch("worker.gce", side_effect=ConnectionError()) as gce, mock.patch(
            "worker.time.sleep"
        ) as wait, self.assertRaises(ConnectionError):
            worker.fetch(vm)
        self.assertEqual(gce.call_count, 4)
        self.assertEqual(wait.call_args_list, [mock.call(1), mock.call(2), mock.call(4)])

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

        path = Path("/srv/openshell")
        mount = "50 25 8:16 / /srv/openshell rw,nodev,nosuid,noexec - ext4 /dev/sdb rw"
        device = SimpleNamespace(st_mode=worker.stat.S_IFBLK, st_rdev=816)
        volume = SimpleNamespace(st_mode=0o755, st_uid=0, st_dev=816)
        parent = SimpleNamespace(st_dev=81)
        with mock.patch.object(Path, "read_text", return_value=mount) as table, mock.patch.object(
            Path, "stat"
        ) as stat:
            stat.side_effect = [device, volume, device, parent]
            worker.state_device(path, self.disk)
            for wrong in (
                mount.replace("noexec", "exec"),
                mount.replace("ext4", "xfs"),
                mount.replace(" / /srv", " /subdir /srv"),
            ):
                table.return_value = wrong
                stat.side_effect = [device, volume, device, parent]
                with self.assertRaises(ValueError):
                    worker.state_device(path, self.disk)
            table.return_value = mount
            stat.side_effect = [device, volume, SimpleNamespace(st_rdev=99), parent]
            with self.assertRaises(ValueError):
                worker.state_device(path, self.disk)
