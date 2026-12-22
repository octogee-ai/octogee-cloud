"""Run the actual controller and pinned CLI through a loopback mTLS worker."""

import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import grpc
from cryptography import x509
from cryptography.hazmat.primitives import hashes

import workspace_runtime as worker
from workspace_runtime import api

ADDRESS = "127.0.0.1:36547"


class Qualification(unittest.TestCase):
    def test_lifecycle(self):
        root = Path.cwd()
        binary = root / "openshell-gateway"
        state = root / "state"
        state.mkdir()
        server = root / "server"
        client = root / "client"
        for folder in (server, client):
            subprocess.run(
                [binary, "generate-certs", "--output-dir", folder, "--server-san", "127.0.0.1"],
                check=True, timeout=15, env={"HOME": str(root)}, stdout=subprocess.DEVNULL,
            )
        xdg = root / "xdg/openshell/gateways/openshell/mtls"
        shutil.copytree(client / "client", xdg)
        shutil.copyfile(server / "ca.crt", xdg / "ca.crt")
        leaf = x509.load_pem_x509_certificate((xdg / "tls.crt").read_bytes())
        bundle = dict(
            serverKey=(server / "server/tls.key").read_text(),
            serverCert=(server / "server/tls.crt").read_text(),
            clientCA=(client / "ca.crt").read_text(),
            controllerSHA256=leaf.fingerprint(hashes.SHA256()).hex(),
        )
        creds = grpc.ssl_channel_credentials(
            (xdg / "ca.crt").read_bytes(), (xdg / "tls.key").read_bytes(),
            (xdg / "tls.crt").read_bytes(),
        )
        for stage in ("keep", "release"):
            with tempfile.TemporaryDirectory(dir=root) as private, worker.gateway(
                binary, Path(private), state, "alpha"
            ) as (channel, proc):
                if stage == "keep":
                    # Provision the memberless sentinel once via private bootstrap.
                    create = channel.unary_unary(
                        worker.PREFIX + "CreateWorkspace",
                        response_deserializer=api.CreateWorkspaceResponse.FromString,
                    )
                    marker = create(
                        api.CreateWorkspaceRequest(name="inventory-marker").SerializeToString(), timeout=5
                    ).workspace.metadata.id
                    self.assertTrue(marker)
                    (root / "marker").write_text(json.dumps({"id": marker}))
                    wrong = bundle | {"controllerSHA256": "0" * 64}
                    listener = worker.expose(ADDRESS, wrong, channel, state / "gateway.db")
                    try:
                        self.denied(creds, "GetCurrentUser", grpc.StatusCode.PERMISSION_DENIED)
                    finally:
                        listener.stop(0).wait()
                listener = worker.expose(ADDRESS, bundle, channel, state / "gateway.db")
                try:
                    self.denied(creds, "CreateSandbox", grpc.StatusCode.UNIMPLEMENTED)
                    self.denied(creds, "CreateWorkspace", grpc.StatusCode.PERMISSION_DENIED)
                    subprocess.run([root / "cycle", stage], timeout=90, check=True)
                    self.assertIsNone(proc.poll())
                finally:
                    listener.stop(0).wait()
        worker.verify_inventory(state / "gateway.db")

    def denied(self, creds, method, code):
        with grpc.secure_channel(ADDRESS, creds) as channel:
            with self.assertRaises(grpc.RpcError) as failure:
                channel.unary_unary(worker.PREFIX + method)(b"", timeout=5)
            self.assertEqual(failure.exception.code(), code)


if __name__ == "__main__":
    unittest.main()
