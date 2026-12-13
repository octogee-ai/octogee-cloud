import express from "express";
import sharp from "sharp";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import {
  AlreadyExistsError,
  type Revision,
  type Stored,
  type UserAccountRecord,
} from "@octogee/core/platform-state";
import { ChannelSessionMattermostError } from "@octogee/core/channels/channel-session-model-control";
import { projectAgentSecretDocId } from "@octogee/core/mattermost/project-agent";
import { projectAgentId } from "@octogee/shared/types/identity";
import { platformStateBrokerRecords } from "../lib/broker-records.js";
import { IssueNotFoundError } from "../lib/issues.js";
import { platformStateUserProfileAppearance } from "../lib/openclaw-profile-appearance.js";
import { DeliveryIntentReplacedError } from "../lib/project-agent-delivery-intents.js";
import { platformStatePublicCanvasFile } from "../routes/connector-token-broker.js";
import { platformStateSessionChannelPurpose } from "../routes/openclaw-runtime-broker.js";
import { dispatch } from "./platform-api-contract.js";
import type { BoundTenant } from "../lib/sa-to-tenant.js";
import {
  createPlatformStateApiRoutes,
  type PlatformStateApiDeps,
} from "../routes/internal/platform-state-api.js";
import {
  defaultFetchGiteaArchive,
  defaultWriteGiteaFile,
} from "../routes/internal/platform-api/project-repo.js";

const PRODUCT_API: BoundTenant = { kind: "platform", actor: "product-api" };
const MM_CH_ID = "a1b2c3d4e5f6g7h8i9j0k1l2m3";
const MM_USER_ID = "u1b2c3d4e5f6g7h8i9j0k1l2m3";
const MM_TEAM_ID = "t1b2c3d4e5f6g7h8i9j0k1l2m3";

function appWith(deps: PlatformStateApiDeps, boundTenant: BoundTenant = PRODUCT_API) {
  const app = express();
  app.use(express.json({ limit: "2mb" }));
  app.use((req, _res, next) => {
    req.boundTenant = boundTenant;
    next();
  });
  app.use("/internal/platform", createPlatformStateApiRoutes(deps));
  app.use(((err, _req, res, _next) => {
    res.status(500).json({ error: err instanceof Error ? err.message : String(err) });
  }) as express.ErrorRequestHandler);
  return app;
}

describe("/internal/platform extended API", () => {
  it("lists a registered account's GitHub repositories through the product actor only", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": { username: "alice", provisioning: { openclaw: { slug: "alice" } } },
      "users/u-bob": { username: "bob", provisioning: { openclaw: { slug: "bob" } } },
    });
    const result = { repos: [{
      owner: "alice", repo: "private", fullName: "alice/private", private: true, description: null,
      updatedAt: "2026-01-01T00:00:00Z", defaultBranch: "main", sizeKiB: 0,
    }], truncated: false };
    const listGithubReposForOwner = vi.fn().mockResolvedValueOnce(result).mockResolvedValueOnce(null);
    const deps = { store, listGithubReposForOwner };
    const req = { method: "GET", path: "/internal/platform/users/u-alice/github-repos" } as const;
    expect((await dispatch(appWith(deps, { kind: "gateway", gatewayId: "gw-other", ownerUid: "other" }), req)).status).toBe(403);
    expect(listGithubReposForOwner).not.toHaveBeenCalled();
    const app = appWith(deps);
    expect(await dispatch(app, req)).toMatchObject({ status: 200, body: result });
    expect(await dispatch(app, { ...req, path: "/internal/platform/users/u-bob/github-repos?workspaceSlug=alice" }))
      .toMatchObject({ status: 422, body: { error: "github_not_connected" } });
    expect(listGithubReposForOwner.mock.calls).toEqual([["u-alice", "alice"], ["u-bob", "bob"]]);
  });

  it("requires the product service and current owner before considering a queued GitHub export", async () => {
    const store = createDocumentFixtureStore({});
    await store.workspaces.projects.put({
      workspaceSlug: "alice", projectSlug: "demo", ownerUid: "u-alice", ownerActive: true,
      giteaRepoName: null, provisioningState: "active", provisioningError: null, pendingVisibility: null, visibility: "private",
      checkoutEnabled: false, status: "building", archived: false, archivedAt: null, commercialLifecycleStatus: "active",
      repoSource: { provider: "github", owner: "example", repo: "demo" }, agent: null, updatedAt: 100,
    });
    const body = { actorUid: "u-alice", repoId: 12, commit: "a".repeat(40), baseCommit: "b".repeat(40), checkoutId: "c".repeat(32) };
    const request = { method: "POST", path: "/internal/platform/workspaces/alice/projects/demo/github-export", body } as const;
    const api = appWith({ store });
    expect((await dispatch(appWith({ store }, { kind: "platform", actor: "fleet-controller" }), request)).status).toBe(403);
    expect((await dispatch(api, { ...request, body: { ...body, actorUid: "u-bob" } })).status).toBe(403);
    expect((await dispatch(api, { ...request, body: { ...body, commit: "main" } })).status).toBe(400);
    expect(await dispatch(api, request)).toMatchObject({ status: 409, body: { error: "waiting_for_upstream" } });
    await store.workspaces.projects.patch("alice", "demo", { pendingDeletion: true });
    expect((await dispatch(api, request)).status).toBe(403);
  });

  describe.each([
    {
      endpoint: "teams", body: { name: "example-team", displayName: "Example team", type: "I" },
      path: "/teams/name/example-team", resource: { id: MM_TEAM_ID, name: "example-team", type: "I" },
      create: { name: "example-team", display_name: "Example team", type: "I" },
    },
    {
      endpoint: "channels", body: { teamId: MM_TEAM_ID, name: "general", displayName: "General", type: "O", purpose: "Discussion" },
      path: `/teams/${MM_TEAM_ID}/channels/name/general`, resource: { id: MM_CH_ID, team_id: MM_TEAM_ID, name: "general", type: "O" },
      create: { team_id: MM_TEAM_ID, name: "general", display_name: "General", type: "O", purpose: "Discussion" },
    },
  ])("ensure Mattermost $endpoint", ({ endpoint, body, path, resource, create }) => {
    const request = { method: "POST", path: `/internal/platform/mattermost/${endpoint}/ensure`, body } as const;
    const absent = Object.assign(new Error("not found"), { status: 404 });
    const app = (mmApi: PlatformStateApiDeps["mmApi"]) => appWith({ store: createDocumentFixtureStore({}), mmApi });

    it("reads the existing active resource or creates it with its requested metadata", async () => {
      const mmApi = vi.fn().mockResolvedValueOnce(resource).mockRejectedValueOnce(absent).mockResolvedValueOnce(resource);
      const router = app(mmApi);
      for (let i = 0; i < 2; i++) {
        const result = await dispatch(router, request);
        expect(result.status).toBe(200);
        expect(result.body).toEqual({ id: resource.id });
      }
      expect(mmApi.mock.calls).toEqual([[path], [path], [`/${endpoint}`, "POST", create]]);
    });

    it.each([400, 409])("retrieves the concurrent winner after Mattermost reports %i", async (status) => {
      const mmApi = vi.fn().mockRejectedValueOnce(absent)
        .mockRejectedValueOnce(Object.assign(new Error("name taken"), { status })).mockResolvedValueOnce(resource);
      expect((await dispatch(app(mmApi), request)).body).toEqual({ id: resource.id });
      expect(mmApi).toHaveBeenLastCalledWith(path);
    });

    it("rejects an incompatible resource, invalid name, or failed upstream creation", async () => {
      const mmApi = vi.fn().mockResolvedValueOnce({ ...resource, type: "P" })
        .mockRejectedValueOnce(absent).mockRejectedValueOnce(new Error("upstream failure"));
      const router = app(mmApi);
      expect((await dispatch(router, request)).status).toBe(409);
      expect((await dispatch(router, { ...request, body: { ...body, name: "../wrong" } })).status).toBe(400);
      expect((await dispatch(router, request)).status).toBe(500);
      expect(mmApi).toHaveBeenCalledTimes(3);
    });
  });

  it("authorizes conversations and maps channel types to peerKind, rejecting forbidden or deleted channels", async () => {
    const store = createDocumentFixtureStore({});
    const getJson = vi.fn(async () => ({ id: MM_CH_ID, type: "P", delete_at: 0 }));
    const authorizeChannel = vi.fn(async () => ({
      forbidden: false as const,
      target: {
        ownerUid: "u-alice",
        workspaceSlug: "alice",
        agentId: "octogee-alice-coach",
        agentMmUserId: "bot12345678901234567890123",
      },
      callerMmUserId: MM_USER_ID,
      client: { getJson } as never,
    }));
    const app = appWith({ store, authorizeChannel });

    const okRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/conversations/authorize",
      body: {
        uid: "u-alice",
        channelId: MM_CH_ID,
        workspaceSlug: "alice",
        includeDefaultAgentConversation: true,
        requireActiveLedger: true,
      },
    });
    expect(okRes.status).toBe(200);
    expect(okRes.body).toEqual({
      authorized: true,
      ownerUid: "u-alice",
      workspaceSlug: "alice",
      projectId: null,
      agentId: "octogee-alice-coach",
      agentMmUserId: "bot12345678901234567890123",
      callerMmUserId: MM_USER_ID,
      channelId: MM_CH_ID,
      channelType: "P",
      peerKind: "group",
    });

    getJson.mockResolvedValueOnce({ id: MM_CH_ID, type: "D", delete_at: 0 });
    const dmRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/conversations/authorize",
      body: { uid: "u-alice", channelId: MM_CH_ID },
    });
    expect(dmRes.status).toBe(200);
    expect(dmRes.body).toMatchObject({ channelType: "D", peerKind: "direct" });

    getJson.mockResolvedValueOnce({ id: MM_CH_ID, type: "O", delete_at: 12345 });
    const deletedRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/conversations/authorize",
      body: { uid: "u-alice", channelId: MM_CH_ID },
    });
    expect(deletedRes.status).toBe(404);

    authorizeChannel.mockResolvedValueOnce({ forbidden: true } as never);
    const forbiddenRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/conversations/authorize",
      body: { uid: "u-alice", channelId: MM_CH_ID },
    });
    expect(forbiddenRes.status).toBe(403);

    getJson.mockRejectedValueOnce(new ChannelSessionMattermostError("forbidden", 403));
    const mmForbiddenRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/conversations/authorize",
      body: { uid: "u-alice", channelId: MM_CH_ID },
    });
    expect(mmForbiddenRes.status).toBe(403);
  });

  it("rejects invalid activation requests before refreshing or replacing a lease", async () => {
    const store = createDocumentFixtureStore({ "users/u-alice": { username: "alice" } });
    const active = { leaseId: "lease-1", generation: 7, status: "active" as const, lastActiveAt: 100 };
    await store.users.records.setActivationLease("u-alice", active, { leaseId: null, generation: null });
    const app = appWith({ store, now: () => 9000 });
    const req = { method: "POST", path: "/internal/platform/users/u-alice/activation-lease" };
    const forbidden = appWith({ store }, { kind: "platform", actor: "fleet-controller" });
    expect(await dispatch(forbidden, { ...req, body: {} })).toMatchObject({
      status: 403, body: { code: "product-api-only" },
    });
    for (const body of [
      [], { status: null }, { leaseId: " " }, { generation: 0 }, { generation: 2 ** 31 },
      { expectedGeneration: 1.5 }, { expectedLeaseId: false }, { expectedStatuses: "active" }, { expectedStatuses: [] },
      { status: "returning", expectedStatuses: ["active", "unknown"] },
      { sizingTier: "m" }, { lastActiveAt: "now" }, { sourceAssignmentEpoch: 1.5 }, { metadata: [] },
    ]) {
      expect(await dispatch(app, { ...req, body }), JSON.stringify(body)).toMatchObject({
        status: 400, body: { error: "invalid_activation_lease" },
      });
    }
    for (const body of [{ expectedGeneration: 6 }, { expectedLeaseId: null }, { expectedStatuses: ["requested"] }]) {
      expect(await dispatch(app, { ...req, body })).toMatchObject({
        status: 409, body: { error: "fence_mismatch" },
      });
    }
    expect((await store.users.records.get("u-alice"))?.activationLease).toEqual(active);
    expect(await dispatch(app, { ...req, body: { expectedGeneration: 7, expectedStatuses: ["active"] } }))
      .toMatchObject({ status: 200, body: { uid: "u-alice", lease: { ...active, lastActiveAt: 9000 } } });
  });

  it("queues chat on the returning generation until Shared takes over, keeping the newest demand", async () => {
    const store = createDocumentFixtureStore({ "users/u-alice": { username: "alice" } });
    const returning = {
      leaseId: "lease-1", generation: 26, status: "returning" as const, targetGatewayId: "alice-m-1",
      sourceGatewayId: "shared-1", sourceAssignmentEpoch: 87, returnOperationId: "builder-return-alice-m-1-g26",
      activationOperationId: "builder-activate-alice-m-1-g26", lastActiveAt: 100, returningAt: 200,
    };
    await store.users.records.setActivationLease("u-alice", returning, { leaseId: null, generation: null });
    const app = appWith({ store, now: () => 9000 });
    const req = { method: "POST", path: "/internal/platform/users/u-alice/activation-lease" };
    const source = { sourceGatewayId: "alice-m-1", sourceAssignmentEpoch: 88 };
    const demand = (observedAt: number) => ({
      ...source, reason: "chat", lastActiveAt: observedAt, sizingKey: "pro", sizingTier: "m",
      metadata: { cause: "chat", eventKey: `mm-post:${observedAt}`, createdBy: "mm-chat:alice", observedAt },
    });
    const expected = {
      ...returning, pendingDemand: { ...source, cause: "chat", eventKey: "mm-post:500", observedAt: 500 },
    };
    expect(await dispatch(app, { ...req, body: { ...demand(600), expectedStatuses: ["active"] } }))
      .toMatchObject({ status: 409, body: { error: "fence_mismatch" } });
    expect(await dispatch(app, { ...req, body: demand(300) })).toMatchObject({
      status: 200, body: { lease: { ...returning, pendingDemand: { eventKey: "mm-post:300" } } },
    });
    for (const body of [demand(500), demand(400), demand(500)]) {
      expect(await dispatch(app, { ...req, body })).toMatchObject({ status: 200, body: { lease: expected } });
    }
    for (const metadata of [{ cause: "chat" }, { cause: "unknown", eventKey: "bad" }]) {
      expect(await dispatch(app, { ...req, body: { ...demand(600), metadata } }))
        .toMatchObject({ status: 400, body: { error: "invalid_activation_lease" } });
    }
    expect((await store.users.records.get("u-alice"))?.activationLease).toEqual(expected);
  });

  it("starts a distinct lease on Shared when chat from the Builder arrives just after return", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": { username: "alice", provisioning: { openclaw: { slug: "alice", gatewayId: "shared-2" } } },
    });
    const parked = {
      leaseId: "lease-1", generation: 26, status: "parked" as const, targetGatewayId: "alice-m-1",
      returnOperationId: "builder-return-alice-m-1-g26",
    };
    await store.users.records.setActivationLease("u-alice", parked, { leaseId: null, generation: null });
    const app = appWith({ store, now: () => 9000 });
    const req = {
      method: "POST", path: "/internal/platform/users/u-alice/activation-lease",
      body: {
        reason: "chat", sizingKey: "pro", sizingTier: "m", sourceGatewayId: "alice-m-1", sourceAssignmentEpoch: 88,
        metadata: { eventKey: "mm-post:late", cause: "chat", observedAt: 500 },
      },
    };
    expect(await dispatch(app, req)).toMatchObject({ status: 409 });
    expect((await store.users.records.get("u-alice"))?.activationLease).toEqual(parked);
    await store.gateways.assignments.put({
      uid: "u-alice", gatewayId: "shared-2", slug: "alice", source: "migrate-user", epoch: 89, state: "serving",
      createdAt: 10, updatedAt: 20, updatedByOperationId: null,
    });
    expect(await dispatch(app, req)).toMatchObject({ status: 200 });
    const next = (await store.users.records.get("u-alice"))?.activationLease;
    expect(next).toMatchObject({
      status: "requested", generation: 27, sourceGatewayId: "shared-2", sourceAssignmentEpoch: 89, eventKey: "mm-post:late",
    });
    expect(next?.leaseId).not.toBe(parked.leaseId);
    expect(next).not.toHaveProperty("returnOperationId");
  });

  it("keeps the stored lease when a transition names its current generation, and starts a later generation fresh", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": { username: "alice", provisioning: { openclaw: { slug: "alice" } } },
    });
    const active = {
      leaseId: "lease-1", generation: 7, status: "active" as const, targetGatewayId: "alice-m-1",
      sourceGatewayId: "shared-1", sourceAssignmentEpoch: 3, activationOperationId: "builder-activate-alice-m-1-g7",
      entitlementTier: "standard", sizingTier: "m", lastActiveAt: 100,
    };
    await store.users.records.setActivationLease("u-alice", active, { leaseId: null, generation: null });
    const app = appWith({ store, now: () => 9000 });

    const returning = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/activation-lease",
      body: {
        status: "returning", leaseId: "lease-1", generation: 7, expectedLeaseId: "lease-1", expectedGeneration: 7,
        expectedStatuses: ["active"], reason: "admin-return", metadata: { returnRequestedBy: "admin-1" },
      },
    });

    expect(returning).toMatchObject({
      status: 200,
      body: { uid: "u-alice", lease: { leaseId: "lease-1", generation: 7, status: "returning" } },
    });
    expect((await store.users.records.get("u-alice"))?.activationLease).toMatchObject({
      ...active, status: "returning", reason: "admin-return", metadata: { returnRequestedBy: "admin-1" }, lastActiveAt: 9000,
    });

    const next = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/activation-lease",
      body: { status: "requested", leaseId: "lease-2", generation: 8, reason: "chat", sizingKey: "pro", sizingTier: "l" },
    });

    expect(next.status).toBe(200);
    const fresh = (await store.users.records.get("u-alice"))?.activationLease;
    expect(fresh).toMatchObject({
      leaseId: "lease-2", generation: 8, status: "requested", entitlementTier: "pro", sizingTier: "l",
    });
    for (const field of ["targetGatewayId", "activationOperationId", "sourceGatewayId", "sourceAssignmentEpoch"]) {
      expect(fresh).not.toHaveProperty(field);
    }
  });

  it("handles user self-deletion, agent lookup, agent identity update, leases, runtime activity, model credentials, and byot sync", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "gw-alice", status: "complete" } },
      },
    });
    const demoAgentId = projectAgentId("alice", "demo");
    await store.users.records.addAgents("u-alice", ["octogee-alice-coach", demoAgentId]);
    await store.workspaces.agentIdentities.put({
      uid: "u-alice",
      mattermostUserId: MM_USER_ID,
      at: 100,
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "demo",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: null,
      agent: { identity: { name: "DemoBot" } },
      updatedAt: 100,
    });
    await store.secrets.put("u-alice", {
      kind: "project-agent-mattermost",
      secretId: projectAgentSecretDocId("demo"),
      projectId: "demo",
      personalToken: "proj-token",
      mattermostUserId: "p1b2c3d4e5f6g7h8i9j0k1l2m3",
      createdAt: 100,
      rotatedAt: null,
    });
    await store.users.modelCredentials.put({
      uid: "u-alice",
      active: true,
      provider: "anthropic",
      mode: "api_key",
      status: "active",
      reasonCode: "ok",
      secretName: "projects/p/secrets/byot-alice-anthropic",
      fingerprint: "sk-ant...1234",
      keyHash: "sha256-secret-hash",
      baseUrl: null,
      model: "claude-sonnet-4-5",
      addedAt: 500,
      lastUsedAt: 600,
    });
    await store.users.subscriptionLinks.put({
      uid: "u-alice",
      provider: "openai",
      modelCredentialProvider: "openai-codex",
      status: "connected",
      gatewayId: "gw-alice",
      flowId: "flow-1",
      reason: null,
      updatedAt: 700,
    });

    const scheduleUserSelfDeletion = vi.fn(async () => ({
      kind: "scheduled" as const,
      deletionId: "del-1",
      eraseAfter: 999999,
      incompleteStep: null,
    }));
    const mmApi = vi.fn(async () => ({ ok: true }));
    const mmUploadAvatarBuffer = vi.fn(async () => true);
    const triggerByotSync = vi.fn();
    const postByotSync = vi.fn(async () => undefined);

    const app = appWith({
      store,
      scheduleUserSelfDeletion,
      mmApi,
      mmUploadAvatarBuffer,
      triggerByotSync,
      postByotSync,
      now: () => 5000,
    });

    const delRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/self-deletion",
      body: { productContext: { plan: "pro" } },
    });
    expect(delRes.status).toBe(200);
    expect(delRes.body).toMatchObject({
      status: "scheduled",
      deletionId: "del-1",
      eraseAfter: 999999,
    });

    const coachLookup = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/agents/octogee-alice-coach",
    });
    expect(coachLookup.status).toBe(200);
    expect(coachLookup.body).toMatchObject({
      agentId: "octogee-alice-coach",
      uid: "u-alice",
      workspaceSlug: "alice",
      projectSlug: null,
      mattermostUserId: MM_USER_ID,
    });

    const projAgentLookup = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/agents/${demoAgentId}`,
    });
    expect(projAgentLookup.status).toBe(200);
    expect(projAgentLookup.body).toMatchObject({
      agentId: demoAgentId,
      uid: "u-alice",
      workspaceSlug: "alice",
      projectSlug: "demo",
      mattermostUserId: "p1b2c3d4e5f6g7h8i9j0k1l2m3",
      displayName: "DemoBot",
    });

    const putAgent = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/u-alice/agent-identity",
      body: {
        name: "Nova",
        persona: "Direct and thoughtful",
        emoji: "✨",
        look: { accent: "teal" },
        avatarBase64: Buffer.from("fake-png").toString("base64"),
      },
    });
    expect(putAgent.status).toBe(200);
    expect(putAgent.body).toMatchObject({
      name: "Nova",
      mattermostDisplayNameSynced: true,
      mattermostAvatarSynced: true,
    });
    expect(mmApi).toHaveBeenCalledWith(`/bots/${MM_USER_ID}`, "PUT", { display_name: "Nova" });
    expect(mmUploadAvatarBuffer).toHaveBeenCalledOnce();

    const noLeaseActivity = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/runtime-activity",
      body: { activeAt: 4000 },
    });
    expect(noLeaseActivity.status).toBe(200);
    expect(noLeaseActivity.body).toMatchObject({ recorded: false, leaseId: null });

    for (const body of [{ sizingKey: "standard", sizingTier: "xl" }, { sizingTier: "s" }]) {
      const invalidLease = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/users/u-alice/activation-lease",
        body,
      });
      expect(invalidLease.status).toBe(400);
      expect((await store.users.records.get("u-alice"))?.activationLease).toBeNull();
    }

    const leaseRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/activation-lease",
      body: {
        reason: "chat", sizingKey: "standard", sizingTier: "s", builderSlug: "untrusted-slug",
        metadata: { cause: "chat", eventKey: "mm-post-1", createdBy: "mm-chat" },
      },
    });
    expect(leaseRes.status).toBe(200);
    expect(leaseRes.body).toMatchObject({
      uid: "u-alice",
      lease: {
        status: "requested", generation: 1, lastActiveAt: 5000, entitlementTier: "standard", sizingTier: "s",
        builderSlug: "alice", cause: "chat", requestedAt: 5000, eventKey: "mm-post-1", requestedBy: "mm-chat",
      },
    });

    const activityRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/runtime-activity",
      body: { activeAt: 8000, source: "chat" },
    });
    expect(activityRes.status).toBe(200);
    expect(activityRes.body).toMatchObject({ recorded: true, activeAt: 8000 });
    expect((await store.users.records.get("u-alice"))?.activationLease?.lastActiveAt).toBe(8000);

    const credsRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/users/u-alice/model-credentials",
    });
    expect(credsRes.status).toBe(200);
    expect(credsRes.body).toMatchObject({
      uid: "u-alice",
      provider: "anthropic",
      mode: "api_key",
      connected: true,
      subscriptionStatus: "connected",
      updatedAt: 700,
    });
    expect(JSON.stringify(credsRes.body)).not.toContain("byot-alice-anthropic");
    expect(JSON.stringify(credsRes.body)).not.toContain("sha256-secret-hash");

    const byotAsync = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/byot-sync",
      body: { planInputs: { tier: "pro" } },
    });
    expect(byotAsync.status).toBe(202);
    expect(triggerByotSync).toHaveBeenCalledOnce();

    const byotSync = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/byot-sync",
      body: { wait: true, byotActive: false },
    });
    expect(byotSync.status).toBe(200);
    expect(postByotSync).toHaveBeenCalledOnce();

    const byotMismatch = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/byot-sync",
      body: { gatewayId: "other-gateway", wait: true },
    });
    expect(byotMismatch.status).toBe(409);
    expect(byotMismatch.body).toMatchObject({ error: "gateway_mismatch", gatewayId: "gw-alice" });
    expect(postByotSync).toHaveBeenCalledOnce();
  });

  it("manages connector metadata, fresh tokens with no-store, and connect flows", async () => {
    const store = createDocumentFixtureStore({});
    await store.secrets.put("u-alice", {
      kind: "connector",
      secretId: "github",
      encryptedAccessToken: "enc-tok",
      encryptedRefreshToken: null,
      detail: { expiresAt: 1_900_000_000 },
    });
    const getFreshAccessToken = vi.fn(async () => ({ ok: true as const, accessToken: "gho_fresh_123" }));
    const app = appWith({ store, getFreshAccessToken, now: () => 1000 });

    const putConn = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/u-alice/connectors/github",
      body: {
        status: "connected",
        accountLabel: "alice-gh",
        scopes: ["repo", "read:user"],
        captureMethod: "oauth-web",
        detail: { login: "alice-gh" },
      },
    });
    expect(putConn.status).toBe(200);
    expect(putConn.body).toMatchObject({ connectorId: "github", status: "connected", scopes: ["repo", "read:user"] });

    const freshRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/connectors/github/fresh-token",
    });
    expect(freshRes.status).toBe(200);
    expect(freshRes.headers["cache-control"]).toBe("no-store");
    expect(freshRes.body).toEqual({
      accessToken: "gho_fresh_123",
      expiresAt: 1_900_000_000,
      scopes: ["repo", "read:user"],
    });

    getFreshAccessToken.mockResolvedValueOnce({ ok: false, reason: "reauth_required" } as never);
    const reauthRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/connectors/github/fresh-token",
    });
    expect(reauthRes.status).toBe(409);

    const delConn = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/users/u-alice/connectors/github",
    });
    expect(delConn.status).toBe(204);
    expect((await store.users.connectorIntegrations.get("u-alice", "github"))?.status).toBe("disconnected");
    expect(await store.secrets.get("u-alice", "github")).toBeNull();

    const createdFlow = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/users/u-alice/connect-flows",
      body: {
        flowId: "flow-obs-1",
        connectorId: "obsidian",
        kind: "local-pairing",
        requestedScopes: ["vault:read"],
        expireAt: 9_999_999,
      },
    });
    expect(createdFlow.status).toBe(201);

    const getFlow = await dispatch(app, { method: "GET", path: "/internal/platform/connect-flows/flow-obs-1" });
    expect(getFlow.status).toBe(200);
    expect(getFlow.body).toMatchObject({ flowId: "flow-obs-1", connectorId: "obsidian", outcome: null });

    const patchFlow = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/connect-flows/flow-obs-1",
      body: { consumedAt: 2000, outcome: "connected" },
    });
    expect(patchFlow.status).toBe(200);
    expect(patchFlow.body).toMatchObject({ consumedAt: 2000, outcome: "connected" });
  });

  it("orchestrates project provision, archive/restore, delete, members, agent sync/handoff, files, archive, and issues", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "gw-1" } },
      },
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "demo",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: null,
      agent: { status: "ready", identity: { name: "Demo", emoji: "🤖", persona: "Helper" } },
      updatedAt: 100,
    });
    await store.workspaces.channels.put({
      scope: { workspaceSlug: "alice", projectSlug: "demo" },
      channelId: "general",
      kind: "general",
      mattermostChannelId: MM_CH_ID,
      archivedAt: null,
      createdBy: "u-alice",
      createdAt: 100,
    });

    const createProjectForActor = vi.fn(async () => ({
      status: 200,
      body: { success: true, workspaceId: "alice", slug: "fresh", channelId: MM_CH_ID },
    }));
    const retireProjectAgentForDeletion = vi.fn(async () => undefined);
    const retireStoredChannel = vi.fn(async () => undefined);
    const setStoredChannelArchived = vi.fn(async () => undefined);
    const deleteProjectRepo = vi.fn(async () => undefined);
    const deleteProjectPlatformState = vi.fn(async () => undefined);
    const archiveRepo = vi.fn(async () => undefined);
    const restoreRepo = vi.fn(async () => undefined);
    const provisionProjectAgent = vi.fn(async () => ({ status: 200, body: { success: true, provisioned: true } }));
    const queueProjectHandoff = vi.fn(async () => undefined);
    const deliverProjectAgentOnboarding = vi.fn(async () => undefined);
    const giteaApi = vi.fn(async (_org: string, endpoint: string) => {
      if (endpoint.includes("README.md")) {
        return {
          name: "README.md",
          path: "README.md",
          sha: "abc123",
          size: 5,
          encoding: "base64",
          content: Buffer.from("hello", "utf8").toString("base64"),
        };
      }
      return [{ name: "README.md", path: "README.md", type: "file", size: 5, sha: "abc123" }];
    });
    const giteaFetchArchive = vi.fn(async () => ({
      status: 200,
      contentType: "application/gzip",
      body: Buffer.from("tarball-bytes"),
    }));
    const issueStub = {
      number: 1,
      title: "First task",
      assignees: [], closedAt: null, url: "https://git.example.test/alice/demo/issues/1",
      body: "Details",
      state: "open" as const,
      labels: ["status:todo"],
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
      comments: 0,
      author: "alice",
    };
    const issues = {
      listIssues: vi.fn(async () => [issueStub]),
      listLabels: vi.fn(async () => [{ name: "status:todo", color: "c5def5" }]),
      getIssueDetail: vi.fn(async (_t: unknown, num: number) => {
        if (num === 999) throw new IssueNotFoundError(999);
        return { issue: issueStub, comments: [] };
      }),
      createIssue: vi.fn(async () => issueStub),
      updateIssue: vi.fn(async () => ({ ...issueStub, title: "Updated" })),
      moveIssue: vi.fn(async () => ({ ...issueStub, labels: ["status:doing"] })),
      addComment: vi.fn(async () => ({ id: 10, body: "Nice", author: "alice", createdAt: "2026-01-01T00:00:00Z" })),
    };

    const app = appWith({
      store,
      createProjectForActor,
      retireProjectAgentForDeletion,
      retireStoredChannel,
      setStoredChannelArchived,
      deleteProjectRepo,
      deleteProjectPlatformState,
      gitHost: (() => ({ archiveRepo, restoreRepo })) as never,
      provisionProjectAgent,
      queueProjectHandoff,
      deliverProjectAgentOnboarding,
      giteaApi,
      giteaFetchArchive,
      issues: issues as never,
    });

    const provRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/provision",
      body: {
        actorUid: "u-alice",
        slug: "fresh",
        name: "Fresh App",
        description: "A starter project",
        starterFiles: [{ path: "index.html", content: "<h1>Hi</h1>" }],
      },
    });
    expect(provRes.status).toBe(200);
    expect(createProjectForActor).toHaveBeenCalledOnce();

    const putMem = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/members/u-bob",
      body: { role: "member" },
    });
    expect(putMem.status).toBe(200);

    const listMem = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/members",
    });
    expect(listMem.status).toBe(200);
    expect((listMem.body as { items: unknown[] }).items).toHaveLength(1);

    const delMem = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/workspaces/alice/projects/demo/members/u-bob",
    });
    expect(delMem.status).toBe(204);

    const syncRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/demo/agent/sync",
      body: { name: "Builder", provision: true, deliver: true },
    });
    expect(syncRes.status).toBe(200);
    expect(provisionProjectAgent).toHaveBeenCalledOnce();
    expect(deliverProjectAgentOnboarding).toHaveBeenCalledOnce();

    const handoffRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/demo/agent/handoff",
      body: { name: "Builder", emoji: "🛠️", persona: "Focused", message: "Start building" },
    });
    expect(handoffRes.status).toBe(200);
    expect(queueProjectHandoff).toHaveBeenCalledOnce();

    const fileRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/files?path=README.md&ref=main",
    });
    expect(fileRes.status).toBe(200);
    expect(fileRes.body).toMatchObject({ kind: "file", path: "README.md", content: "hello" });

    const traversalRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/files?path=../secret",
    });
    expect(traversalRes.status).toBe(400);

    const archiveFileRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/archive?ref=main&format=tar.gz",
    });
    expect(archiveFileRes.status).toBe(200);
    expect(archiveFileRes.headers["content-type"]).toContain("application/gzip");

    const badFormatRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/archive?format=exe",
    });
    expect(badFormatRes.status).toBe(400);

    const issuesList = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/issues",
    });
    expect(issuesList.status).toBe(200);
    expect(issuesList.body).toMatchObject({ issues: [expect.objectContaining({ number: 1 })] });

    const issueMissing = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/issues/999",
    });
    expect(issueMissing.status).toBe(404);

    const issueCreated = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/demo/issues",
      body: { title: "New card", body: "Desc", status: "todo" },
    });
    expect(issueCreated.status).toBe(201);

    const issuePatched = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/projects/demo/issues/1",
      body: { title: "Updated", status: "doing" },
    });
    expect(issuePatched.status).toBe(200);
    expect(issues.updateIssue).toHaveBeenCalledOnce();
    expect(issues.moveIssue).toHaveBeenCalledOnce();

    const commentRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/demo/issues/1/comments",
      body: { body: "Nice" },
    });
    expect(commentRes.status).toBe(201);

    const archRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/demo/archive",
    });
    expect(archRes.status).toBe(200);
    expect(archRes.body).toMatchObject({ archived: true, commercialLifecycleStatus: "archived" });
    expect(archiveRepo).toHaveBeenCalledOnce();
    expect(setStoredChannelArchived).toHaveBeenCalledWith("workspaces/alice/projects/demo/channels/general", true);

    const restoreRes = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/workspaces/alice/projects/demo/restore",
    });
    expect(restoreRes.status).toBe(200);
    expect(restoreRes.body).toMatchObject({ archived: false, commercialLifecycleStatus: "active" });
    expect(restoreRepo).toHaveBeenCalledOnce();

    const delProj = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/workspaces/alice/projects/demo",
    });
    expect(delProj.status).toBe(204);
    expect(retireProjectAgentForDeletion).toHaveBeenCalledWith("u-alice", "alice", "demo");
    expect(retireStoredChannel).toHaveBeenCalledOnce();
    expect(deleteProjectRepo).toHaveBeenCalledWith({ workspaceId: "alice", slug: "demo" });
    expect(deleteProjectPlatformState).toHaveBeenCalledOnce();
  });

  it("handles Mattermost admin operations and Gitea collaborator operations with strict validation", async () => {
    const store = createDocumentFixtureStore({});
    await store.secrets.put("u-alice", {
      kind: "coach-mattermost",
      secretId: "coachMattermost",
      projectId: null,
      personalToken: "coach-secret-token",
      mattermostUserId: MM_USER_ID,
      createdAt: 100,
      rotatedAt: null,
    });
    const mmApi = vi.fn(async (path: string, method?: string, body?: unknown) => {
      if (path.startsWith(`/channels/${MM_CH_ID}/members`) && (!method || method === "GET")) {
        return [{ channel_id: MM_CH_ID, user_id: MM_USER_ID }];
      }
      if (path === "/posts") return { id: "post123", ...(body as Record<string, unknown>) };
      return { ok: true, path };
    });
    const mmUploadAvatarBuffer = vi.fn(async () => true);
    const giteaApi = vi.fn(async () => null);
    const app = appWith({ store, mmApi, mmUploadAvatarBuffer, giteaApi });

    const listMembers = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${MM_CH_ID}/members`,
    });
    expect(listMembers.status).toBe(200);
    expect((listMembers.body as { items: unknown[] }).items).toHaveLength(1);

    const addMember = await dispatch(app, {
      method: "POST",
      path: `/internal/platform/mattermost/channels/${MM_CH_ID}/members`,
      body: { mmUserId: MM_USER_ID },
    });
    expect(addMember.status).toBe(200);

    const removeMember = await dispatch(app, {
      method: "DELETE",
      path: `/internal/platform/mattermost/channels/${MM_CH_ID}/members/${MM_USER_ID}`,
    });
    expect(removeMember.status).toBe(204);

    const addTeamMember = await dispatch(app, {
      method: "POST",
      path: `/internal/platform/mattermost/teams/${MM_TEAM_ID}/members`,
      body: { userId: MM_USER_ID },
    });
    expect(addTeamMember.status).toBe(200);

    const patchTeam = await dispatch(app, {
      method: "PATCH",
      path: `/internal/platform/mattermost/teams/${MM_TEAM_ID}`,
      body: { displayName: "  Alice Studio  " },
    });
    expect(patchTeam.status).toBe(200);
    expect(patchTeam.body).toEqual({ ok: true, teamId: MM_TEAM_ID, displayName: "Alice Studio" });
    expect(mmApi).toHaveBeenCalledWith(
      `/teams/${MM_TEAM_ID}/patch`,
      "PUT",
      { display_name: "Alice Studio" },
    );

    const badTeamPatch = await dispatch(app, {
      method: "PATCH",
      path: `/internal/platform/mattermost/teams/${MM_TEAM_ID}`,
      body: { displayName: "x".repeat(65) },
    });
    expect(badTeamPatch.status).toBe(400);

    mmApi.mockRejectedValueOnce(Object.assign(new Error("not found"), { status: 404 }));
    const missingTeamPatch = await dispatch(app, {
      method: "PATCH",
      path: `/internal/platform/mattermost/teams/${MM_TEAM_ID}`,
      body: { displayName: "Missing" },
    });
    expect(missingTeamPatch.status).toBe(404);

    const postAsCoach = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/mattermost/posts",
      body: { channelId: MM_CH_ID, message: "Hello from coach", pendingPostId: "welcome:abc", as: "coach", uid: "u-alice" },
    });
    expect(postAsCoach.status).toBe(201);
    expect(mmApi).toHaveBeenCalledWith(
      "/posts",
      "POST",
      { channel_id: MM_CH_ID, message: "Hello from coach", pending_post_id: "welcome:abc" },
      "coach-secret-token",
    );

    const uploadAvatar = await dispatch(app, {
      method: "POST",
      path: `/internal/platform/mattermost/users/${MM_USER_ID}/avatar`,
      body: { imageBase64: Buffer.from("png-bytes").toString("base64") },
    });
    expect(uploadAvatar.status).toBe(200);
    expect(mmUploadAvatarBuffer).toHaveBeenCalledOnce();

    const lookupChannel = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/mattermost/lookup",
      body: { kind: "channel", channelId: MM_CH_ID },
    });
    expect(lookupChannel.status).toBe(200);

    const badLookup = await dispatch(app, {
      method: "POST",
      path: "/internal/platform/mattermost/lookup",
      body: { kind: "channel", channelId: "../evil" },
    });
    expect(badLookup.status).toBe(400);

    const putCollab = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/gitea/alice/demo/collaborators/ws-bob",
      body: { permission: "write" },
    });
    expect(putCollab.status).toBe(200);
    expect(giteaApi).toHaveBeenCalledWith("alice", "demo/collaborators/ws-bob", "PUT", { permission: "write" });

    const delCollab = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/gitea/alice/demo/collaborators/ws-bob",
    });
    expect(delCollab.status).toBe(204);
    expect(giteaApi).toHaveBeenCalledWith("alice", "demo/collaborators/ws-bob", "DELETE");

    const badCollab = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/gitea/alice/demo/collaborators/ws-bob",
      body: { permission: "superadmin" },
    });
    expect(badCollab.status).toBe(400);

    mmApi.mockRejectedValueOnce(
      Object.assign(new Error("MM API 500: request id req-409-xyz failed"), { status: 500 }),
    );
    const serverErrorWith409InText = await dispatch(app, {
      method: "POST",
      path: `/internal/platform/mattermost/channels/${MM_CH_ID}/members`,
      body: { mmUserId: MM_USER_ID },
    });
    expect(serverErrorWith409InText.status).toBe(500);
  });

  it("supports control-session deleteByAttachmentId, extended project/channel patches, and user account appearance updates", async () => {
    const baseStore = createDocumentFixtureStore({});
    const accountsMap = new Map<string, Stored<UserAccountRecord>>();
    const store = {
      ...baseStore,
      users: {
        ...baseStore.users,
        accounts: {
          ...baseStore.users.accounts,
          get: async (uid: string) => accountsMap.get(uid) ?? (await baseStore.users.accounts.get(uid)),
          create: async (account: Parameters<typeof baseStore.users.accounts.create>[0]) => {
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

    await store.access.controlSessions.put({
      sessionHash: "sess-a1",
      uid: "u-alice",
      gatewayId: "gw-1",
      createdAt: 100,
      expiresAt: 9_999_999,
      attachmentId: "att-1",
      grant: { workspaceSlug: "alice" },
    });
    await store.access.controlSessions.put({
      sessionHash: "sess-a2",
      uid: "u-alice",
      gatewayId: "gw-1",
      createdAt: 100,
      expiresAt: 9_999_999,
      attachmentId: "att-1",
      grant: { workspaceSlug: "alice" },
    });
    await store.access.controlSessions.put({
      sessionHash: "sess-b1",
      uid: "u-alice",
      gatewayId: "gw-1",
      createdAt: 100,
      expiresAt: 9_999_999,
      attachmentId: "att-2",
      grant: { workspaceSlug: "alice" },
    });

    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "demo",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: true,
      status: "active",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: null,
      agent: null,
      updatedAt: 100,
    });
    await store.workspaces.channels.put({
      scope: { workspaceSlug: "alice", projectSlug: null },
      channelId: "general",
      kind: "general",
      mattermostChannelId: MM_CH_ID,
      archivedAt: null,
      createdBy: "u-alice",
      createdAt: 100,
    });
    await store.workspaces.channels.put({
      scope: { workspaceSlug: "alice", projectSlug: "demo" },
      channelId: "general",
      kind: "general",
      mattermostChannelId: "b1b2c3d4e5f6g7h8i9j0k1l2m3",
      archivedAt: null,
      createdBy: "u-alice",
      createdAt: 100,
    });

    const app = appWith({ store });

    const delAtt = await dispatch(app, {
      method: "DELETE",
      path: "/internal/platform/control-sessions/by-attachment/att-1",
    });
    expect(delAtt.status).toBe(204);
    expect(await store.access.controlSessions.get("sess-a1")).toBeNull();
    expect(await store.access.controlSessions.get("sess-a2")).toBeNull();
    expect(await store.access.controlSessions.get("sess-b1")).not.toBeNull();

    const patchProjectStr = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/projects/demo",
      body: {
        canvasFile: "HOME.md",
        recipe: "astro-static",
        previewSettings: { port: 4321 },
        memberCount: 4,
        pendingDeletion: true,
      },
    });
    expect(patchProjectStr.status).toBe(200);
    expect(patchProjectStr.body).toMatchObject({
      canvasFile: "HOME.md",
      recipe: "astro-static",
      previewSettings: { port: 4321 },
      memberCount: 4,
      pendingDeletion: true,
    });

    const patchProjectObj = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/projects/demo",
      body: { recipe: { id: "vite-static" }, pendingDeletion: false },
    });
    expect(patchProjectObj.status).toBe(200);
    expect(patchProjectObj.body).toMatchObject({
      recipe: { id: "vite-static" },
      pendingDeletion: false,
    });

    const patchProjectNull = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/projects/demo",
      body: { recipe: null, canvasFile: null },
    });
    expect(patchProjectNull.status).toBe(200);
    expect(patchProjectNull.body).toMatchObject({ recipe: null, canvasFile: null });

    const patchWsChannel = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/channels/general",
      body: { purpose: "Workspace announcements" },
    });
    expect(patchWsChannel.status).toBe(200);
    expect(patchWsChannel.body).toMatchObject({ channelId: "general", purpose: "Workspace announcements" });

    const patchProjChannel = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/channels/general?projectSlug=demo",
      body: { purpose: "Demo discussion" },
    });
    expect(patchProjChannel.status).toBe(200);
    expect(patchProjChannel.body).toMatchObject({
      scope: { workspaceSlug: "alice", projectSlug: "demo" },
      purpose: "Demo discussion",
    });

    const clearChannelPurpose = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/channels/general?projectSlug=demo",
      body: { purpose: null },
    });
    expect(clearChannelPurpose.status).toBe(200);
    expect(clearChannelPurpose.body).toMatchObject({ purpose: null });

    const badChannelPatch = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/workspaces/alice/channels/general",
      body: { purpose: 42 },
    });
    expect(badChannelPatch.status).toBe(400);

    const putAccount = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/u-ada/account",
      body: {
        name: "ada",
        email: "ada@example.test",
        displayName: "Ada Lovelace",
        avatarObjectPath: "avatars/u-ada/user.jpg",
      },
    });
    expect(putAccount.status).toBe(201);
    expect(putAccount.body).toMatchObject({
      uid: "u-ada",
      name: "ada",
      email: "ada@example.test",
      displayName: "Ada Lovelace",
      avatarObjectPath: "avatars/u-ada/user.jpg",
    });

    const patchAccount = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/users/u-ada/account",
      body: { displayName: "Countess Ada", avatarObjectPath: null },
    });
    expect(patchAccount.status).toBe(200);
    expect(patchAccount.body).toMatchObject({
      uid: "u-ada",
      displayName: "Countess Ada",
      avatarObjectPath: null,
    });

    const badPutUid = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/users/a%2Fb/account",
      body: { name: "bad", email: "bad@example.test" },
    });
    expect(badPutUid.status).toBe(400);
    expect(badPutUid.body).toEqual({ error: "invalid_uid" });

    const badPatchUid = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/users/a%2Fb/account",
      body: { displayName: "Nope" },
    });
    expect(badPatchUid.status).toBe(400);
    expect(badPatchUid.body).toEqual({ error: "invalid_uid" });

    const badAvatarPatch = await dispatch(app, {
      method: "PATCH",
      path: "/internal/platform/users/u-ada/account",
      body: { avatarObjectPath: "../secrets/key" },
    });
    expect(badAvatarPatch.status).toBe(400);
  });

  it("wires stock platform-state defaults for canvas file, channel purpose, profile appearance, project recipes, and delivery intents", async () => {
    const store = createDocumentFixtureStore({});
    await store.users.records.create({ uid: "u-ada", createdAt: 100 });
    await store.users.records.patch("u-ada", {
      displayName: "Ada",
      avatarObjectPath: "avatars/u-ada/user.jpg",
    });
    await store.workspaces.projects.put({
      workspaceSlug: "ada",
      projectSlug: "site",
      ownerUid: "u-ada",
      ownerActive: true,
      giteaRepoName: "site",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "public",
      checkoutEnabled: true,
      status: "active",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: null,
      agent: null,
      canvasFile: "DOCS.md",
      recipe: "astro-static",
      updatedAt: 100,
    });
    await store.workspaces.channels.put({
      scope: { workspaceSlug: "ada", projectSlug: "site" },
      channelId: "general",
      kind: "general",
      mattermostChannelId: MM_CH_ID,
      purpose: "Ship the site",
      archivedAt: null,
      createdBy: "u-ada",
      createdAt: 100,
    });

    const readCanvas = platformStatePublicCanvasFile(store);
    expect(await readCanvas("ada", "site")).toBe("DOCS.md");
    expect(await readCanvas("ada", "missing")).toBeNull();

    const readPurpose = platformStateSessionChannelPurpose(store);
    const storedChannel = (await store.workspaces.channels.get({ workspaceSlug: "ada", projectSlug: "site" }, "general"))!;
    expect(await readPurpose(storedChannel)).toBe("Ship the site");

    const png = await sharp({ create: { width: 8, height: 8, channels: 3, background: "green" } }).png().toBuffer();
    const download = vi.fn(async () => ({ bytes: png, revision: "v7" }));
    const readProfile = platformStateUserProfileAppearance(store, () => ({ download }));
    const appearance = await readProfile("u-ada");
    expect(appearance.displayName).toBe("Ada");
    expect(appearance.avatar?.revision).toBe("blob:avatars/u-ada/user.jpg:v7");
    const jpeg = await appearance.avatar!.read();
    expect(await sharp(jpeg).metadata()).toMatchObject({ format: "jpeg", width: 256, height: 256 });
    expect(download).toHaveBeenCalledWith("avatars/u-ada/user.jpg");

    const records = platformStateBrokerRecords(store);
    expect(await records.userDocuments.projectRecipes("ada")).toEqual(new Map([["site", "astro-static"]]));

    const first = await store.projectAgentDeliveryIntents.openIntent(
      { workspaceId: "ada", projectSlug: "site" },
      "handoff",
      { startedAt: 1_000 },
    );
    const second = await store.projectAgentDeliveryIntents.openIntent(
      { workspaceId: "ada", projectSlug: "site" },
      "handoff",
      { startedAt: 2_000 },
    );
    await first.update({ postAttempted: true });
    await expect(second.update({ postAttempted: true })).rejects.toBeInstanceOf(DeliveryIntentReplacedError);
  });

  it("writes project files via PUT /files with strict validation and external repo guard", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "gw-1" } },
      },
      "users/u-bob": {
        username: "bob",
        provisioning: { openclaw: { slug: "bob", gatewayId: "gw-2" } },
      },
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "demo",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: null,
      agent: null,
      updatedAt: 100,
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "ghproj",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "ghproj",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: { provider: "github", owner: "octo", repo: "app" },
      agent: null,
      updatedAt: 100,
    });

    const writeGiteaFile = vi.fn(async (input: { path: string }) => ({
      path: input.path,
      sha: "deadbeef1234567890",
    }));
    const app = appWith({ store, writeGiteaFile });

    const okRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: {
        path: "docs/playbook.md",
        content: "# Starter Playbook\n",
        message: "chore: add starter playbook",
        branch: "main",
        actorUid: "u-bob",
      },
    });
    expect(okRes.status).toBe(200);
    expect(okRes.body).toEqual({
      ok: true,
      path: "docs/playbook.md",
      sha: "deadbeef1234567890",
    });
    expect(writeGiteaFile).toHaveBeenCalledWith({
      sudoUser: "ws-bob",
      org: "alice",
      repo: "demo",
      path: "docs/playbook.md",
      content: "# Starter Playbook\n",
      message: "chore: add starter playbook",
      branch: "main",
    });

    const escapeRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "../escape", content: "bad", message: "nope" },
    });
    expect(escapeRes.status).toBe(400);

    const missingRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/missing/files",
      body: { path: "README.md", content: "hi", message: "init" },
    });
    expect(missingRes.status).toBe(404);

    const externalRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/ghproj/files",
      body: { path: "README.md", content: "hi", message: "init" },
    });
    expect(externalRes.status).toBe(409);
    expect(externalRes.body).toEqual({ error: "external_repo_not_supported" });

    const oversizedRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "big.txt", content: "a".repeat(1_048_577), message: "too big" },
    });
    expect(oversizedRes.status).toBe(400);
    expect(oversizedRes.body).toEqual({ error: "invalid_file_content" });

    const badMsgRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "   " },
    });
    expect(badMsgRes.status).toBe(400);
    expect(badMsgRes.body).toEqual({ error: "invalid_commit_message" });

    const longMsgRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "m".repeat(501) },
    });
    expect(longMsgRes.status).toBe(400);
    expect(longMsgRes.body).toEqual({ error: "invalid_commit_message" });

    const dotPathRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "docs/./playbook.md", content: "ok", message: "msg" },
    });
    expect(dotPathRes.status).toBe(400);

    const trailingSlashRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "docs/", content: "ok", message: "msg" },
    });
    expect(trailingSlashRes.status).toBe(400);

    writeGiteaFile.mockRejectedValueOnce(new Error("Gitea API 404"));
    const branchNotFoundRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "msg", branch: "no-such-branch" },
    });
    expect(branchNotFoundRes.status).toBe(404);
    expect(branchNotFoundRes.body).toEqual({ error: "not_found" });

    writeGiteaFile.mockRejectedValueOnce(new Error("Gitea API 409"));
    const conflictRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "msg", sha: "deadbeef" },
    });
    expect(conflictRes.status).toBe(409);
    expect(conflictRes.body).toEqual({ error: "file_conflict" });

    writeGiteaFile.mockRejectedValueOnce(new Error("Gitea API 422"));
    const unprocessableRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "msg" },
    });
    expect(unprocessableRes.status).toBe(422);
    expect(unprocessableRes.body).toEqual({ error: "invalid_git_write" });

    const badShaRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "update", sha: "not-a-sha!" },
    });
    expect(badShaRes.status).toBe(400);
    expect(badShaRes.body).toEqual({ error: "invalid_sha" });

    const badBranchRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "update", branch: "../main" },
    });
    expect(badBranchRes.status).toBe(400);
    expect(badBranchRes.body).toEqual({ error: "invalid_branch" });

    writeGiteaFile.mockClear();
    const unknownActorRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "update", actorUid: "u-missing" },
    });
    expect(unknownActorRes.status).toBe(404);
    expect(unknownActorRes.body).toEqual({ error: "unknown_actor" });
    expect(writeGiteaFile).not.toHaveBeenCalled();

    writeGiteaFile.mockRejectedValueOnce(new Error("Gitea API 403"));
    const forbiddenRes = await dispatch(app, {
      method: "PUT",
      path: "/internal/platform/workspaces/alice/projects/demo/files",
      body: { path: "README.md", content: "ok", message: "update", actorUid: "u-bob" },
    });
    expect(forbiddenRes.status).toBe(403);
    expect(forbiddenRes.body).toEqual({ error: "forbidden" });
  });

  it("lists normalized project commits via GET /commits, validates queries, and handles empty repos", async () => {
    const store = createDocumentFixtureStore({
      "users/u-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "gw-1" } },
      },
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "demo",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "demo",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: null,
      agent: null,
      updatedAt: 100,
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "ghproj",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: "ghproj",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: { provider: "github", owner: "octo", repo: "app" },
      agent: null,
      updatedAt: 100,
    });
    const workingCopyId = "0123456789abcdef0123456789abcdef";
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "ghready",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: null,
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: {
        provider: "github",
        owner: "octo",
        repo: "ready-app",
        workingCopy: {
          id: workingCopyId,
          repositoryId: 42,
          baseBranch: "main",
          baseCommit: "a".repeat(40),
          ready: true,
        },
      },
      agent: null,
      updatedAt: 100,
    });
    await store.workspaces.projects.put({
      workspaceSlug: "alice",
      projectSlug: "ghnotready",
      ownerUid: "u-alice",
      ownerActive: true,
      giteaRepoName: null,
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: null,
      status: "building",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: "active",
      repoSource: {
        provider: "github",
        owner: "octo",
        repo: "pending-app",
        workingCopy: {
          id: "fedcba9876543210fedcba9876543210",
          repositoryId: 43,
          baseBranch: "main",
          baseCommit: "b".repeat(40),
          ready: false,
        },
      },
      agent: null,
      updatedAt: 100,
    });

    const giteaApi = vi.fn(async () => [
      {
        sha: "a1b2c3d4e5f6",
        commit: {
          tree: { sha: "11223344556677889900aabbccddeeff00112233" },
          message: "feat: ship v1\n",
          committer: { date: "2026-11-29T12:00:01Z" },
          author: { name: "Alice", date: "2026-11-29T12:00:00Z" },
        },
      },
      {
        sha: "f6e5d4c3b2a1",
        commit: {
          message: "chore: init",
          author: { date: "2026-11-28T10:00:00Z" },
        },
        author: { login: "ws-alice" },
      },
    ]);
    const giteaFetchArchive = vi.fn(async () => ({
      status: 200,
      contentType: "application/gzip",
      body: Buffer.from("tar-bytes"),
    }));
    const app = appWith({ store, giteaApi, giteaFetchArchive });

    const listRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits?limit=10&sha=main",
    });
    expect(listRes.status).toBe(200);
    expect(listRes.body).toEqual({
      commits: [
        {
          sha: "a1b2c3d4e5f6",
          treeSha: "11223344556677889900aabbccddeeff00112233",
          message: "feat: ship v1\n",
          committedAt: "2026-11-29T12:00:01Z",
          authorName: "Alice",
        },
        {
          sha: "f6e5d4c3b2a1",
          treeSha: null,
          message: "chore: init",
          committedAt: "2026-11-28T10:00:00Z",
          authorName: "ws-alice",
        },
      ],
    });
    expect(giteaApi).toHaveBeenCalledWith("alice", "demo/commits?limit=10&sha=main", "GET");

    const ghReadyCommits = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/ghready/commits",
    });
    expect(ghReadyCommits.status).toBe(200);
    expect(giteaApi).toHaveBeenLastCalledWith(
      "alice",
      `github_checkpoint_${workingCopyId}/commits?limit=30`,
      "GET",
    );

    const ghReadyArchive = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/ghready/archive?ref=main&format=tar.gz",
    });
    expect(ghReadyArchive.status).toBe(200);
    expect(giteaFetchArchive).toHaveBeenLastCalledWith({
      org: "alice",
      repo: `github_checkpoint_${workingCopyId}`,
      ref: "main",
      format: "tar.gz",
    });

    const ghNotReadyArchive = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/ghnotready/archive?ref=main&format=tar.gz",
    });
    expect(ghNotReadyArchive.status).toBe(409);
    expect(ghNotReadyArchive.body).toEqual({ error: "external_repo_not_supported" });

    const bundleArchive = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/archive?ref=a1b2c3d4e5f6&format=bundle",
    });
    expect(bundleArchive.status).toBe(200);
    expect(giteaFetchArchive).toHaveBeenLastCalledWith({
      org: "alice",
      repo: "demo",
      ref: "a1b2c3d4e5f6",
      format: "bundle",
    });
    expect(bundleArchive.headers["content-disposition"]).toBe('attachment; filename="demo.bundle"');

    const bundleFetch = vi.fn(async () => new Response(Buffer.from("# v2 git bundle\n"), { status: 200 }));
    const fetchedBundle = await defaultFetchGiteaArchive(
      { org: "alice", repo: "demo", ref: "a1b2c3d4e5f6", format: "bundle" },
      bundleFetch as unknown as typeof fetch,
      "http://gitea.local:3000",
      () => "tok",
    );
    expect(fetchedBundle).toEqual({
      status: 200,
      contentType: "application/octet-stream",
      body: Buffer.from("# v2 git bundle\n"),
    });
    expect(bundleFetch).toHaveBeenCalledWith(
      "http://gitea.local:3000/api/v1/repos/alice/demo/archive/a1b2c3d4e5f6.bundle",
      expect.objectContaining({
        method: "GET",
        redirect: "error",
        headers: { Authorization: "token tok" },
      }),
    );

    const ghNotReadyCommits = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/ghnotready/commits",
    });
    expect(ghNotReadyCommits.status).toBe(409);
    expect(ghNotReadyCommits.body).toEqual({ error: "external_repo_not_supported" });

    const defaultLimitRes = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits",
    });
    expect(defaultLimitRes.status).toBe(200);
    expect(giteaApi).toHaveBeenLastCalledWith("alice", "demo/commits?limit=30", "GET");

    const badLimitZero = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits?limit=0",
    });
    expect(badLimitZero.status).toBe(400);
    expect(badLimitZero.body).toEqual({ error: "invalid_limit" });

    const badLimitHigh = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits?limit=101",
    });
    expect(badLimitHigh.status).toBe(400);
    expect(badLimitHigh.body).toEqual({ error: "invalid_limit" });

    const badSha = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits?sha=../evil",
    });
    expect(badSha.status).toBe(400);
    expect(badSha.body).toEqual({ error: "invalid_sha" });

    const externalCommits = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/ghproj/commits",
    });
    expect(externalCommits.status).toBe(409);
    expect(externalCommits.body).toEqual({ error: "external_repo_not_supported" });

    const missingProject = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/missing/commits",
    });
    expect(missingProject.status).toBe(404);

    giteaApi.mockRejectedValueOnce(new Error("Gitea API 409"));
    const emptyRepo409 = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits",
    });
    expect(emptyRepo409.status).toBe(200);
    expect(emptyRepo409.body).toEqual({ commits: [] });

    giteaApi.mockRejectedValueOnce(new Error("Gitea API 404"));
    const missingRef404 = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits?sha=typo-branch",
    });
    expect(missingRef404.status).toBe(404);
    expect(missingRef404.body).toEqual({ error: "not_found" });

    giteaApi.mockRejectedValueOnce(
      Object.assign(new Error("Gitea API 500: trace-409-err"), { status: 500 }),
    );
    const serverErr = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/workspaces/alice/projects/demo/commits",
    });
    expect(serverErr.status).toBe(500);
  });

  it("defaultWriteGiteaFile uses POST for creates, PUT with sha for updates, encodes UTF-8 and path segments", async () => {
    const callAsUser = vi.fn(async () => ({
      content: { path: "docs/my guide.md", sha: "cafebabe01" },
    }));

    const created = await defaultWriteGiteaFile(
      {
        sudoUser: "ws-alice",
        org: "alice",
        repo: "demo",
        path: "docs/my guide.md",
        content: "Hello 🐙 世界\n",
        message: "create guide",
        branch: "main",
      },
      callAsUser,
    );
    expect(created).toEqual({ path: "docs/my guide.md", sha: "cafebabe01" });
    expect(callAsUser).toHaveBeenCalledWith(
      "ws-alice",
      "alice",
      "demo/contents/docs/my%20guide.md",
      "POST",
      {
        message: "create guide",
        content: Buffer.from("Hello 🐙 世界\n", "utf8").toString("base64"),
        branch: "main",
      },
    );

    const updated = await defaultWriteGiteaFile(
      {
        sudoUser: "ws-alice",
        org: "alice",
        repo: "demo",
        path: "docs/my guide.md",
        content: "Updated",
        message: "update guide",
        sha: "cafebabe01",
      },
      callAsUser,
    );
    expect(updated).toEqual({ path: "docs/my guide.md", sha: "cafebabe01" });
    expect(callAsUser).toHaveBeenLastCalledWith(
      "ws-alice",
      "alice",
      "demo/contents/docs/my%20guide.md",
      "PUT",
      {
        message: "update guide",
        content: Buffer.from("Updated", "utf8").toString("base64"),
        sha: "cafebabe01",
      },
    );
  });

  it("lists Mattermost channel post metadata via GET /mattermost/channels/:channelId/posts", async () => {
    const channelId = "cccccccccccccccccccccccccc";
    const postA = "aaaaaaaaaaaaaaaaaaaaaaaaaa";
    const postB = "bbbbbbbbbbbbbbbbbbbbbbbbbb";
    const mmApi = vi.fn(async () => ({
      order: [postA, postB],
      posts: {
        [postA]: {
          id: postA,
          user_id: MM_USER_ID,
          create_at: 1_700_000_000_000,
          delete_at: 0,
          type: "",
          message: "private chat content must be stripped",
          props: { secret: true },
        },
        [postB]: {
          id: postB,
          user_id: MM_USER_ID,
          create_at: 1_700_000_001_000,
          delete_at: 0,
          type: "system_join_channel",
          message: "joined",
        },
      },
    }));
    const app = appWith({ mmApi });

    const res = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts?perPage=50&before=${postB}`,
    });
    expect(res.status).toBe(200);
    expect(res.body).toEqual({
      order: [postA, postB],
      posts: {
        [postA]: {
          id: postA,
          user_id: MM_USER_ID,
          create_at: 1_700_000_000_000,
          delete_at: 0,
          type: "",
        },
        [postB]: {
          id: postB,
          user_id: MM_USER_ID,
          create_at: 1_700_000_001_000,
          delete_at: 0,
          type: "system_join_channel",
        },
      },
    });
    expect(JSON.stringify(res.body)).not.toContain("private chat content");
    expect(mmApi).toHaveBeenCalledWith(
      `/channels/${channelId}/posts?per_page=50&before=${postB}`,
    );

    const defaultRes = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts`,
    });
    expect(defaultRes.status).toBe(200);
    expect(mmApi).toHaveBeenLastCalledWith(`/channels/${channelId}/posts?per_page=100`);

    const badChannel = await dispatch(app, {
      method: "GET",
      path: "/internal/platform/mattermost/channels/not-valid/posts",
    });
    expect(badChannel.status).toBe(400);
    expect(badChannel.body).toEqual({ error: "invalid_channel_id" });

    const badPerPage = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts?perPage=201`,
    });
    expect(badPerPage.status).toBe(400);
    expect(badPerPage.body).toEqual({ error: "invalid_pagination" });

    const badPerPageText = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts?perPage=1e2`,
    });
    expect(badPerPageText.status).toBe(400);
    expect(badPerPageText.body).toEqual({ error: "invalid_pagination" });

    const badBefore = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts?before=bad-id`,
    });
    expect(badBefore.status).toBe(400);
    expect(badBefore.body).toEqual({ error: "invalid_before_post_id" });

    mmApi.mockRejectedValueOnce(Object.assign(new Error("MM 404"), { status: 404 }));
    const notFound = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts`,
    });
    expect(notFound.status).toBe(404);
    expect(notFound.body).toEqual({ error: "not_found" });

    mmApi.mockResolvedValueOnce("unexpected" as never);
    const malformed = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts`,
    });
    expect(malformed.status).toBe(502);
    expect(malformed.body).toEqual({ error: "invalid_mattermost_response" });

    mmApi.mockResolvedValueOnce({
      order: [postA],
      posts: {
        [postA]: { id: postA, user_id: MM_USER_ID, create_at: 100, delete_at: "0", type: "" },
      },
    } as never);
    const badField = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts`,
    });
    expect(badField.status).toBe(502);
    expect(badField.body).toEqual({ error: "invalid_mattermost_response" });

    mmApi.mockResolvedValueOnce({
      order: [postA, postB],
      posts: {
        [postA]: { id: postA, user_id: MM_USER_ID, create_at: 100, delete_at: 0, type: "" },
      },
    } as never);
    const danglingOrder = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts`,
    });
    expect(danglingOrder.status).toBe(502);
    expect(danglingOrder.body).toEqual({ error: "invalid_mattermost_response" });

    mmApi.mockResolvedValueOnce({
      order: [123],
      posts: {},
    } as never);
    const badOrder = await dispatch(app, {
      method: "GET",
      path: `/internal/platform/mattermost/channels/${channelId}/posts`,
    });
    expect(badOrder.status).toBe(502);
    expect(badOrder.body).toEqual({ error: "invalid_mattermost_response" });
  });
});
