"""Check the public worker surface against the pinned OpenShell messages."""

import unittest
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
