import { platformApiV1 } from "@octogee/shared/server/platform-api-v1";
import express from "express";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import {
  AlreadyExistsError,
  MissingRecordError,
  type PlatformStateRepositories,
  type Revision,
  type Stored,
  type UserAccountRecord,
} from "@octogee/core/platform-state";
import { dispatch } from "./platform-api-contract.js";
import type { BoundTenant, PlatformActor } from "../lib/sa-to-tenant.js";
import { createPlatformStateApiRoutes } from "../routes/internal/platform-state-api.js";

function buildFixtureStore(docs: Record<string, Record<string, unknown>> = {}): PlatformStateRepositories {
  const base = createDocumentFixtureStore(docs);
  const accountsMap = new Map<string, Stored<UserAccountRecord>>();
  return {
    ...base,
    users: {
      ...base.users,
      accounts: {
        ...base.users.accounts,
        get: async (uid) => accountsMap.get(uid) ?? (await base.users.accounts.get(uid)),
        create: async (account) => {
          if (!(await base.users.records.get(account.uid))) {
            throw new MissingRecordError({ aggregate: "user", key: account.uid });
          }
          if (accountsMap.has(account.uid)) {
            throw new AlreadyExistsError({ aggregate: "user-account", key: account.uid });
          }
          accountsMap.set(account.uid, {
            uid: account.uid,
            name: account.name,
            email: account.email,
            createdAt: typeof account.createdAt === "number" ? account.createdAt : Date.now(),
            revision: "rev-1" as Revision,
          });
        },
      },
    },
  };
}

function appWith(store: PlatformStateRepositories, boundTenant?: BoundTenant) {
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    if (boundTenant) req.boundTenant = boundTenant;
    next();
  });
  app.use("/internal/platform", createPlatformStateApiRoutes({ store }));
  app.use(((err, _req, res, _next) => {
    res.status(500).json({ error: err instanceof Error ? err.message : String(err) });
  }) as express.ErrorRequestHandler);
  return app;
}

const PRODUCT_API: BoundTenant = { kind: "platform", actor: "product-api" };

describe("/internal/platform state API", () => {
  it("binds the versioned client operations to the mounted Express routes", () => {
    const router = createPlatformStateApiRoutes({ store: buildFixtureStore({}) });
    const canonical = (method: string, path: string) =>
      method.toUpperCase() + " " + path.replace("\\:", ":").replace(/\/:[^/]+/g, "/:param");
    const mounted = router.stack.flatMap(({ route }) => route
      ? Object.keys(route.methods).map(method => canonical(method, "/internal/platform" + route.path))
      : []);
    const operations = Object.values(platformApiV1)
      .filter(route => route.path.startsWith("/internal/platform/"))
      .map(({ method, path }) => canonical(method, path));
    // Legacy spellings, binary downloads and VM approvals outside the product client.
    const other = [
      "GET /config/platform/:key", "PUT /config/platform/:key", "GET /config/sizing-profiles/:key",
      "POST /users/batch-get", "GET /workspaces/:slug/projects/:pid/archive",
      "POST /approvals/verify-vm-reviewer", "POST /approvals/vm", "DELETE /mattermost/channels/:channelId/members",
    ].map(entry => {
      const [method, path] = entry.split(" ");
      return canonical(method, "/internal/platform" + path);
    });
    expect(mounted.sort()).toEqual([...operations, ...other].sort());
  });

  it("returns 403 for unbound callers, cattle gateways, and non-product-api platform actors", async () => {
    const store = buildFixtureStore({
      "users/u-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "shared-0" } },
      },
    });

    const deniedTenants: Array<BoundTenant | undefined> = [
      undefined,
      { kind: "gateway", gatewayId: "shared-0", ownerUid: "u-alice" },
      ...(["glm-controller", "octogee-api", "artifact-worker", "cron", "llm-broker", "npm-cache-proxy"] as PlatformActor[]).map(
        (actor): BoundTenant => ({ kind: "platform", actor }),
      ),
    ];

    for (const tenant of deniedTenants) {
      const res = await dispatch(appWith(store, tenant), {
        method: "GET",
        path: "/internal/platform/users/u-alice",
      });
      expect(res.status).toBe(403);
      expect(res.body).toEqual({
        error: "forbidden: route requires product-api platform actor",
        code: "product-api-only",
      });
    }
  });

  it("reads users, batch-get (both path forms), by-mattermost, by-agent, and upserts accounts", async () => {
    const store = buildFixtureStore({
      "users/u-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "gw-1" } },
      },
      "users/u-bob": {
        username: "bob",
        provisioning: { openclaw: { slug: "bob", gatewayId: "gw-2" } },
      },
    });
    await store.users.records.patch("u-alice", { role: "admin", mattermostUserId: "mm-alice" });
    await store.users.records.addAgents("u-alice", ["octogee-alice-coach"]);
    await store.users.records.patch("u-bob", { role: "user", mattermostUserId: "mm-bob" });
    await store.users.records.addAgents("u-bob", ["octogee-bob-coach"]);
    const app = appWith(store, PRODUCT_API);

    const single = await dispatch(app, { method: "GET", path: "/internal/platform/users/u-alice" });
    expect(single.status).toBe(200);
    expect(single.body).toMatchObject({
      uid: "u-alice",
      slug: "alice",
      role: "admin",
      revision: expect.any(String),
    });

    const missing = await dispatch(app, { method: "GET", path: "/internal/platform/users/u-missing" });
    expect(missing.status).toBe(404);

    const batch = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/batch-get",
      body: { uids: ["u-alice", "u-bob", "u-missing"] },
    });
    expect(batch.status).toBe(200);
    expect(Object.keys((batch.body as { users: Record<string, unknown> }).users).sort()).toEqual(["u-alice", "u-bob"]);

    const batchColon = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users:batchGet",
      body: { uids: ["u-alice"] },
    });
    expect(batchColon.status).toBe(200);
    expect(Object.keys((batchColon.body as { users: Record<string, unknown> }).users)).toEqual(["u-alice"]);

    const byMm = await dispatch(app, { method: "GET", path: "/internal/platform/users/by-mattermost/mm-bob" });
    expect(byMm.status).toBe(200);
    expect(byMm.body).toMatchObject({ uid: "u-bob", mattermostUserId: "mm-bob" });

    const byAgentScoped = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/users/by-agent/gw-1/octogee-alice-coach",
    });
    expect(byAgentScoped.status).toBe(200);
    expect(byAgentScoped.body).toMatchObject({ uid: "u-alice" });

    const byAgentWrongGw = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/users/by-agent/gw-999/octogee-alice-coach",
    });
    expect(byAgentWrongGw.status).toBe(404);

    const byAgentUnscoped = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/users/by-agent/octogee-bob-coach",
    });
    expect(byAgentUnscoped.status).toBe(200);
    expect(byAgentUnscoped.body).toMatchObject({ uid: "u-bob" });

    const createdAccount = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/u-new/account",
      body: { name: "New User", email: "newuser@example.test" },
    });
    expect(createdAccount.status).toBe(201);
    expect(createdAccount.body).toMatchObject({
      uid: "u-new",
      name: "New User",
      email: "newuser@example.test",
    });
    const parentRecord = await store.users.records.get("u-new");
    expect(parentRecord).toMatchObject({ uid: "u-new", slug: null });

    const repeatAccount = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/u-new/account",
      body: { name: "New User", email: "newuser@example.test" },
    });
    expect(repeatAccount.status).toBe(200);
    expect(repeatAccount.body).toMatchObject({ uid: "u-new", name: "New User" });
    expect(await store.users.records.get("u-new")).toEqual(parentRecord);
  });

  it("reads user connectors, agent identity, and CRUDs user secrets", async () => {
    const store = buildFixtureStore({});
    await store.users.connectorIntegrations.put({
      uid: "u-alice",
      connectorId: "github",
      status: "connected",
      accountLabel: "alice-gh",
      scopes: ["repo"],
      captureMethod: "oauth",
      error: null,
      detail: { login: "alice-gh" },
      connectedAt: 100,
      verifiedAt: 100,
      updatedAt: 100,
    });
    await store.workspaces.agentIdentities.put({
      uid: "u-alice",
      mattermostUserId: "mm-bot-alice",
      at: 200,
    });
    const app = appWith(store, PRODUCT_API);

    const listConn = await dispatch(app, { method: "GET", path: "/internal/platform/users/u-alice/connectors" });
    expect(listConn.status).toBe(200);
    expect((listConn.body as { items: unknown[] }).items).toHaveLength(1);

    const oneConn = await dispatch(app, { method: "GET", path: "/internal/platform/users/u-alice/connectors/github" });
    expect(oneConn.status).toBe(200);
    expect(oneConn.body).toMatchObject({ connectorId: "github", status: "connected" });

    const agentIdRes = await dispatch(app, { method: "GET", path: "/internal/platform/users/u-alice/agent-identity" });
    expect(agentIdRes.status).toBe(200);
    expect(agentIdRes.body).toMatchObject({ uid: "u-alice", mattermostUserId: "mm-bot-alice" });

    const putSecret = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/u-alice/secrets/connector-github",
      body: {
        kind: "connector",
        encryptedAccessToken: "enc-access",
        encryptedRefreshToken: "enc-refresh",
        detail: { scope: "repo" },
      },
    });
    expect(putSecret.status).toBe(200);

    const getSecret = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/users/u-alice/secrets/connector-github",
    });
    expect(getSecret.status).toBe(200);
    expect(getSecret.body).toMatchObject({
      kind: "connector",
      secretId: "connector-github",
      encryptedAccessToken: "enc-access",
    });

    const delSecret = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/users/u-alice/secrets/connector-github",
    });
    expect(delSecret.status).toBe(204);

    const afterDel = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/users/u-alice/secrets/connector-github",
    });
    expect(afterDel.status).toBe(404);
  });

  it("supports workspace include expansion, members CRUD, projects CRUD/patch/list, and channels lookup", async () => {
    const store = buildFixtureStore({});
    await store.workspaces.records.put({
      slug: "alice",
      id: "alice",
      ownerUid: "u-alice",
      ownerActive: true,
      mattermostTeamId: "team-1",
      giteaOrgName: "alice",
      giteaRepoName: "workspace",
      createdAt: 100,
      updatedAt: 100,
    });
    await store.workspaces.agentIdentities.put({
      uid: "u-alice",
      mattermostUserId: "mm-bot-alice",
      at: 100,
    });
    await store.workspaces.channels.put({
      scope: { workspaceSlug: "alice", projectSlug: null },
      channelId: "ch-general",
      kind: "general",
      mattermostChannelId: "mm-ch-1",
      archivedAt: null,
      createdBy: "u-alice",
      createdAt: 100,
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "alice-demo",
      provisioningState: "ready",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: false,
      status: "active",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: null,
      repoSource: null,
      agent: null,
      updatedAt: 100,
    });
    await store.workspaces.projectMembers.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      uid: "u-bob",
      role: "member",
      joinedAt: 150,
    });
    const app = appWith(store, PRODUCT_API);

    const putMember = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/members/u-bob",
      body: { role: "member", mattermostUserId: "mm-bob" },
    });
    expect(putMember.status).toBe(200);
    expect(putMember.body).toMatchObject({ workspaceSlug: "alice", uid: "u-bob", role: "member" });

    const getMember = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/members/u-bob",
    });
    expect(getMember.status).toBe(200);

    const expanded = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice?include=channels,members,projects,agentIdentity",
    });
    expect(expanded.status).toBe(200);
    expect(expanded.body).toMatchObject({
      slug: "alice",
      ownerUid: "u-alice",
      channels: [expect.objectContaining({ channelId: "ch-general" })],
      members: [expect.objectContaining({ uid: "u-bob" })],
      projects: [expect.objectContaining({ projectSlug: "demo" })],
      agentIdentity: expect.objectContaining({ mattermostUserId: "mm-bot-alice" }),
    });

    const badInclude = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice?include=unknown",
    });
    expect(badInclude.status).toBe(400);

    const patchedProject = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/projects/demo",
      body: { visibility: "public", status: "published" },
    });
    expect(patchedProject.status).toBe(200);
    expect(patchedProject.body).toMatchObject({ visibility: "public", status: "published" });

    const byOwner = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/projects?ownerUid=u-alice",
    });
    expect(byOwner.status).toBe(200);
    expect((byOwner.body as { items: unknown[] }).items).toHaveLength(1);

    const projMember = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/members/u-bob",
    });
    expect(projMember.status).toBe(200);
    expect(projMember.body).toMatchObject({ uid: "u-bob", role: "member" });

    const chList = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/channels",
    });
    expect(chList.status).toBe(200);
    expect((chList.body as { items: unknown[] }).items).toHaveLength(1);

    const chOne = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/channels/ch-general",
    });
    expect(chOne.status).toBe(200);

    const chByMm = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/channels/by-mattermost/mm-ch-1",
    });
    expect(chByMm.status).toBe(200);
    expect(chByMm.body).toMatchObject({ channelId: "ch-general" });

    const delMember = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/workspaces/alice/members/u-bob",
    });
    expect(delMember.status).toBe(204);
    const listMembers = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/members",
    });
    expect((listMembers.body as { items: unknown[] }).items).toEqual([]);
  });

  it("reads gateways with fleetRegistry + optional assignment, manages control sessions, and reads/writes platform config & sizing profiles", async () => {
    const store = buildFixtureStore({
      "gateways/gw-1": {
        gatewayId: "gw-1",
        createdAt: 1,
        createdBy: "op",
        updatedAt: 2,
        updatedBy: "op",
        latestRelease: 1,
        desiredRelease: 1,
        liveRelease: 1,
        liveRevisionId: "gw-1-r1",
        trafficRevisionId: "gw-1-r1",
        desiredStatus: "running",
        roll: null,
        configSchemaVersion: 1,
        profile: "isolated",
        gatewayClass: "isolated",
        imageProfile: "isolated",
        sizingTier: "standard",
        gcpProject: null,
        gatewayContainerSecurityContext: null,
        serviceAccountName: null,
        serviceAccount: null,
        builderAccess: null,
        ownerUid: "u-alice",
        builderSlug: "alice",
        modelBrokerLimits: null,
        preemption: null,
      },
      "glmGateways/gw-1": {
        docKind: "runtime",
        gatewayId: "gw-1",
        release: 1,
        lifecycle: "serving",
      },
    });
    await store.gateways.assignments.put({
      uid: "u-alice",
      gatewayId: "gw-1",
      slug: "alice",
      source: "onboarding",
      epoch: 1,
      state: "serving",
      createdAt: 10,
      updatedAt: 20,
      updatedByOperationId: null,
    });
    const getSizingProfile = async (key: string) => {
      if (key === "standard") {
        return { isolation: "shared" };
      }
      throw new MissingRecordError("sizing-profile", key);
    };
    const wrappedStore: PlatformStateRepositories = {
      ...store,
      config: {
        ...store.config,
        orchestrator: {
          ...store.config.orchestrator,
          getSizingProfile,
        },
      },
    };
    const app = appWith(wrappedStore, PRODUCT_API);

    const gw = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/gateways/gw-1?uid=u-alice",
    });
    expect(gw.status).toBe(200);
    expect(gw.body).toMatchObject({
      gatewayId: "gw-1",
      root: expect.objectContaining({ gatewayId: "gw-1", ownerUid: "u-alice" }),
      fleetRegistry: expect.objectContaining({ gatewayId: "gw-1", lifecycle: "serving" }),
      assignment: expect.objectContaining({ uid: "u-alice", state: "serving" }),
    });

    const createdSession = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/control-sessions",
      body: {
        sessionHash: "sess-hash-1",
        gatewayId: "gw-1",
        uid: "u-alice",
        expiresAt: 9_999_999_999,
        grant: { scopes: ["control"] },
      },
    });
    expect(createdSession.status).toBe(201);
    expect(await store.access.controlSessions.get("sess-hash-1")).toMatchObject({
      sessionHash: "sess-hash-1",
      gatewayId: "gw-1",
    });

    const deletedSession = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/control-sessions/sess-hash-1",
    });
    expect(deletedSession.status).toBe(204);
    expect(await store.access.controlSessions.get("sess-hash-1")).toBeNull();

    const putConfig = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/config/platform/models",
      body: { value: { freeTierModelRef: "anthropic/claude-haiku-4-5" }, updatedBy: "op-1" },
    });
    expect(putConfig.status).toBe(200);
    expect(putConfig.body).toMatchObject({
      key: "models",
      value: { freeTierModelRef: "anthropic/claude-haiku-4-5" },
      updatedBy: "op-1",
    });

    const getConfig = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/config/platform/models",
    });
    expect(getConfig.status).toBe(200);
    expect(getConfig.body).toMatchObject({ key: "models" });

    const getConfigAlias = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/config/models",
    });
    expect(getConfigAlias.status).toBe(200);

    const sizing = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/config/sizing-profiles/standard",
    });
    expect(sizing.status).toBe(200);
    expect(sizing.body).toEqual({ isolation: "shared" });

    const sizingMissing = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/sizing-profiles/nonexistent",
    });
    expect(sizingMissing.status).toBe(404);
  });
});
