"""Independent verifier with real SQLite data and a disposable controller."""
from contextlib import closing
import copy
import fcntl
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import sqlite3
import ssl
import tempfile
import threading
import unittest
from unittest.mock import patch

import cleanup_verifier as verifier
import worker
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID
from test_worker import certificate, pem
from test_worker_runtime import seed_default, seed_marker


class Maintenance(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.data = root / "data"
        self.realm = self.data / "realm-stable-id"
        self.realm.mkdir(mode=0o700, parents=True)
        self.database = self.realm / "gateway.db"
        with closing(sqlite3.connect(self.database, isolation_level=None)) as db:
            seed_default(db)
            seed_marker(db)
        self.database.chmod(0o600)
        self.disk = dict(project="example-test", worker="alpha", realm="test-alpha",
                         stateUUID="a8e2117b-5b6e-41ac-a204-65383171f1f9", stateDiskID="123")
        self.enterContext(patch.object(worker, "STATE", root))
        self.enterContext(patch.object(verifier.runtime, "binding", return_value=self.disk))
        self.marker = ("inventory-marker", "stable-id")
        self.status = dict(removedAt="2026-01-02T00:00:00.000001Z", placement=dict(
            placementId="p1", epoch=2, removalGeneration=3, phase="fenced", workerId="alpha",
            realm="test-alpha", agentId="a1", workspaceId="provider1",
            workspaceName="ocw-" + hashlib.sha256(b"a1").hexdigest()[:15]))
        self.calls = []

    def post(self, path, body):
        self.calls.append(path)
        if path == "/v1/inspect":
            self.assertEqual(body, {"placementId": "p1"})
            return copy.deepcopy(self.status)
        self.assertEqual(path, "/v1/verify")
        with worker.directory(self.data) as fd, self.assertRaises(BlockingIOError):
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        self.status["placement"].update(phase="verified", receipt=body)
        return {"placement": self.status["placement"]}

    def check(self, post=None):
        return verifier.verify(self.disk.copy(), self.marker, "p1", post or self.post,
                               epoch=2, generation=3, removed_at="2026-01-02T00:00:00.000001Z")

    def refused(self):
        with self.assertRaises((ValueError, OSError)):
            self.check()
        self.assertNotIn("/v1/verify", self.calls)

    def test_receipt_tracks_incarnation_and_ambiguous_delivery(self):
        def lost(path, body):
            result = self.post(path, body)
            if path == "/v1/verify":
                raise TimeoutError
            return result

        with self.assertRaises(TimeoutError):
            self.check(lost)
        receipt = self.status["placement"]["receipt"]
        self.assertEqual(receipt["removalGeneration"], 3)
        self.assertEqual(receipt["epoch"], 2)
        self.assertEqual(receipt["workspaceId"], "provider1")
        self.assertTrue(all(receipt[k] for k in ("absent", "complete", "adminScope", "quiesced")))
        self.assertEqual(self.check(), receipt["id"])
        self.assertEqual(self.calls.count("/v1/verify"), 1)
        with patch.dict(self.status["placement"], removalGeneration=4), self.assertRaises(ValueError):
            self.check()
        self.assertEqual(self.calls.count("/v1/verify"), 1)

    def test_retry_refuses_new_removal_after_lost_reply(self):
        def lose_reply(path, body):
            result = self.post(path, body)
            if path == "/v1/verify":
                raise TimeoutError
            return result

        with self.assertRaises(TimeoutError):
            self.check(lose_reply)
        placement = self.status["placement"]
        del placement["receipt"]
        placement.update(phase="fenced", removalGeneration=4)
        with self.assertRaises(ValueError):
            self.check()
        self.assertEqual(self.calls.count("/v1/verify"), 1)

    def test_intent_pins_and_initial_generation(self):
        placement = self.status["placement"]
        with patch.dict(placement, epoch=3):
            self.refused()
        with patch.dict(self.status, removedAt="2026-01-02T00:00:01Z"):
            self.refused()
        del placement["removalGeneration"]
        self.refused()
        verifier.verify(self.disk.copy(), self.marker, "p1", self.post, epoch=2,
                        generation=0, removed_at=self.status["removedAt"])
        self.assertEqual(placement["receipt"]["removalGeneration"], 0)

    def test_refence_during_final_audit(self):
        self.check()
        audit = verifier.audit_store
        checks = 0

        def advance(database, marker, absent):
            nonlocal checks
            result = audit(database, marker, absent)
            checks += 1
            if checks == 2:
                placement = self.status["placement"]
                del placement["receipt"]
                placement.update(phase="fenced", removalGeneration=4)
            return result

        with patch.object(verifier, "audit_store", advance), self.assertRaises(ValueError):
            self.check()
        self.assertEqual(checks, 2)
        self.assertEqual(self.calls.count("/v1/verify"), 1)

    def test_retained_placement_id(self):
        for provider in (self.marker[1], "default-id"):
            with self.subTest(provider=provider), patch.dict(self.status["placement"], workspaceId=provider):
                self.refused()

    def test_workspace_identity_before_and_after_confirmation(self):
        del self.status["placement"]["workspaceId"]
        with patch.dict(self.status["placement"], confirmedAt="2026-01-01T00:00:00Z"):
            self.refused()
        self.check()
        self.assertEqual(self.status["placement"]["receipt"]["workspaceId"], "")

    def test_delayed_response_after_new_removal(self):
        def delayed(path, body):
            result = copy.deepcopy(self.post(path, body))
            if path == "/v1/verify":
                placement = self.status["placement"]
                del placement["receipt"]
                placement.update(phase="fenced", removalGeneration=4)
            return result

        with self.assertRaises(ValueError):
            self.check(delayed)
        self.assertEqual(self.calls.count("/v1/verify"), 1)

    def test_retry_rechecks_persisted_inventory(self):
        self.check()
        with closing(sqlite3.connect(self.database, isolation_level=None)) as db:
            db.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                          VALUES('late','workspace_member','new',X'00',2,2)""")
        with self.assertRaises(ValueError):
            self.check()
        self.assertEqual(self.calls.count("/v1/verify"), 1)

    def test_recheck_after_unchanged_inspection(self):
        def changed(path, body):
            result = self.post(path, body)
            if len(self.calls) == 2:
                (self.realm / "late-artifact").touch()
            return result
        with self.assertRaises(ValueError):
            self.check(changed)
        self.assertEqual(self.calls, ["/v1/inspect", "/v1/inspect"])

    def test_pinned_mutual_tls_and_wrong_server(self):
        directory = self.data.parent
        root = certificate("fixture")
        server, key = certificate("server", root, "127.0.0.1")
        client_key = ec.generate_private_key(ec.SECP256R1())
        leaf = (x509.CertificateBuilder().subject_name(x509.Name([x509.NameAttribute(
            x509.oid.NameOID.COMMON_NAME, "verifier")])).issuer_name(root[0].subject)
            .public_key(client_key.public_key()).serial_number(x509.random_serial_number())
            .not_valid_before(server.not_valid_before_utc).not_valid_after(server.not_valid_after_utc)
            .add_extension(x509.BasicConstraints(ca=False, path_length=None), True)
            .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.CLIENT_AUTH]), False)
            .sign(root[1], hashes.SHA256()))
        (directory / "ca.crt").write_text(pem(root[0]))
        for name, cert, secret in (("tls", leaf, client_key), ("server", server, key)):
            (directory / (name + ".crt")).write_text(pem(cert))
            (directory / (name + ".key")).write_bytes(secret.private_bytes(
                serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.minimum_version = ssl.TLSVersion.TLSv1_3
        context.load_cert_chain(directory / "server.crt", directory / "server.key")
        context.load_verify_locations(cafile=directory / "ca.crt")
        context.verify_mode = ssl.CERT_REQUIRED
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def handle(self):
                try:
                    super().handle()
                except ConnectionResetError:
                    # A mismatched server pin disconnects before the first request.
                    if hasattr(self, "command"):
                        raise

            def do_POST(self):
                result = fixture.post(self.path, json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(json.dumps(result).encode())

        with HTTPServer(("127.0.0.1", 0), Handler) as httpd:
            httpd.socket = context.wrap_socket(httpd.socket, server_side=True)
            thread = threading.Thread(target=httpd.serve_forever)
            thread.start()
            try:
                with patch.multiple(verifier, HOST="127.0.0.1", PORT=httpd.server_port, ROLE=directory):
                    with self.assertRaises(ValueError):
                        self.check(verifier.client("0" * 64))
                    self.assertEqual(self.calls, [])
                    self.check(verifier.client(server.fingerprint(hashes.SHA256()).hex()))
                    self.assertEqual(self.calls, ["/v1/inspect", "/v1/inspect", "/v1/verify", "/v1/inspect"])
            finally:
                httpd.shutdown()
                thread.join()

    def test_busy_missing_or_replaced_store(self):
        for folder in (self.data, self.realm):
            with worker.directory(folder) as fd:
                fcntl.flock(fd, fcntl.LOCK_EX)
                self.refused()
        (self.realm / "artifact").touch()
        self.refused()
        (self.realm / "artifact").unlink()
        with patch.object(verifier.runtime, "binding", return_value=self.disk | {"stateDiskID": "234"}):
            self.refused()
        self.database.unlink()
        self.refused()
        self.assertFalse(self.database.exists())

    def test_unexpected_grant_or_wrong_marker(self):
        with closing(sqlite3.connect(self.database, isolation_level=None)) as db:
            db.execute("""INSERT INTO objects(id,object_type,name,payload,created_at_ms,updated_at_ms)
                          VALUES('grant','workspace_member','unknown',X'00',1,1)""")
            self.refused()
            db.execute("DELETE FROM objects WHERE id='grant'")
            db.execute("UPDATE objects SET payload=X'01' WHERE id='stable-id'")
            self.refused()

    def test_wrong_scope_and_late_recheck(self):
        for field, value in (("workerId","beta"), ("realm","other"), ("workspaceName","other"), ("phase","active")):
            with patch.dict(self.status["placement"], {field: value}):
                self.refused()
        with patch.dict(self.status, {"removedAt": None}):
            self.refused()

        def advance(path, body):
            result = self.post(path, body)
            self.status["placement"]["removalGeneration"] += 1
            return result
        with self.assertRaises(ValueError):
            self.check(advance)
        self.assertNotIn("/v1/verify", self.calls)
