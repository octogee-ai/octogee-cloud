import express from "express";
import { durableGatewayRoot, isolatedGatewayRoot } from "@octogee/core-testing/admin-fleet-route-app";
import request from "supertest";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { installBearerUids } from "../../__tests__/helpers/user-bearer.js";

const { docs } = vi.hoisted(() => ({ docs: new Map<string, Record<string, unknown>>() }));

vi.mock("@octogee/core/identity/platform-state-store", async () => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  return { platformStateStore: createDocumentFixtureStore(docs) };
});

const { default: projectHomeRoutes } = await import("./project-home.js");

function seedWorkspace(slug: string, role: string = "user"): void {
  docs.set(`users/${slug}`, {
    mattermost: { userId: `mm-${slug}` },
    provisioning: { openclaw: { slug } },
  });
  docs.set(`users/${slug}/system/config`, { role });
  docs.set(`workspaces/${slug}`, {
    id: slug,
    ownerUid: slug,
    mattermost: { teamId: `team-${slug}` },
    gitea: { orgName: slug },
  });
}

function seedProject(workspace: string, slug: string, fields: Record<string, unknown> = {}): void {
  const path = `workspaces/${workspace}/projects/${slug}`;
  docs.set(path, { ownerUid: workspace, provisioningState: "active", giteaRepoName: slug, ...fields });
  docs.set(`${path}/channels/general`, { mattermost: { channelId: `mm-${slug}` } });
}

function app() {
  const server = express();
  server.use("/api/project-home", projectHomeRoutes);
  return server;
}

function projectHome() {
  return request(app()).get("/api/project-home").set("authorization", "Bearer alice");
}

beforeEach(() => {
  vi.stubEnv("PROJECT_HOME_ENABLED", "true");
  vi.stubEnv("MM_PUBLIC_URL", "https://chat.example.test");
  vi.stubEnv("GITEA_PUBLIC_URL", "https://git.example.test:8443");
  vi.stubEnv("MM_INTERNAL_URL", "http://chat.internal:8065");
  vi.stubEnv("GITEA_URL", "http://git.internal:3000");
  docs.clear();
  seedWorkspace("alice", "admin");
  seedWorkspace("beth");
  seedWorkspace("chris");
  installBearerUids(async (token) => token, (uid) => docs.get(`users/${uid}`) ?? null);
});

afterEach(() => vi.unstubAllEnvs());

describe("GET /api/project-home", () => {
  it("requires the feature to be enabled and the user to be authenticated", async () => {
    await request(app()).get("/api/project-home").expect(401).expect("Cache-Control", "no-store");
    vi.stubEnv("PROJECT_HOME_ENABLED", "");
    await projectHome().expect(404);
  });

  it("lists owned and joined projects and excludes unrelated projects even for an admin", async () => {
    seedProject("alice", "owned", { name: "Owned project", agent: { status: "ready", activationId: "private" } });
    seedProject("beth", "joined", { visibility: "private" });
    seedProject("chris", "other", { visibility: "public" });
    docs.set("workspaces/alice/projects/owned/members/alice", { id: "alice", role: "owner" });
    docs.set("workspaces/beth/projects/joined/members/alice", { id: "alice", role: "owner" });
    docs.set("workspaces/chris/members/alice", { role: "member", canonicalSource: "operator", canonicalState: "active" });

    await projectHome().expect(200, {
      workspaceSlug: "alice",
      canCreateProject: true,
      projects: [
        {
          workspaceSlug: "alice",
          projectSlug: "owned",
          name: "Owned project",
          role: "owner",
          canAddMember: true,
          readiness: "ready",
          agentReady: true,
          chatUrl: "https://chat.example.test/alice/channels/alice-proj-owned-general",
          gitUrl: "https://git.example.test:8443/alice/owned",
          gateway: null,
        },
        {
          workspaceSlug: "beth",
          projectSlug: "joined",
          name: "joined",
          role: "member",
          canAddMember: false,
          readiness: "ready",
          agentReady: false,
          chatUrl: "https://chat.example.test/beth/channels/beth-proj-joined-general",
          gitUrl: "https://git.example.test:8443/beth/joined",
          gateway: null,
        },
      ],
    });

    docs.delete("workspaces/beth/projects/joined/members/alice");
    const response = await projectHome().expect(200);
    expect(response.body.projects.map((project: { projectSlug: string }) => project.projectSlug)).toEqual(["owned"]);
  });

  it.each(["isolated", "shared"] as const)("uses the owner's current %s gateway configuration", async (gatewayClass) => {
    seedProject("alice", "owned");
    docs.set("users/alice", {
      mattermost: { userId: "mm-alice" },
      provisioning: { openclaw: { slug: "alice", gatewayId: "gw-alice" } },
    });
    docs.set("gateways/gw-alice", gatewayClass === "isolated"
      ? isolatedGatewayRoot("gw-alice", "alice", "alice", { builderAccess: { controlUiEnabled: true } })
      : durableGatewayRoot("gw-alice", { liveRelease: 1 }));
    const response = await projectHome().expect(200);
    expect(response.body.projects[0].gateway).toEqual({
      gatewayId: "gw-alice",
      gatewayClass,
      controlUiEligible: gatewayClass === "isolated",
      controlUiReady: false,
    });
  });

  it("folds lifecycle state into readiness without returning raw errors or stale links", async () => {
    seedProject("alice", "archive", { archived: true });
    seedProject("alice", "fail", { provisioningState: "failed", provisioningError: "http://internal/token/secret" });
    seedProject("alice", "pending", { provisioningState: "provisioning" });
    const response = await projectHome().expect(200);
    expect(response.body.projects).toMatchObject([
      { projectSlug: "archive", readiness: "unavailable", chatUrl: null, gitUrl: null, canAddMember: false },
      { projectSlug: "fail", readiness: "failed", chatUrl: null, gitUrl: null, canAddMember: false },
      { projectSlug: "pending", readiness: "provisioning", chatUrl: null, gitUrl: null, canAddMember: false },
    ]);
    expect(response.text).not.toContain("secret");
  });

  it("uses only valid configured public origins and rejects unsafe repository path segments", async () => {
    seedProject("alice", "owned", { giteaRepoName: ".." });
    let response = await projectHome().set("host", "untrusted.example.test").expect(200);
    expect(response.body.projects[0]).toMatchObject({
      chatUrl: "https://chat.example.test/alice/channels/alice-proj-owned-general",
      gitUrl: null,
    });

    seedProject("alice", "owned");
    vi.stubEnv("MM_PUBLIC_URL", undefined);
    vi.stubEnv("GITEA_PUBLIC_URL", "https://name:password@git.example.test");
    response = await projectHome().expect(200);
    expect(response.body.projects[0]).toMatchObject({ chatUrl: null, gitUrl: null });
  });
});
