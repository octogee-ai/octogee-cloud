"""Check the public worker surface against the pinned OpenShell messages."""

from concurrent.futures import ThreadPoolExecutor
import tempfile
import threading
import unittest
from unittest import mock

import grpc
import openshell_pb2 as api
import workspace_runtime as runtime


class Filter(unittest.TestCase):
    def test_only_empty_workspaces(self):
        name = "ocw-123456789abcdef"
        labels = {"owner": name, "gateway": "shared-1", "epoch": "1", "placement": "a1"}
        create = api.CreateWorkspaceRequest(name=name, labels=labels)
        self.assertTrue(runtime.allowed("CreateWorkspace", create))
        create.labels["extra"] = "not-owned"
        self.assertFalse(runtime.allowed("CreateWorkspace", create))
        self.assertFalse(runtime.allowed("DeleteWorkspace", api.DeleteWorkspaceRequest(name="default")))
        self.assertFalse(
            runtime.allowed("DeleteWorkspace", api.DeleteWorkspaceRequest(name="inventory-marker"))
        )
        grant = api.AddWorkspaceMemberRequest(
            principal_subject="octo-session-" + "a" * 40, role=api.WORKSPACE_ROLE_USER
        )
        grant.workspace_scope.workspace = name
        self.assertTrue(runtime.allowed("AddWorkspaceMember", grant))
        grant.role = api.WORKSPACE_ROLE_ADMIN
        self.assertFalse(runtime.allowed("AddWorkspaceMember", grant))
        for method in (
            "CreateSandbox",
            "StartSandbox",
            "RevealSecret",
            "CreateProvider",
            "Exec",
            "CreateSandboxTemplate",
        ):
            self.assertNotIn(method, runtime.METHODS)
        self.assertEqual(len(runtime.METHODS), 9)

    def delete_handler(self, channel):
        handler = runtime.public_method("DeleteWorkspace", channel, "pin", "db", "identity")
        self.enterContext(mock.patch.object(runtime, "verify_inventory", return_value="identity"))
        cert = self.enterContext(mock.patch.object(runtime.x509, "load_pem_x509_certificate"))
        cert.return_value.fingerprint.return_value.hex.return_value = "pin"
        return handler

    def test_cancel_before_callback_registration(self):
        channel = mock.Mock()
        call = channel.unary_unary.return_value.future.return_value
        ctx = mock.Mock(spec=grpc.ServicerContext)
        ctx.auth_context.return_value = {"x509_pem_cert": [b"cert"]}
        ctx.time_remaining.return_value = 3
        ctx.is_active.return_value = True
        ctx.add_callback.return_value = False
        ctx.abort.side_effect = RuntimeError
        req = api.DeleteWorkspaceRequest(name="ocw-123456789abcdef")
        with self.assertRaises(RuntimeError):
            self.delete_handler(channel).unary_unary(req, ctx)
        call.cancel.assert_called_once_with()
        call.result.assert_not_called()
        self.assertEqual(ctx.abort.call_args.args[0], grpc.StatusCode.CANCELLED)

    def test_cancel_in_flight_workspace_mutation(self):
        # Exercise real cancellation in both directions on private Unix sockets.
        path = self.enterContext(tempfile.TemporaryDirectory(dir="/tmp"))
        executor = self.enterContext(ThreadPoolExecutor(max_workers=2))
        started, cancelled, released = threading.Event(), threading.Event(), threading.Event()

        def listen(name, handler):
            server = grpc.server(executor)
            methods = {"DeleteWorkspace": grpc.unary_unary_rpc_method_handler(handler)}
            server.add_generic_rpc_handlers(
                (grpc.method_handlers_generic_handler("openshell.v1.OpenShell", methods),)
            )
            address = f"unix:{path}/{name}.sock"
            self.assertTrue(server.add_insecure_port(address))
            server.start()
            self.addCleanup(lambda: server.stop(0).wait(3))
            return self.enterContext(grpc.insecure_channel(address))

        def mutation(raw, ctx):
            ctx.add_callback(cancelled.set)
            started.set()
            cancelled.wait(6)
            return b""

        channel = listen("gateway", mutation)
        handler = self.delete_handler(channel)

        def forward(raw, ctx):
            with mock.patch.object(ctx, "auth_context", return_value={"x509_pem_cert": [b"cert"]}):
                try:
                    return handler.unary_unary(handler.request_deserializer(raw), ctx)
                finally:
                    released.set()

        controller = listen("controller", forward)
        req = api.DeleteWorkspaceRequest(name="ocw-123456789abcdef")
        call = controller.unary_unary(runtime.PREFIX + "DeleteWorkspace").future(
            req.SerializeToString(), timeout=10
        )
        self.assertTrue(started.wait(2))
        self.assertTrue(call.cancel())
        self.assertTrue(cancelled.wait(2), "gateway RPC survived controller cancellation")
        self.assertTrue(released.wait(2), "worker handler still blocked")
