import express from "express";
import request from "supertest";
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";

import { gitHost } from "../lib/git-host.js";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { createInternalGiteaAdminRoutes, HELD_KEY_READ_TIMEOUT_MS, SERVICE_HELD_KEY_BUDGET_MS } from "../routes/internal/gitea-admin.js";
import { createLegacyProvisioning, type LegacyProvisioning } from "../lib/legacy-provisioning.js";
import type { UserProvisioning } from "@octogee/shared/types/provisioning-service";
import { createProvisioningServiceClient } from "@octogee/core/provisioning-service-client";
import { createGiteaGitHost } from "@octogee/core/git-host";
import { gatewayKeyTitle } from "@octogee/core/gitea-naming";
import type { MigrationClient } from "@octogee/core/fleet-migration-client";
import { runMigration, type MigrationRunnerDeps } from "@octogee/core/fleet-migration-runner";
import { logger } from "@octogee/core/http/logging";
import { MIGRATION_QUIESCE_TIMEOUT_MS } from "@octogee/shared/types/fleet-controller";

const mocks = vi.hoisted(() => ({
  docs: new Map<string, Record<string, unknown>>(),
}));

vi.mock("@octogee/core/identity/platform-state-store", async () => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  return { platformStateStore: createDocumentFixtureStore(mocks.docs) };
});

vi.mock("../lib/git-host.js", () => {
  const host = {
    releaseKey: vi.fn(async () => {}),
    registerKey: vi.fn(async () => {}),
    registerKeyUnlessHeld: vi.fn(async () => {}),
    holdsKey: vi.fn(async () => false),
    primaryKey: vi.fn(async () => "ssh-ed25519 OLD predecessor"),
    listKeys: vi.fn(async () => ["ssh-ed25519 OLD predecessor", "ssh-ed25519 KEY octogee"]),
    ensureOwner: vi.fn(async () => {}),
    ensureRepo: vi.fn(async () => {}),
    repoExists: vi.fn(async () => true),
    archiveRepo: vi.fn(async () => {}),
  };
  return { gitHost: () => host };
});

const projectProvisioning = vi.hoisted(() => ({
  ensureProjectGiteaRepo: vi.fn(async () => ({ created: true, repositoryId: 42 })),
  deleteProjectGiteaRepo: vi.fn(async () => {}),
}));

vi.mock("../routes/projects/provisioning.js", () => ({
  ensureProjectGiteaRepo: (...args: unknown[]) => projectProvisioning.ensureProjectGiteaRepo(...args),
  deleteProjectGiteaRepo: (...args: unknown[]) => projectProvisioning.deleteProjectGiteaRepo(...args),
  ProjectRepoProvisioningError: class ProjectRepoProvisioningError extends Error {},
}));

function app(
  boundGatewayId: string | null = "walter",
  podGatewayId: string | null = "walter",
  legacyProvisioning: LegacyProvisioning | null = null,
  podName: string = `octogee-gateway-${podGatewayId}-5bc5949d46-p946t`,
) {
  const a = express();
  a.use(express.json());
  if (boundGatewayId) {
    a.use((req, _res, next) => {
      req.boundTenant = {
        kind: "gateway",
        gatewayId: boundGatewayId,
        ownerUid: `owner-${boundGatewayId}`,
        ...(podGatewayId
          ? { podName }
          : {}),
      };
      next();
    });
  }
  a.use("/internal/gitea", createInternalGiteaAdminRoutes({ legacyProvisioning }));
  return a;
}

function isolatedGateway(overrides: Record<string, unknown> = {}) {
  return {
    gatewayId: "walter",
    createdAt: 1,
    createdBy: "admin",
    updatedAt: 2,
    updatedBy: "admin",
    latestRelease: 2,
    desiredRelease: 2,
    liveRelease: 1,
    desiredStatus: "running",
    configSchemaVersion: 1,
    profile: "isolated",
    gatewayClass: "isolated",
    imageProfile: "isolated",
    sizingTier: null,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: "octogee-gw-walter",
    serviceAccount: null,
    builderAccess: null,
    ownerUid: "owner-walter",
    builderSlug: "acme",
    modelBrokerLimits: null,
    preemption: null,
    ...overrides,
  };
}

function sharedGateway() {
  return isolatedGateway({ profile: "shared", gatewayClass: "shared", imageProfile: "shared", ownerUid: null, builderSlug: null });
}

function assignUser(slug: string, gatewayId: string) {
  mocks.docs.set(`users/uid-${slug}`, {
    username: slug,
    provisioning: { openclaw: { slug, gatewayId } },
  });
}

function seedRunningMigration(uid: string, toGatewayId: string) {
  mocks.docs.set("glmOperations/op-1", {
    kind: "migrate-user",
    status: "running",
    gatewayId: toGatewayId,
    inputUid: uid,
    input: { uid, toGatewayId },
    createdBy: "admin",
    createdAt: 1,
    updatedAt: 1,
  });
}

function authed(req: request.Test) {
  // Auth is the gateway tenant-binding injected by app(); the legacy
  // internal-service-key is retired.
  return req;
}

const WALTER_KEY_OWNER = "walter/octogee-gateway-walter-5bc5949d46-p946t";

function gitReadyResource(): UserProvisioning {
  return {
    uid: "uid-acme",
    generation: 1,
    resourceVersion: "3",
    sourceRevision: "1",
    spec: {
      slug: "acme",
      displayName: { first: "Ada", last: "Acme" },
      email: "ada@example.test",
      avatarUrl: null,
      chat: { teamDisplayName: "Ada", defaultAgent: { enabled: true } },
      git: { repositories: ["workspace", "project-coaches"], systemConfigRepository: true },
      agentIds: ["octogee-acme-coach"],
    },
    status: {
      observedGeneration: 1,
      conditions: [{ type: "GitReady", status: "True", reason: "Converged", message: "", lastTransitionTime: "2026-11-16T10:00:00Z", observedGeneration: 1 }],
      outputs: { credentials: [] },
      work: { state: "idle", attempts: 1, nextAttemptAt: null, lastAttemptAt: null },
    },
  };
}

function fakeGitea() {
  const held: Array<{ id: number; title: string; key: string }> = [];
  let nextId = 1;
  const fetch: typeof globalThis.fetch = async (input, init) => {
    const url = new URL(String(input));
    const path = url.pathname.replace(/^\/api\/v1/, "");
    const method = init?.method ?? "GET";
    if (method === "POST" && path === "/admin/users") return Response.json({ message: "user already exists" }, { status: 422 });
    if (method === "GET" && path === "/users/ws-acme/keys") return Response.json(held);
    if (method === "POST" && path === "/admin/users/ws-acme/keys") {
      const body = JSON.parse(String(init?.body)) as { title: string; key: string };
      held.push({ id: nextId++, ...body });
      return Response.json(held.at(-1), { status: 201 });
    }
    const deleted = /^\/admin\/users\/ws-acme\/keys\/(\d+)$/.exec(path);
    if (method === "DELETE" && deleted) {
      const index = held.findIndex((key) => key.id === Number(deleted[1]));
      if (index < 0) return new Response(null, { status: 404 });
      held.splice(index, 1);
      return new Response(null, { status: 204 });
    }
    throw new Error(`unexpected git host request ${method} ${path}`);
  };
  return { fetch, keys: () => held.map((key) => key.key) };
}

describe("internal gitea-admin route", () => {
  beforeEach(() => {
    process.env.GATEWAY_ID = "walter";
    vi.clearAllMocks();
    mocks.docs.clear();
    assignUser("acme", "walter");
    vi.spyOn(platformStateStore.users.records, "listByGateway");
    vi.spyOn(platformStateStore.users.records, "findBySlug");
    vi.spyOn(platformStateStore.journal.operations, "listForUid");
    projectProvisioning.ensureProjectGiteaRepo.mockReset().mockResolvedValue({ created: true, repositoryId: 42 });
    projectProvisioning.deleteProjectGiteaRepo.mockReset().mockResolvedValue(undefined);
  });

  it("rejects requests without a bound gateway identity (401)", async () => {
    const res = await request(app(null)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "k" });
    expect(res.status).toBe(401);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("ensure-user → 204 and calls the lib with slug + pubKey", async () => {
    const res = await authed(
      request(app()).post("/internal/gitea/ensure-user"),
    ).send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });
    expect(res.status).toBe(204);
    expect(platformStateStore.users.records.listByGateway).toHaveBeenCalledWith("walter");
    expect(gitHost().registerKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 AAA",
      WALTER_KEY_OWNER,
    );
  });

  it("release-user-key removes only the authenticated gateway pod's submitted key", async () => {
    const res = await authed(
      request(app()).post("/internal/gitea/release-user-key"),
    ).send({ slug: "acme", pubKey: "ssh-ed25519 OLD predecessor" });
    expect(res.status).toBe(204);
    expect(gitHost().releaseKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 OLD predecessor",
      WALTER_KEY_OWNER,
    );
  });

  it("lets a predecessor pod release only its owner-bound key after cutover", async () => {
    const res = await authed(
      request(app()).post("/internal/gitea/release-user-key"),
    ).send({ slug: "acme", pubKey: "ssh-ed25519 OLD predecessor" });

    expect(res.status).toBe(204);
    expect(platformStateStore.users.records.listByGateway).not.toHaveBeenCalled();
    expect(gitHost().releaseKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 OLD predecessor",
      WALTER_KEY_OWNER,
    );
  });

  it("uses the bound gateway identity from octogee-api TokenReview instead of GATEWAY_ID env", async () => {
    delete process.env.GATEWAY_ID;
    delete process.env.INTERNAL_SERVICE_KEY;

    const res = await request(app("walter"))
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(platformStateStore.users.records.listByGateway).toHaveBeenCalledWith("walter");
    expect(gitHost().registerKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 AAA",
      WALTER_KEY_OWNER,
    );
  });

  it("ensure-user registers a key the marker says the service holds on the git host, logs it and tells the gateway to drop the marker, without the service", async () => {
    const warned = vi.spyOn(logger, "warn").mockImplementation(() => {});

    const res = await request(app()).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAA", serviceHolder: WALTER_KEY_OWNER });

    expect(res.status).toBe(200);
    expect(res.body).toEqual({ registeredOn: "git-host" });
    expect(gitHost().registerKey).toHaveBeenCalledWith("acme", "ssh-ed25519 AAA", WALTER_KEY_OWNER);
    expect(warned).toHaveBeenCalledWith(expect.stringContaining("not configured"), expect.objectContaining({ slug: "acme" }));
  });

  it("denies Git restoration prerequisites on a held destination before signed dispatch", async () => {
    assignUser("acme", "source");
    mocks.docs.set("gateways/walter", isolatedGateway({ ownerUid: "uid-acme" }));
    mocks.docs.set("glmGateways/walter", { docKind: "runtime", gatewayId: "walter", runtime: "gce-vm", release: 1, lifecycle: "provisioning", vmHome: {
      durableRebuildCandidate: { phase: "preparing", uid: "uid-acme", sourceGatewayId: "source", sourceAssignmentEpoch: 1,
        targetRelease: { release: 1, openclawSourceSha: "a".repeat(40), payloadHash: "b".repeat(64) } },
    } });
    const router = app("walter", "walter", null, "octogee-gateway-walter-vm-41");
    await request(router).get("/internal/gitea/user-pubkeys").query({ slug: "acme" }).expect(403);
    expect(gitHost().listKeys).not.toHaveBeenCalled();
  });

  it("ensure-user → 403 when slug is not assigned to this gateway, before touching Gitea", async () => {
    const res = await authed(
      request(app()).post("/internal/gitea/ensure-user"),
    ).send({ slug: "victim", pubKey: "ssh-ed25519 AAA" });
    expect(res.status).toBe(403);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("allows the target gateway during a running inbound user migration", async () => {
    assignUser("acme", "other-gateway");
    seedRunningMigration("uid-acme", "walter");

    const res = await authed(
      request(app()).get("/internal/gitea/user-pubkey").query({ slug: "acme" }),
    );

    expect(res.status).toBe(200);
    expect(platformStateStore.journal.operations.listForUid).toHaveBeenCalledWith("uid-acme", {
      kind: "migrate-user",
      statuses: ["running"],
    });
    expect(gitHost().primaryKey).toHaveBeenCalledWith("acme");
  });

  it("allows the authenticated stable gateway pod to bootstrap its configured user", async () => {
    mocks.docs.delete("users/uid-acme");
    mocks.docs.set("gateways/walter", isolatedGateway());

    const res = await authed(
      request(app()).post("/internal/gitea/ensure-user"),
    ).send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(gitHost().registerKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 AAA",
      WALTER_KEY_OWNER,
    );
  });

  it("leaves the key of a user another gateway serves with that gateway when the configured gateway boots", async () => {
    assignUser("acme", "shared-1");
    mocks.docs.set("gateways/walter", isolatedGateway());

    const res = await request(app())
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
    expect(gitHost().registerKeyUnlessHeld).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 AAA",
      WALTER_KEY_OWNER,
    );
  });

  it("lets the configured gateway claim the key once an inbound migration targets it", async () => {
    assignUser("acme", "shared-1");
    mocks.docs.set("gateways/walter", isolatedGateway());
    seedRunningMigration("uid-acme", "walter");

    const res = await request(app())
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(gitHost().registerKeyUnlessHeld).not.toHaveBeenCalled();
    expect(gitHost().registerKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 AAA",
      WALTER_KEY_OWNER,
    );
  });

  it("denies a pod outside the gateway's own Deployment from bootstrapping the configured user", async () => {
    mocks.docs.delete("users/uid-acme");
    mocks.docs.set("gateways/walter", isolatedGateway());

    const res = await request(app("walter", "other"))
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(403);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("allows the initial stable pod before the gateway has a live release", async () => {
    mocks.docs.delete("users/uid-acme");
    mocks.docs.set("gateways/walter", isolatedGateway({
      latestRelease: 1,
      desiredRelease: 1,
      liveRelease: null,
      liveRevisionId: null,
      trafficRevisionId: null,
    }));

    const res = await request(app("walter", "walter"))
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(gitHost().registerKey).toHaveBeenCalledWith(
      "acme",
      "ssh-ed25519 AAA",
      WALTER_KEY_OWNER,
    );
  });

  it("denies bootstrap without an authenticated pod identity", async () => {
    mocks.docs.delete("users/uid-acme");
    mocks.docs.set("gateways/walter", isolatedGateway());

    const res = await request(app("walter", null))
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(403);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it.each([
    { desiredStatus: "paused" },
    { desiredStatus: "draining" },
    { desiredStatus: "retired" },
    { retireAfter: 10 },
    { retirementClaim: { operationId: "retire-1", version: 1 } },
  ])("denies configured-user bootstrap after lifecycle revocation: %o", async (override) => {
    mocks.docs.delete("users/uid-acme");
    mocks.docs.set("gateways/walter", isolatedGateway(override));

    const res = await request(app())
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(403);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("denies unassigned slugs when no inbound migration targets this gateway", async () => {
    assignUser("acme", "other-gateway");
    seedRunningMigration("uid-acme", "third-gateway");

    const res = await authed(
      request(app()).get("/internal/gitea/user-pubkey").query({ slug: "acme" }),
    );

    expect(res.status).toBe(403);
    expect(platformStateStore.journal.operations.listForUid).toHaveBeenCalledWith("uid-acme", {
      kind: "migrate-user",
      statuses: ["running"],
    });
    expect(gitHost().primaryKey).not.toHaveBeenCalled();
  });

  it("ensure-user → 502 when assignment lookup fails, before touching Gitea", async () => {
    vi.mocked(platformStateStore.users.records.listByGateway).mockRejectedValueOnce(new Error("firestore down"));
    const res = await authed(
      request(app()).post("/internal/gitea/ensure-user"),
    ).send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });
    expect(res.status).toBe(502);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("ensure-user → 400 when pubKey missing", async () => {
    const res = await authed(request(app()).post("/internal/gitea/ensure-user")).send({ slug: "acme" });
    expect(res.status).toBe(400);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("user-pubkey keeps the singular response for a predecessor image during a roll", async () => {
    const res = await authed(request(app()).get("/internal/gitea/user-pubkey").query({ slug: "acme" }));
    expect(res.status).toBe(200);
    expect(res.body).toEqual({ pubKey: "ssh-ed25519 OLD predecessor" });
    expect(gitHost().primaryKey).toHaveBeenCalledWith("acme");
  });

  it("user-pubkey → 200 { pubKey: null } when no managed key exists", async () => {
    vi.mocked(gitHost().primaryKey).mockResolvedValueOnce(null);
    const res = await authed(request(app()).get("/internal/gitea/user-pubkey").query({ slug: "acme" }));
    expect(res.status).toBe(200);
    expect(res.body).toEqual({ pubKey: null });
  });

  it("user-pubkeys → 200 { pubKeys } for surge-safe membership checks", async () => {
    const res = await authed(request(app()).get("/internal/gitea/user-pubkeys").query({ slug: "acme" }));
    expect(res.status).toBe(200);
    expect(res.body).toEqual({
      pubKeys: ["ssh-ed25519 OLD predecessor", "ssh-ed25519 KEY octogee"],
    });
    expect(gitHost().listKeys).toHaveBeenCalledWith("acme");
  });

  it("ensure-org → 204 and calls the lib with slug", async () => {
    const res = await authed(request(app()).post("/internal/gitea/ensure-org")).send({ slug: "acme" });
    expect(res.status).toBe(204);
    expect(gitHost().ensureOwner).toHaveBeenCalledWith("acme");
  });

  it("ensure-workspace-repo → 204", async () => {
    const res = await authed(request(app()).post("/internal/gitea/ensure-workspace-repo")).send({ slug: "acme" });
    expect(res.status).toBe(204);
    expect(gitHost().ensureRepo).toHaveBeenCalledWith("acme", { kind: "workspace" });
  });

  it("ensure-system-config-repo → 204", async () => {
    const res = await authed(request(app()).post("/internal/gitea/ensure-system-config-repo")).send({ slug: "acme" });
    expect(res.status).toBe(204);
    expect(gitHost().ensureRepo).toHaveBeenCalledWith("acme", { kind: "system-config" });
  });

  it("provisions the private agent repository only through its owner-scoped route", async () => {
    const server = request(app());
    const denied = await authed(server.post("/internal/gitea/ensure-project-coach-repo")).send({ slug: "other" });
    expect(denied.status).toBe(403);
    const ordinary = await authed(server.post("/internal/gitea/ensure-project-repo")).send({ slug: "acme", projectName: "project_coaches" });
    expect(ordinary.status).toBe(400);
    const allowed = await authed(server.post("/internal/gitea/ensure-project-coach-repo")).send({ slug: "acme" });
    expect(allowed.status).toBe(204);
    expect(gitHost().ensureRepo).toHaveBeenCalledExactlyOnceWith("acme", { kind: "project-coaches" });
  });

  it("ensure-project-repo → 204 with slug + projectName", async () => {
    const res = await authed(request(app()).post("/internal/gitea/ensure-project-repo")).send({
      slug: "acme",
      projectName: "mygame",
    });
    expect(res.status).toBe(204);
    expect(gitHost().ensureRepo).toHaveBeenCalledWith("acme", { kind: "project", projectSlug: "mygame" });
  });

  it("provision-project-repo seeds through the assigned gateway's API broker", async () => {
    const input = {
      workspaceId: "acme",
      slug: "mygame",
      name: "My game",
      tagline: "Ship it",
      projectType: "web",
      visibility: "private",
      recipe: "vite-static",
    };
    const res = await authed(request(app()).post("/internal/gitea/provision-project-repo")).send(input);

    expect(res.status).toBe(200);
    expect(res.body).toEqual({ created: true, repositoryId: 42 });
    expect(projectProvisioning.ensureProjectGiteaRepo).toHaveBeenCalledWith({ ...input, githubBacked: false });
  });

  it("provision-project-repo resolves the type default when a pre-recipe sender omits it", async () => {
    const res = await authed(request(app()).post("/internal/gitea/provision-project-repo")).send({
      workspaceId: "acme",
      slug: "mygame",
      name: "My game",
      tagline: "Ship it",
      projectType: "game",
      visibility: "private",
    });

    expect(res.status).toBe(200);
    expect(projectProvisioning.ensureProjectGiteaRepo).toHaveBeenCalledWith(
      expect.objectContaining({ projectType: "game", recipe: "vite-static" }),
    );
  });

  it("provision-project-repo → 400 on a recipe outside the catalog, before touching Gitea", async () => {
    const res = await authed(request(app()).post("/internal/gitea/provision-project-repo")).send({
      workspaceId: "acme",
      slug: "mygame",
      name: "My game",
      tagline: "Ship it",
      projectType: "game",
      visibility: "private",
      recipe: "node-service",
    });

    expect(res.status).toBe(400);
    expect(res.body.error).toMatch(/static-site, vite-static, astro-static/);
    expect(projectProvisioning.ensureProjectGiteaRepo).not.toHaveBeenCalled();
  });

  it("provision-project-repo passes the product's starter files through to the seed", async () => {
    const starterFiles = [
      { path: "package.json", content: "{}\n" },
      { path: "assets/icon.png", content: "iVBORw0=", encoding: "base64" },
    ];
    const res = await authed(request(app()).post("/internal/gitea/provision-project-repo")).send({
      workspaceId: "acme",
      slug: "mygame",
      name: "My game",
      tagline: "Ship it",
      projectType: null,
      visibility: "private",
      recipe: "vite-static",
      starterFiles,
    });

    expect(res.status).toBe(200);
    expect(projectProvisioning.ensureProjectGiteaRepo).toHaveBeenCalledWith(
      expect.objectContaining({ slug: "mygame", starterFiles }),
    );
  });

  it.each([
    ["an absolute path", [{ path: "/etc/passwd", content: "x" }]],
    ["a parent segment", [{ path: "src/../../x", content: "x" }]],
    ["a .git path", [{ path: ".git/config", content: "x" }]],
    ["a file listed twice", [{ path: "a.txt", content: "x" }, { path: "a.txt", content: "y" }]],
    ["a list that is not a list", { path: "a.txt", content: "x" }],
  ])("provision-project-repo → 400 on starter files with %s, before touching Gitea", async (_case, starterFiles) => {
    const res = await authed(request(app()).post("/internal/gitea/provision-project-repo")).send({
      workspaceId: "acme",
      slug: "mygame",
      name: "My game",
      tagline: "Ship it",
      projectType: null,
      visibility: "private",
      recipe: "vite-static",
      starterFiles,
    });

    expect(res.status).toBe(400);
    expect(res.body.error).toEqual(expect.any(String));
    expect(projectProvisioning.ensureProjectGiteaRepo).not.toHaveBeenCalled();
  });

  it("delete-project-repo is scoped to the assigned workspace", async () => {
    const res = await authed(request(app()).post("/internal/gitea/delete-project-repo")).send({
      workspaceId: "acme",
      slug: "mygame",
    });

    expect(res.status).toBe(204);
    expect(projectProvisioning.deleteProjectGiteaRepo).toHaveBeenCalledWith({
      workspaceId: "acme",
      slug: "mygame",
    });
  });

  it("repo-exists → 200 { exists }", async () => {
    const res = await authed(request(app()).get("/internal/gitea/repo-exists").query({ org: "acme", repo: "workspace" }));
    expect(res.status).toBe(200);
    expect(res.body).toEqual({ exists: true });
    expect(gitHost().repoExists).toHaveBeenCalledWith({ owner: "acme", repo: "workspace" });
  });

  it("repo-exists accepts only the fixed system_config repo underscore exception", async () => {
    const ok = await authed(request(app()).get("/internal/gitea/repo-exists").query({ org: "acme", repo: "system_config" }));
    expect(ok.status).toBe(200);
    expect(gitHost().repoExists).toHaveBeenCalledWith({ owner: "acme", repo: "system_config" });

    const bad = await authed(request(app()).get("/internal/gitea/repo-exists").query({ org: "acme", repo: "not_config" }));
    expect(bad.status).toBe(400);
  });

  it("archive-repo → 204 with org + repo", async () => {
    const res = await authed(request(app()).post("/internal/gitea/archive-repo")).send({ org: "acme", repo: "workspace" });
    expect(res.status).toBe(204);
    expect(gitHost().archiveRepo).toHaveBeenCalledWith({ owner: "acme", repo: "workspace" });
  });

  it("archive-repo → 403 when org is not assigned to this gateway, before touching Gitea", async () => {
    const res = await authed(request(app()).post("/internal/gitea/archive-repo")).send({ org: "victim", repo: "workspace" });
    expect(res.status).toBe(403);
    expect(gitHost().archiveRepo).not.toHaveBeenCalled();
  });

  it("→ 502 when the lib throws (fail loud, no silent success)", async () => {
    vi.mocked(gitHost().registerKey).mockRejectedValueOnce(new Error("gitea down"));
    const res = await authed(request(app()).post("/internal/gitea/ensure-user")).send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });
    expect(res.status).toBe(502);
    expect(res.body.error).toMatch(/gitea down/);
  });

  it("rejects path-traversal / malformed slug with 400 — never reaches the admin lib", async () => {
    for (const slug of ["../admin", "ws/../../x", "Acme", "a b", ""]) {
      const res = await authed(request(app()).post("/internal/gitea/ensure-user")).send({ slug, pubKey: "ssh-ed25519 AAA" });
      expect(res.status, `slug=${JSON.stringify(slug)}`).toBe(400);
    }
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("rejects a non-SSH pubKey with 400", async () => {
    const res = await authed(request(app()).post("/internal/gitea/ensure-user")).send({ slug: "acme", pubKey: "not-a-key" });
    expect(res.status).toBe(400);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
  });

  it("rejects malformed projectName / org / repo with 400", async () => {
    const r1 = await authed(request(app()).post("/internal/gitea/ensure-project-repo")).send({ slug: "acme", projectName: "../x" });
    expect(r1.status).toBe(400);
    const r2 = await authed(request(app()).get("/internal/gitea/repo-exists").query({ org: "acme", repo: "a/b" }));
    expect(r2.status).toBe(400);
    const r3 = await authed(request(app()).post("/internal/gitea/archive-repo")).send({ org: "../etc", repo: "workspace" });
    expect(r3.status).toBe(400);
    expect(gitHost().ensureRepo).not.toHaveBeenCalled();
    expect(gitHost().repoExists).not.toHaveBeenCalled();
    expect(gitHost().archiveRepo).not.toHaveBeenCalled();
  });
});

describe("internal gitea-admin ensure-user for a key the calling pod already holds", () => {
  const KEY = "ssh-ed25519 AAAAHELD octogee-acme@gateway";
  const OWN_TITLE = gatewayKeyTitle(WALTER_KEY_OWNER);
  const OTHER_POD_TITLE = gatewayKeyTitle("walter/octogee-gateway-walter-5bc5949d46-other");

  type GitHostKeys = ReadonlyArray<{ title: string; key: string }> | "no-account" | "unreadable" | "unanswered";

  function gitHostHolding(keys: GitHostKeys): string[] {
    const requests: string[] = [];
    const fetch: typeof globalThis.fetch = async (input, init) => {
      const path = new URL(String(input)).pathname.replace(/^\/api\/v1/, "");
      const method = init?.method ?? "GET";
      requests.push(`${method} ${path}`);
      if (method !== "GET" || path !== "/users/ws-acme/keys") throw new Error(`unexpected git host request ${method} ${path}`);
      if (keys === "no-account") return Response.json({ message: "user does not exist" }, { status: 404 });
      if (keys === "unreadable") return Response.json({ message: "database is locked" }, { status: 500 });
      if (keys === "unanswered") {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener("abort", () => reject(init.signal?.reason));
        });
      }
      return Response.json(keys.map((held, index) => ({ id: index + 1, ...held })));
    };
    vi.mocked(gitHost().holdsKey).mockImplementation(
      createGiteaGitHost({ apiBaseUrl: "http://gitea.invalid/api/v1", token: () => "token", fetch }).holdsKey,
    );
    return requests;
  }

  function serviceWithoutTheUser(git: LegacyProvisioning["git"] = async () => ({ ready: false, reason: "NotProvisioned", retryAfterSeconds: 5 })): LegacyProvisioning {
    const unread = (what: string) => vi.fn(async () => {
      throw new Error(`${what} is not read by ensure-user`);
    });
    return {
      chat: unread("chat"),
      git: vi.fn(git),
      agentChatToken: unread("the agent chat token"),
      gitKey: unread("the service's git key"),
      releaseGitKey: unread("the service's git key"),
    };
  }

  function unreachableService() {
    const fetch = vi.fn<typeof globalThis.fetch>(async () => {
      throw new TypeError("fetch failed");
    });
    const client = createProvisioningServiceClient({
      baseUrl: "http://provisioning.invalid",
      tokenPath: "/token",
      readToken: async () => "token",
      fetch,
      retry: { attempts: 1, baseDelayMs: 0, maxDelayMs: 0 },
    });
    return { provisioning: createLegacyProvisioning({ client }), fetch };
  }

  function ensureUser(provisioning: LegacyProvisioning | null, pubKey = KEY, serviceHolder?: string) {
    return request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey, ...(serviceHolder === undefined ? {} : { serviceHolder }) });
  }

  function expectNothingRegistered() {
    expect(gitHost().registerKey).not.toHaveBeenCalled();
    expect(gitHost().registerKeyUnlessHeld).not.toHaveBeenCalled();
  }

  beforeEach(() => {
    vi.clearAllMocks();
    mocks.docs.clear();
    assignUser("acme", "walter");
    mocks.docs.set("gateways/walter", sharedGateway());
    vi.spyOn(logger, "error").mockImplementation(() => {});
    vi.spyOn(logger, "warn").mockImplementation(() => {});
  });

  afterEach(() => {
    vi.mocked(gitHost().holdsKey).mockReset();
    vi.mocked(gitHost().holdsKey).mockImplementation(async () => false);
    vi.restoreAllMocks();
  });

  it("answers 204 while the service has no resource for the user, without asking the service or writing to the git host", async () => {
    const requests = gitHostHolding([{ title: OWN_TITLE, key: "ssh-ed25519 AAAAHELD stored-comment" }]);
    const logged = vi.spyOn(logger, "info").mockImplementation(() => {});
    const provisioning = serviceWithoutTheUser();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(204);
    expect(res.body).toEqual({});
    expect(provisioning.git).not.toHaveBeenCalled();
    expect(requests).toEqual(["GET /users/ws-acme/keys"]);
    expectNothingRegistered();
    expect(logged).toHaveBeenCalledWith(expect.stringContaining("already registered"), { slug: "acme", holder: WALTER_KEY_OWNER });
  });

  it("answers 204 while the service is unreachable, without sending it a request", async () => {
    gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
    const { provisioning, fetch } = unreachableService();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(204);
    expect(fetch).not.toHaveBeenCalled();
    expectNothingRegistered();
  });

  it("answers 204 for a standby pod that already holds the key", async () => {
    assignUser("acme", "shared-1");
    mocks.docs.set("gateways/walter", isolatedGateway());
    gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
    const provisioning = serviceWithoutTheUser();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(204);
    expect(provisioning.git).not.toHaveBeenCalled();
    expectNothingRegistered();
  });

  it("refuses a pod the user is not assigned to before reading the key, even when that pod's title carries it", async () => {
    assignUser("acme", "shared-1");
    const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
    const provisioning = serviceWithoutTheUser();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(403);
    expect(res.body).toEqual({ error: "slug is not assigned to this gateway" });
    expect(gitHost().holdsKey).not.toHaveBeenCalled();
    expect(requests).toEqual([]);
    expect(provisioning.git).not.toHaveBeenCalled();
    expectNothingRegistered();
  });

  it.each<[string, GitHostKeys]>([
    ["the pod's title carries different key material", [{ title: OWN_TITLE, key: "ssh-ed25519 AAAAOTHER octogee-acme@gateway" }]],
    ["the key is registered under another pod's title", [{ title: OTHER_POD_TITLE, key: KEY }]],
    ["the key is registered under the title shared by all gateways", [{ title: "octogee-gateway", key: KEY }]],
    ["the account has no key", []],
    ["the account does not exist", "no-account"],
    ["the git host cannot list the account's keys", "unreadable"],
  ])("waits for the service as before when %s", async (_case, keys) => {
    const requests = gitHostHolding(keys);
    const provisioning = serviceWithoutTheUser();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(503);
    expect(res.headers["retry-after"]).toBe("5");
    expect(res.body).toEqual({ error: "provisioning_pending", reason: "NotProvisioned" });
    expect(provisioning.git).toHaveBeenCalledExactlyOnceWith("uid-acme", null, expect.objectContaining({ signal: expect.any(AbortSignal) }));
    expect(requests).toEqual(["GET /users/ws-acme/keys"]);
    expectNothingRegistered();
  });

  it("answers the unreachable service's 503 as before for a key the pod does not hold", async () => {
    gitHostHolding([{ title: OTHER_POD_TITLE, key: KEY }]);
    const { provisioning, fetch } = unreachableService();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(503);
    expect(res.body).toEqual({ error: "provisioning_pending", reason: "ProvisioningServiceUnavailable" });
    expect(fetch).toHaveBeenCalled();
    expectNothingRegistered();
  });

  it("logs a failed key read and registers through the service's gate as before", async () => {
    gitHostHolding("unreadable");
    const provisioning = serviceWithoutTheUser(async () => ({ ready: true, value: undefined }));

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(204);
    expect(logger.warn).toHaveBeenCalledWith(
      expect.stringContaining("could not read"),
      expect.objectContaining({ slug: "acme", holder: WALTER_KEY_OWNER, err: expect.objectContaining({ message: expect.stringContaining("list-keys failed: 500") }) }),
    );
    expect(provisioning.git).toHaveBeenCalledOnce();
    expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
  });

  it("stops waiting for a git host that does not answer the key listing, logs it and answers the service's 503", async () => {
    const requests = gitHostHolding("unanswered");
    const timeout = AbortSignal.timeout.bind(AbortSignal);
    const bound = vi.spyOn(AbortSignal, "timeout").mockImplementationOnce(() => timeout(1));
    const provisioning = serviceWithoutTheUser();

    const res = await ensureUser(provisioning);

    expect(res.status).toBe(503);
    expect(res.headers["retry-after"]).toBe("5");
    expect(res.body).toEqual({ error: "provisioning_pending", reason: "NotProvisioned" });
    expect(bound.mock.calls[0]).toEqual([5_000]);
    expect(requests).toEqual(["GET /users/ws-acme/keys"]);
    expect(logger.warn).toHaveBeenCalledWith(
      expect.stringContaining("could not read"),
      expect.objectContaining({ slug: "acme", holder: WALTER_KEY_OWNER, err: expect.objectContaining({ name: "TimeoutError" }) }),
    );
    expect(provisioning.git).toHaveBeenCalledOnce();
    expectNothingRegistered();
  });

  it("registers without reading the key first when the provisioning service is not configured", async () => {
    const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);

    const res = await ensureUser(null);

    expect(res.status).toBe(204);
    expect(requests).toEqual([]);
    expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
  });

  describe("a user move while the service has no resource for the user", () => {
    function sourceGatewayRegistersKey(provisioning: LegacyProvisioning, serviceHolder?: string) {
      return async (step: string) => {
        const res = await ensureUser(provisioning, KEY, serviceHolder);
        if (res.status >= 300) throw new Error(`${step} failed: gitea-broker POST /internal/gitea/ensure-user → ${res.status} ${JSON.stringify(res.body)}`);
        if (res.body.registeredOn !== undefined) throw new Error(`${step} told the gateway to drop its marker`);
      };
    }

    function moveWhoseFinalCopyFails(provisioning: LegacyProvisioning, serviceHolder?: string) {
      const registerKey = sourceGatewayRegistersKey(provisioning, serviceHolder);
      const reports: string[] = [];
      const assignmentStates: string[] = [];
      const client = {
        abortImport: vi.fn(async () => undefined),
        scheduler: vi.fn(),
        schedules: vi.fn(async (schedules: { migrationId: string; slug: string; op: string }) => ({
          migrationId: schedules.migrationId, slug: schedules.slug, op: schedules.op, records: [], skipped: [], removed: 0, created: 0, existing: 0, failed: [],
        })),
        quiesce: vi.fn(async ({ migrationId, slug }) => ({ migrationId, slug, drained: true, runningCount: 0 })),
        flushGateway: vi.fn(async ({ migrationId, slug }) => {
          await registerKey("flush");
          return { migrationId, slug, ok: true, durationMs: 1, steps: [] };
        }),
        resume: vi.fn(async () => registerKey("resume")),
        transferState: vi.fn(async ({ migrationId, slug, mode }) => {
          if (mode === "final") throw new Error("the target refused the final copy");
          return { migrationId, slug, imported: true };
        }),
        verifyTarget: vi.fn(),
        restoreTarget: vi.fn(),
        unmount: vi.fn(async ({ migrationId, slug }) => ({ migrationId, slug, unmounted: true })),
      } as unknown as MigrationClient;
      const deps: MigrationRunnerDeps = {
        client,
        commitCutover: vi.fn(async () => undefined),
        setAssignmentState: vi.fn(async ({ gatewayId, state }) => {
          assignmentStates.push(`${gatewayId}:${state}`);
        }),
        readScheduleTransfer: vi.fn(async () => null),
        saveScheduleTransfer: vi.fn(async () => undefined),
        recordScheduleRestore: vi.fn(async () => undefined),
        log: () => undefined,
        reportStep: (step) => {
          reports.push(`${step.name}:${step.status}`);
        },
        wait: async () => undefined,
      };
      const run = () => runMigration({
        migrationId: "move-1", uid: "uid-acme", slug: "acme", fromGatewayId: "walter", toGatewayId: "shared-2", gateAssignment: true,
      }, deps);
      return { run, client, reports, assignmentStates };
    }

    it("flushes the source, and after the final copy fails resumes the source and leaves the user serving there", async () => {
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const provisioning = serviceWithoutTheUser();
      const move = moveWhoseFinalCopyFails(provisioning);

      const result = await move.run();

      expect(result).toMatchObject({ success: false, rolledBack: true });
      expect(result.errorAt?.error).toBe("the target refused the final copy");
      expect(move.reports).toContain("flush-source:done");
      expect(move.reports).toContain("rollback:resume-ingress:done");
      expect(move.assignmentStates.at(-1)).toBe("walter:serving");
      expect(move.client.resume).toHaveBeenCalledOnce();
      expect(provisioning.git).not.toHaveBeenCalled();
      expect(new Set(requests)).toEqual(new Set(["GET /users/ws-acme/keys"]));
      expectNothingRegistered();
    });

    it("does the same for a source whose marker says the service holds its key while the service is unreachable", async () => {
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const { provisioning, fetch } = unreachableService();
      const move = moveWhoseFinalCopyFails(provisioning, WALTER_KEY_OWNER);

      const result = await move.run();

      expect(result).toMatchObject({ success: false, rolledBack: true });
      expect(result.errorAt?.error).toBe("the target refused the final copy");
      expect(move.reports).toContain("flush-source:done");
      expect(move.reports).toContain("rollback:resume-ingress:done");
      expect(move.assignmentStates.at(-1)).toBe("walter:serving");
      expect(fetch).toHaveBeenCalled();
      expect(new Set(requests)).toEqual(new Set(["GET /users/ws-acme/keys"]));
      expectNothingRegistered();
    });
  });

  describe("when the gateway's marker says the service holds the key", () => {
    const PUT_ROW = `PUT /v1/users/uid-acme/git-keys/${WALTER_KEY_OWNER}`;

    function serviceAnswering(gitKey: LegacyProvisioning["gitKey"]): LegacyProvisioning {
      return { ...serviceWithoutTheUser(), gitKey: vi.fn(gitKey) };
    }

    function serviceRequests(fetch: ReturnType<typeof unreachableService>["fetch"]): string[] {
      return fetch.mock.calls.map(([input, init]) => `${init?.method ?? "GET"} ${decodeURIComponent(new URL(String(input)).pathname)}`);
    }

    it("answers 204 and keeps the marker while the service is unreachable, after sending the put", async () => {
      const requests = gitHostHolding([{ title: OWN_TITLE, key: "ssh-ed25519 AAAAHELD stored-comment" }]);
      const logged = vi.spyOn(logger, "info").mockImplementation(() => {});
      const { provisioning, fetch } = unreachableService();

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(204);
      expect(res.body).toEqual({});
      expect(serviceRequests(fetch)).toEqual([PUT_ROW]);
      expect(requests).toEqual(["GET /users/ws-acme/keys"]);
      expect(fetch.mock.invocationCallOrder[0]).toBeLessThan(vi.mocked(gitHost().holdsKey).mock.invocationCallOrder[0]);
      expectNothingRegistered();
      expect(logged).toHaveBeenCalledWith(
        expect.stringContaining("did not confirm"),
        { slug: "acme", holder: WALTER_KEY_OWNER, reason: "ProvisioningServiceUnavailable" },
      );
    });

    it("answers the unreachable service's 503 as before for a key the pod does not hold, after sending the put", async () => {
      const requests = gitHostHolding([{ title: OTHER_POD_TITLE, key: KEY }]);
      const { provisioning, fetch } = unreachableService();

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(503);
      expect(res.headers["retry-after"]).toBe("5");
      expect(res.body).toEqual({ error: "provisioning_pending", reason: "ProvisioningServiceUnavailable" });
      expect(serviceRequests(fetch)).toEqual([PUT_ROW]);
      expect(requests).toEqual(["GET /users/ws-acme/keys"]);
      expectNothingRegistered();
    });

    it("does not read the git host once the service confirms the key", async () => {
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const provisioning = serviceAnswering(async () => ({ ready: true, value: undefined }));

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(204);
      expect(provisioning.gitKey).toHaveBeenCalledExactlyOnceWith("uid-acme", WALTER_KEY_OWNER, KEY, expect.objectContaining({ signal: expect.any(AbortSignal) }));
      expect(gitHost().holdsKey).not.toHaveBeenCalled();
      expect(requests).toEqual([]);
    });

    it.each<[string, Awaited<ReturnType<LegacyProvisioning["gitKey"]>>]>([
      ["has not processed the put inside the budget", { ready: false, reason: "GitKeyPutNotObserved", retryAfterSeconds: 5 }],
      ["has no resource for the user", { ready: false, reason: "NotProvisioned", retryAfterSeconds: 5 }],
      ["did not answer inside the budget", { ready: false, reason: "ProvisioningServiceTimeout", retryAfterSeconds: 5 }],
      ["refuses because the user's work is parked", { ready: false, reason: "GitOwnerFailed", retryAfterSeconds: 5, refused: true }],
    ])("answers 204 for a held key when the service %s", async (_case, wait) => {
      gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const provisioning = serviceAnswering(async () => wait);

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(204);
      expect(res.body).toEqual({});
      expect(provisioning.gitKey).toHaveBeenCalledOnce();
      expectNothingRegistered();
    });

    it("answers the service's refusal as before for a key the pod does not hold", async () => {
      gitHostHolding([]);
      const provisioning = serviceAnswering(async () => ({ ready: false, reason: "GitOwnerFailed", retryAfterSeconds: 5, refused: true }));

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(422);
      expect(res.body).toEqual({ error: "provisioning_refused", reason: "GitOwnerFailed" });
      expect(gitHost().holdsKey).toHaveBeenCalledOnce();
      expectNothingRegistered();
    });

    it("answers 204 and warns when the service reports the key held elsewhere while the pod's own title carries it", async () => {
      gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const provisioning = serviceAnswering(async () => ({ ready: false, reason: "GitKeyHeldElsewhere", retryAfterSeconds: 60 }));

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(204);
      expect(res.body).toEqual({});
      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("contradicts"),
        { slug: "acme", holder: WALTER_KEY_OWNER, reason: "GitKeyHeldElsewhere" },
      );
      expectNothingRegistered();
    });

    it("answers held elsewhere as before when the pod's own title does not carry the key", async () => {
      gitHostHolding([{ title: OTHER_POD_TITLE, key: KEY }]);
      const provisioning = serviceAnswering(async () => ({ ready: false, reason: "GitKeyHeldElsewhere", retryAfterSeconds: 60 }));

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(503);
      expect(res.headers["retry-after"]).toBe("60");
      expect(res.body).toEqual({ error: "provisioning_pending", reason: "GitKeyHeldElsewhere" });
      expectNothingRegistered();
    });

    it("answers 204 for a held key when the service call throws, and 502 as before when the key is not held", async () => {
      const provisioning = serviceAnswering(async () => {
        throw new Error("the provisioning service answered 500");
      });

      gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const held = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);
      gitHostHolding([]);
      const notHeld = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(held.status).toBe(204);
      expect(notHeld.status).toBe(502);
      expect(notHeld.body).toEqual({ error: "the provisioning service answered 500" });
      expect(logger.error).toHaveBeenCalledWith(
        expect.stringContaining("through the provisioning service failed"),
        expect.objectContaining({ slug: "acme", keyOwner: WALTER_KEY_OWNER }),
      );
      expectNothingRegistered();
    });

    it("logs a failed key read and answers the service's 503 as before", async () => {
      const requests = gitHostHolding("unreadable");
      const { provisioning } = unreachableService();

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(503);
      expect(res.body).toEqual({ error: "provisioning_pending", reason: "ProvisioningServiceUnavailable" });
      expect(requests).toEqual(["GET /users/ws-acme/keys"]);
      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("could not read"),
        expect.objectContaining({ slug: "acme", holder: WALTER_KEY_OWNER, reason: "ProvisioningServiceUnavailable", err: expect.objectContaining({ message: expect.stringContaining("list-keys failed: 500") }) }),
      );
      expectNothingRegistered();
    });

    it("stops waiting for a git host that does not answer the key listing and answers the service's 503", async () => {
      gitHostHolding("unanswered");
      const timeout = AbortSignal.timeout.bind(AbortSignal);
      const bound = vi.spyOn(AbortSignal, "timeout").mockImplementation((ms) => timeout(ms === HELD_KEY_READ_TIMEOUT_MS ? 1 : ms));
      const { provisioning } = unreachableService();

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(503);
      expect(res.body).toEqual({ error: "provisioning_pending", reason: "ProvisioningServiceUnavailable" });
      expect(bound.mock.calls).toContainEqual([HELD_KEY_READ_TIMEOUT_MS]);
      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("could not read"),
        expect.objectContaining({ slug: "acme", holder: WALTER_KEY_OWNER, err: expect.objectContaining({ name: "TimeoutError" }) }),
      );
      expectNothingRegistered();
    });

    const FOREIGN_MARKER = "walter/octogee-gateway-walter-old-pod";

    function standbyPod() {
      assignUser("acme", "shared-1");
      mocks.docs.set("gateways/walter", isolatedGateway());
    }

    it.each([
      ["names the calling pod", WALTER_KEY_OWNER],
      ["names another pod", FOREIGN_MARKER],
    ])("refuses a pod the user is not assigned to before any request to the service and before reading the key, when the marker %s", async (_case, marker) => {
      assignUser("acme", "shared-1");
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const { provisioning, fetch } = unreachableService();

      const res = await ensureUser(provisioning, KEY, marker);

      expect(res.status).toBe(403);
      expect(res.body).toEqual({ error: "slug is not assigned to this gateway" });
      expect(gitHost().holdsKey).not.toHaveBeenCalled();
      expect(requests).toEqual([]);
      expect(fetch).not.toHaveBeenCalled();
      expectNothingRegistered();
    });

    it.each([
      ["names the calling pod", WALTER_KEY_OWNER],
      ["names another pod", FOREIGN_MARKER],
    ])("refuses a token that names no pod before any request to the service and before reading the key, when the marker %s", async (_case, marker) => {
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const { provisioning, fetch } = unreachableService();

      const res = await request(app("walter", null, provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: marker });

      expect(res.status).toBe(403);
      expect(gitHost().holdsKey).not.toHaveBeenCalled();
      expect(requests).toEqual([]);
      expect(fetch).not.toHaveBeenCalled();
      expectNothingRegistered();
    });

    it("refuses a pod that may not stand by for the user before reading the key", async () => {
      assignUser("acme", "shared-1");
      mocks.docs.set("gateways/walter", isolatedGateway({ builderSlug: "someone-else" }));
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
      const { provisioning, fetch } = unreachableService();

      const res = await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(403);
      expect(gitHost().holdsKey).not.toHaveBeenCalled();
      expect(requests).toEqual([]);
      expect(fetch).not.toHaveBeenCalled();
      expectNothingRegistered();
    });

    describe.each([
      ["a marker naming another pod", FOREIGN_MARKER, () => {}, "registerKey"],
      ["a standby pod", WALTER_KEY_OWNER, standbyPod, "registerKeyUnlessHeld"],
    ] as const)("for %s", (_case, marker, arrange, write) => {
      it("answers that the key is on the git host while the service is unreachable, so the gateway drops its marker", async () => {
        arrange();
        const requests = gitHostHolding([{ title: OWN_TITLE, key: "ssh-ed25519 AAAAHELD stored-comment" }]);
        const logged = vi.spyOn(logger, "info").mockImplementation(() => {});
        const { provisioning, fetch } = unreachableService();

        const res = await ensureUser(provisioning, KEY, marker);

        expect(res.status).toBe(200);
        expect(res.body).toEqual({ registeredOn: "git-host" });
        expect(requests).toEqual(["GET /users/ws-acme/keys"]);
        expect(fetch).not.toHaveBeenCalled();
        expectNothingRegistered();
        expect(logged).toHaveBeenCalledWith(expect.stringContaining("already registered"), { slug: "acme", holder: WALTER_KEY_OWNER });
      });

      it("answers the unreachable service's 503 as before for a key the pod does not hold", async () => {
        arrange();
        const requests = gitHostHolding([{ title: OTHER_POD_TITLE, key: KEY }]);
        const { provisioning, fetch } = unreachableService();

        const res = await ensureUser(provisioning, KEY, marker);

        expect(res.status).toBe(503);
        expect(res.headers["retry-after"]).toBe("5");
        expect(res.body).toEqual({ error: "provisioning_pending", reason: "ProvisioningServiceUnavailable" });
        expect(requests).toEqual(["GET /users/ws-acme/keys"]);
        expect(fetch).toHaveBeenCalled();
        expectNothingRegistered();
      });

      it("answers the same for a held key while the user's git side is not ready", async () => {
        arrange();
        gitHostHolding([{ title: OWN_TITLE, key: KEY }]);
        const provisioning = serviceWithoutTheUser();

        const res = await ensureUser(provisioning, KEY, marker);

        expect(res.status).toBe(200);
        expect(res.body).toEqual({ registeredOn: "git-host" });
        expect(provisioning.git).not.toHaveBeenCalled();
        expectNothingRegistered();
      });

      it("logs a failed key read, waits for the user's git side and registers on the git host as before", async () => {
        arrange();
        gitHostHolding("unreadable");
        const waiting = serviceWithoutTheUser();
        const ready = serviceWithoutTheUser(async () => ({ ready: true, value: undefined }));

        const whileNotReady = await ensureUser(waiting, KEY, marker);
        const onceReady = await ensureUser(ready, KEY, marker);

        expect(whileNotReady.status).toBe(503);
        expect(whileNotReady.body).toEqual({ error: "provisioning_pending", reason: "NotProvisioned" });
        expect(onceReady.status).toBe(200);
        expect(onceReady.body).toEqual({ registeredOn: "git-host" });
        expect(gitHost()[write]).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
        expect(logger.warn).toHaveBeenCalledWith(
          expect.stringContaining("could not read"),
          expect.objectContaining({ slug: "acme", holder: WALTER_KEY_OWNER, err: expect.objectContaining({ message: expect.stringContaining("list-keys failed: 500") }) }),
        );
      });

      it("waits for the user's git side and registers on the git host as before for a key the pod does not hold", async () => {
        arrange();
        const requests = gitHostHolding([]);
        const provisioning = serviceWithoutTheUser(async () => ({ ready: true, value: undefined }));

        const res = await ensureUser(provisioning, KEY, marker);

        expect(res.status).toBe(200);
        expect(res.body).toEqual({ registeredOn: "git-host" });
        expect(requests).toEqual(["GET /users/ws-acme/keys"]);
        expect(provisioning.git).toHaveBeenCalledOnce();
        expect(gitHost()[write]).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
      });
    });

    it("registers a marked key on the git host without reading it first when the provisioning service is not configured", async () => {
      const requests = gitHostHolding([{ title: OWN_TITLE, key: KEY }]);

      const res = await ensureUser(null, KEY, WALTER_KEY_OWNER);

      expect(res.status).toBe(200);
      expect(res.body).toEqual({ registeredOn: "git-host" });
      expect(requests).toEqual([]);
      expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
    });

    it("gives the service and the key read together less time than the gateway waits for the answer", async () => {
      gitHostHolding([]);
      const budgets: number[] = [];
      const provisioning = serviceAnswering(async (_uid, _holder, _key, budget) => {
        budgets.push(budget.remainingMs());
        return { ready: true, value: undefined };
      });
      const foreign = serviceWithoutTheUser(async (_uid, _repository, budget) => {
        budgets.push(budget.remainingMs());
        return { ready: true, value: undefined };
      });

      await ensureUser(provisioning, KEY, WALTER_KEY_OWNER);
      await ensureUser(foreign, KEY, FOREIGN_MARKER);

      expect(budgets).toHaveLength(2);
      for (const remaining of budgets) expect(remaining).toBeLessThanOrEqual(SERVICE_HELD_KEY_BUDGET_MS);
      expect(SERVICE_HELD_KEY_BUDGET_MS + HELD_KEY_READ_TIMEOUT_MS).toBeLessThanOrEqual(MIGRATION_QUIESCE_TIMEOUT_MS / 2 - 5_000);
    });
  });
});

describe("internal gitea-admin route with the provisioning service", () => {
  function service(
    git: LegacyProvisioning["git"],
    gitKey: LegacyProvisioning["gitKey"] = async () => ({ ready: true, value: undefined }),
    releaseGitKey: LegacyProvisioning["releaseGitKey"] = async () => "deleted",
  ): LegacyProvisioning {
    return {
      chat: vi.fn(async () => {
        throw new Error("chat is not read by the git routes");
      }),
      git: vi.fn(git),
      agentChatToken: vi.fn(async () => {
        throw new Error("the agent chat token is not read by the git routes");
      }),
      gitKey: vi.fn(gitKey),
      releaseGitKey: vi.fn(releaseGitKey),
    };
  }

  function expectNoKeyTouched() {
    expect(gitHost().registerKey).not.toHaveBeenCalled();
    expect(gitHost().registerKeyUnlessHeld).not.toHaveBeenCalled();
    expect(gitHost().releaseKey).not.toHaveBeenCalled();
  }

  beforeEach(() => {
    vi.clearAllMocks();
    mocks.docs.clear();
    assignUser("acme", "walter");
    mocks.docs.set("gateways/walter", sharedGateway());
  });

  it.each([
    ["ensure-org", null],
    ["ensure-workspace-repo", "workspace"],
    ["ensure-system-config-repo", "system-config"],
    ["ensure-project-coach-repo", "project-coaches"],
  ] as const)("%s answers 204 from the service's GitReady without touching the git host", async (route, repository) => {
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post(`/internal/gitea/${route}`).send({ slug: "acme" });

    expect(res.status).toBe(204);
    expect(provisioning.git).toHaveBeenCalledExactlyOnceWith("uid-acme", repository, expect.objectContaining({ signal: expect.any(AbortSignal) }));
    expect(gitHost().ensureOwner).not.toHaveBeenCalled();
    expect(gitHost().ensureRepo).not.toHaveBeenCalled();
  });

  it("answers 503 with Retry-After while git is not ready", async () => {
    const provisioning = service(async () => ({ ready: false, reason: "GitRepositoryFailed", retryAfterSeconds: 12 }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-workspace-repo").send({ slug: "acme" });

    expect(res.status).toBe(503);
    expect(res.headers["retry-after"]).toBe("12");
    expect(res.body).toEqual({ error: "provisioning_pending", reason: "GitRepositoryFailed" });
    expect(gitHost().ensureRepo).not.toHaveBeenCalled();
  });

  it("logs the uid, the route and the reason of a not-ready answer", async () => {
    const warned = vi.spyOn(logger, "warn").mockImplementation(() => {});
    const provisioning = service(async () => ({ ready: false, reason: "GitRepositoryFailed", retryAfterSeconds: 12 }));

    await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-workspace-repo").send({ slug: "acme" }).expect(503);

    expect(warned).toHaveBeenCalledWith("legacy provisioning: answering not ready", {
      route: "ensure-workspace-repo", uid: "uid-acme", reason: "GitRepositoryFailed", retryAfterSeconds: 12,
    });
  });

  it("still refuses a user assigned to another gateway before asking the service", async () => {
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-org").send({ slug: "other" });

    expect(res.status).toBe(403);
    expect(provisioning.git).not.toHaveBeenCalled();
  });

  it("answers 503 and logs the slug when no user carries it", async () => {
    const logged = vi.spyOn(logger, "error").mockImplementation(() => {});
    vi.spyOn(platformStateStore.users.records, "listByGateway").mockResolvedValueOnce([
      { uid: "uid-ghost", slug: "ghost" } as Awaited<ReturnType<typeof platformStateStore.users.records.listByGateway>>[number],
    ]);
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-org").send({ slug: "ghost" });

    expect(res.status).toBe(503);
    expect(res.headers["retry-after"]).toBe("5");
    expect(res.body).toEqual({ error: "provisioning_pending", reason: "NotProvisioned" });
    expect(provisioning.git).not.toHaveBeenCalled();
    expect(logged).toHaveBeenCalledWith(expect.stringContaining("no user"), expect.objectContaining({ slug: "ghost" }));
  });

  it("keeps the project repository route on the git host", async () => {
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    expect((await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-project-repo").send({ slug: "acme", projectName: "mygame" })).status).toBe(204);

    expect(gitHost().ensureRepo).toHaveBeenCalledExactlyOnceWith("acme", { kind: "project", projectSlug: "mygame" });
    expect(provisioning.git).not.toHaveBeenCalled();
  });

  it("ensure-user answers 503 with the service's reason while the user's git side is not ready, without calling the git host", async () => {
    const provisioning = service(async () => ({ ready: false, reason: "GitAccountFailed", retryAfterSeconds: 9 }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(503);
    expect(res.headers["retry-after"]).toBe("9");
    expect(res.body).toEqual({ error: "provisioning_pending", reason: "GitAccountFailed" });
    expect(provisioning.git).toHaveBeenCalledExactlyOnceWith("uid-acme", null, expect.objectContaining({ signal: expect.any(AbortSignal) }));
    expectNoKeyTouched();
    expect(provisioning.gitKey).not.toHaveBeenCalled();
  });

  it("ensure-user registers the key on the git host under the calling pod's title once the user's git side is ready", async () => {
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAA lin" });

    expect(res.status).toBe(204);
    expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", "ssh-ed25519 AAA lin", WALTER_KEY_OWNER);
    expect(provisioning.gitKey).not.toHaveBeenCalled();
    expect(provisioning.releaseGitKey).not.toHaveBeenCalled();
  });

  it("ensure-user on a standby gateway registers the key only where no other gateway holds it, as without the service", async () => {
    assignUser("acme", "shared-1");
    mocks.docs.set("gateways/walter", isolatedGateway());
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(gitHost().registerKey).not.toHaveBeenCalled();
    expect(gitHost().registerKeyUnlessHeld).toHaveBeenCalledExactlyOnceWith("acme", "ssh-ed25519 AAA", WALTER_KEY_OWNER);
    expect(provisioning.gitKey).not.toHaveBeenCalled();
  });

  it("release-user-key releases the calling pod's key on the git host without asking the service", async () => {
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey: "ssh-ed25519 AAA lin" });

    expect(res.status).toBe(204);
    expect(gitHost().releaseKey).toHaveBeenCalledExactlyOnceWith("acme", "ssh-ed25519 AAA lin", WALTER_KEY_OWNER);
    expect(provisioning.releaseGitKey).not.toHaveBeenCalled();
    expect(provisioning.git).not.toHaveBeenCalled();
  });

  it("keeps both pods' keys registered while one gateway rolls, and a release removes only the calling pod's key", async () => {
    const gitea = fakeGitea();
    const host = createGiteaGitHost({ apiBaseUrl: "http://gitea.invalid/api/v1", token: () => "token", fetch: gitea.fetch });
    vi.mocked(gitHost().registerKey).mockImplementation(host.registerKey);
    vi.mocked(gitHost().releaseKey).mockImplementation(host.releaseKey);
    const provisioning = service(async () => ({ ready: true, value: undefined }));
    const pod = (name: string) => app("walter", "walter", provisioning, `octogee-gateway-walter-${name}`);

    await request(pod("old-aaaaa")).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 OLDKEY old" }).expect(204);
    await request(pod("new-bbbbb")).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 NEWKEY new" }).expect(204);

    expect(gitea.keys().sort()).toEqual(["ssh-ed25519 NEWKEY new", "ssh-ed25519 OLDKEY old"]);

    await request(pod("new-bbbbb")).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey: "ssh-ed25519 OLDKEY old" }).expect(204);
    expect(gitea.keys().sort()).toEqual(["ssh-ed25519 NEWKEY new", "ssh-ed25519 OLDKEY old"]);

    await request(pod("old-aaaaa")).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey: "ssh-ed25519 OLDKEY old" }).expect(204);
    expect(gitea.keys()).toEqual(["ssh-ed25519 NEWKEY new"]);
  });

  it("sends the provisioning service only reads on the mount and release paths", async () => {
    const methods: string[] = [];
    const fetch: typeof globalThis.fetch = async (input, init) => {
      const url = new URL(input instanceof Request ? input.url : String(input));
      methods.push(`${init?.method ?? "GET"} ${url.pathname}`);
      return Response.json(gitReadyResource());
    };
    const client = createProvisioningServiceClient({
      baseUrl: "http://provisioning.invalid",
      tokenPath: "/token",
      readToken: async () => "token",
      fetch,
      retry: { attempts: 1, baseDelayMs: 0, maxDelayMs: 0 },
    });
    const provisioning = createLegacyProvisioning({ client });
    const gateway = app("walter", "walter", provisioning);

    await request(gateway).post("/internal/gitea/ensure-org").send({ slug: "acme" }).expect(204);
    await request(gateway).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAA" }).expect(204);
    await request(gateway).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey: "ssh-ed25519 AAA" }).expect(204);

    expect(methods.length).toBeGreaterThan(0);
    expect(new Set(methods)).toEqual(new Set(["GET /v1/users/uid-acme/provisioning"]));
  });

  describe("ensure-user for a key the gateway's marker says the service holds", () => {
    const KEY = "ssh-ed25519 AAA rotated";

    it("puts the service row for the token's pod instead of calling the git host", async () => {
      const provisioning = service(async () => ({ ready: true, value: undefined }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(204);
      expect(provisioning.gitKey).toHaveBeenCalledExactlyOnceWith("uid-acme", WALTER_KEY_OWNER, KEY, expect.objectContaining({ signal: expect.any(AbortSignal) }));
      expectNoKeyTouched();
    });

    it.each([
      ["an isolated gateway", () => { mocks.docs.set("gateways/walter", isolatedGateway()); }],
      ["a gateway the platform holds no root for", () => { mocks.docs.delete("gateways/walter"); }],
    ])("registers on the git host for %s whose marker names its own pod, puts no row and tells the gateway to drop its marker", async (_caller, seed) => {
      const logged = vi.spyOn(logger, "info").mockImplementation(() => {});
      seed();
      const provisioning = service(async () => ({ ready: true, value: undefined }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(200);
      expect(res.body).toEqual({ registeredOn: "git-host" });
      expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
      expect(provisioning.gitKey).not.toHaveBeenCalled();
      expect(logged).toHaveBeenCalledWith(expect.stringContaining("only a shared gateway holds a git key row"), { slug: "acme", keyOwner: WALTER_KEY_OWNER, gatewayId: "walter" });
    });

    it("answers 502 and writes nothing when the calling gateway's class cannot be read, for a marker naming its own pod", async () => {
      const logged = vi.spyOn(logger, "error").mockImplementation(() => {});
      vi.spyOn(platformStateStore.gateways.roots, "get").mockRejectedValueOnce(new Error("the platform store is unavailable"));
      const provisioning = service(async () => ({ ready: true, value: undefined }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(502);
      expect(res.body).toEqual({ error: "gateway class lookup failed" });
      expect(provisioning.gitKey).not.toHaveBeenCalled();
      expect(provisioning.git).not.toHaveBeenCalled();
      expectNoKeyTouched();
      expect(logged).toHaveBeenCalledWith(expect.stringContaining("could not read the calling gateway's class"), expect.objectContaining({ slug: "acme", gatewayId: "walter" }));
    });

    it("answers the service's reason while the row is not registered", async () => {
      const provisioning = service(async () => ({ ready: true, value: undefined }), async () => ({ ready: false, reason: "GenerationNotObserved", retryAfterSeconds: 5 }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(503);
      expect(res.body).toEqual({ error: "provisioning_pending", reason: "GenerationNotObserved" });
      expectNoKeyTouched();
    });

    it("answers 422 with the reason when the service refuses the registration, as for parked work", async () => {
      const logged = vi.spyOn(logger, "error").mockImplementation(() => {});
      const provisioning = service(async () => ({ ready: true, value: undefined }), async () => ({ ready: false, reason: "GitOwnerFailed", retryAfterSeconds: 5, refused: true }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(422);
      expect(res.body).toEqual({ error: "provisioning_refused", reason: "GitOwnerFailed" });
      expect(logged).toHaveBeenCalledWith(expect.stringContaining("no retry can finish"), expect.objectContaining({ reason: "GitOwnerFailed" }));
      expectNoKeyTouched();
    });

    it("refuses a token without a pod name and logs it", async () => {
      const logged = vi.spyOn(logger, "error").mockImplementation(() => {});
      const provisioning = service(async () => ({ ready: true, value: undefined }));
      mocks.docs.set("gateways/walter", isolatedGateway());

      const res = await request(app("walter", null, provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(403);
      expect(provisioning.gitKey).not.toHaveBeenCalled();
      expectNoKeyTouched();
      expect(logged).toHaveBeenCalledWith(expect.stringContaining("binds no pod"), expect.objectContaining({ slug: "acme" }));
    });

    it("waits for the user's git side before registering on the git host for a marker naming another pod", async () => {
      const provisioning = service(async () => ({ ready: false, reason: "NotProvisioned", retryAfterSeconds: 5 }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: "walter/octogee-gateway-walter-old-pod" });

      expect(res.status).toBe(503);
      expect(res.body).toEqual({ error: "provisioning_pending", reason: "NotProvisioned" });
      expectNoKeyTouched();
    });

    it("keeps a standby pod off the service row, registering only a key no other gateway holds", async () => {
      assignUser("acme", "shared-1");
      mocks.docs.set("gateways/walter", isolatedGateway());
      const provisioning = service(async () => ({ ready: true, value: undefined }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: WALTER_KEY_OWNER });

      expect(res.status).toBe(200);
      expect(res.body).toEqual({ registeredOn: "git-host" });
      expect(gitHost().registerKeyUnlessHeld).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
      expect(gitHost().registerKey).not.toHaveBeenCalled();
      expect(provisioning.gitKey).not.toHaveBeenCalled();
    });

    it("registers on the git host and tells the gateway to drop its marker when the marker names another pod", async () => {
      const provisioning = service(async () => ({ ready: true, value: undefined }));

      const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: KEY, serviceHolder: "walter/octogee-gateway-walter-old-pod" });

      expect(res.status).toBe(200);
      expect(res.body).toEqual({ registeredOn: "git-host" });
      expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", KEY, WALTER_KEY_OWNER);
      expect(provisioning.gitKey).not.toHaveBeenCalled();
    });
  });

  it("keeps a gateway that sends no marker on the git host, as a previous build expects", async () => {
    const provisioning = service(async () => ({ ready: true, value: undefined }));

    const res = await request(app("walter", "walter", provisioning)).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAA" });

    expect(res.status).toBe(204);
    expect(res.body).toEqual({});
    expect(gitHost().registerKey).toHaveBeenCalledExactlyOnceWith("acme", "ssh-ed25519 AAA", WALTER_KEY_OWNER);
    expect(provisioning.gitKey).not.toHaveBeenCalled();
  });
});
