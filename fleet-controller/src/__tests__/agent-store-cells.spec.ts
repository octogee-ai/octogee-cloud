import { describe, expect, it, vi } from "vitest";
import express from "express";
import rateLimit from "express-rate-limit";
import request from "supertest";
import { readFile } from "node:fs/promises";
import type { AgentStoreGatewayIdentity } from "@octogee/core/agent-store-credentials";
import { CrossCellMigrationError } from "@octogee/shared/types/agent-store-cells";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { KubectlSubprocess } from "../auth-secret-ensurer.js";
import {
  createGatewayCredentialEnsurers,
  resolveStoredGatewayAgentStoreShardId,
} from "../gateway-credential-ensurers.js";
import { addAdminAccountRoutes } from "../admin-account-router.js";
import { createMigrationAgentStorePreparer } from "../migration-agent-stores.js";
import { createMigrateUserHandler } from "../handlers/migrate-user.js";
import { revertUserToShared, selectHealthiestSharedGateway } from "../desired-placement.js";
import { loadUserCleanupContext } from "../lib/user-ops/cleanup-context.js";

const b64 = (value: string) => Buffer.from(value).toString("base64");
const secretJson = (data: Record<string, string>) =>
  JSON.stringify({ data: Object.fromEntries(Object.entries(data).map(([key, value]) => [key, b64(value)])) });

describe("fleet-controller agent-store cell routing and isolation", () => {
  it("injects cell-specific OPENCLAW_AGENT_STORE_DSN into shared and isolated gateway secrets and refuses owner/gateway cell mismatch", async () => {
    const patches: Record<string, Array<{ op: string; path: string; value: string }>> = {};
    const auth = { ensureAuthSecret: vi.fn(async () => undefined) };
    const gateways: Record<string, { gatewayClass: "shared" | "isolated"; ownerUid: string | null; builderSlug: string | null; desiredStatus: string; agentStoreShardId?: string }> = {
      "shared-c2": { gatewayClass: "shared", ownerUid: null, builderSlug: null, desiredStatus: "running", agentStoreShardId: "agent_store_02" },
      "iso-bob": { gatewayClass: "isolated", ownerUid: "uid-bob", builderSlug: "bob", desiredStatus: "running" },
      "iso-mismatch": { gatewayClass: "isolated", ownerUid: "uid-bob", builderSlug: "bob", desiredStatus: "running", agentStoreShardId: "agent_store_01" },
    };
    const users: Record<string, { agentStoreShardId?: string }> = {
      "uid-bob": { agentStoreShardId: "agent_store_02" },
    };
    const cellClientDsns: Record<string, string> = {
      agent_store_01: "postgresql://cell1.internal:5432/agent_store_01",
      agent_store_02: "postgresql://cell2.internal:5432/agent_store_02",
    };

    const provisionAgentStore = vi.fn(async (identity: AgentStoreGatewayIdentity, assertCurrent: () => Promise<void>) => {
      await assertCurrent();
      const shard = identity.agentStoreShardId ?? "agent_store_01";
      const url = new URL(cellClientDsns[shard]!);
      url.username = `octogee_gateway_${identity.gatewayId}`;
      url.password = identity.token;
      return url.toString();
    });

    const runKubectl = vi.fn<KubectlSubprocess>(async (args) => {
      if (args[0] === "get") {
        return { code: 0, stdout: secretJson({ token: "tok-123" }), stderr: "" };
      }
      const secretName = args[2]!;
      const fileArg = args.find((arg) => arg.startsWith("--patch-file="))!;
      patches[secretName] = JSON.parse(await readFile(fileArg.slice("--patch-file=".length), "utf8"));
      return { code: 0, stdout: "", stderr: "" };
    });

    const { ensureGatewayCredentials } = createGatewayCredentialEnsurers({
      auth,
      readGateway: async (id) => gateways[id] ?? null,
      readUser: async (uid) => users[uid] ?? null,
      provisionAgentStore,
      runKubectl,
      resolveAgentStoreClientDsn: (shardId) => cellClientDsns[shardId ?? "agent_store_01"]!,
    });

    await ensureGatewayCredentials({ namespace: "octogee", gatewayId: "shared-c2" });
    const sharedPatchDsn = Buffer.from(
      patches["gateway-auth-token-shared-c2"]!.find((op) => op.path === "/data/agent-store-dsn")!.value,
      "base64",
    ).toString("utf8");
    expect(sharedPatchDsn).toBe("postgresql://octogee_gateway_shared-c2:tok-123@cell2.internal:5432/agent_store_02");

    await ensureGatewayCredentials({ namespace: "octogee", gatewayId: "iso-bob" });
    const isoPatchDsn = Buffer.from(
      patches["gateway-auth-token-iso-bob"]!.find((op) => op.path === "/data/agent-store-dsn")!.value,
      "base64",
    ).toString("utf8");
    expect(isoPatchDsn).toBe("postgresql://octogee_gateway_iso-bob:tok-123@cell2.internal:5432/agent_store_02");
    expect(provisionAgentStore).toHaveBeenLastCalledWith(
      {
        gatewayId: "iso-bob",
        gatewayClass: "isolated",
        token: "tok-123",
        agentStoreShardId: "agent_store_02",
        user: { uid: "uid-bob", slug: "bob", agentStoreShardId: "agent_store_02" },
      },
      expect.any(Function),
    );

    await expect(
      ensureGatewayCredentials({ namespace: "octogee", gatewayId: "iso-mismatch" }),
    ).rejects.toThrow(CrossCellMigrationError);
  });

  it("refuses cross-cell agent-store ownership handoff and allows same-cell Shared ↔ Isolated and Shared-A ↔ Shared-B handoffs", async () => {
    const ensureCredentials = vi.fn(async () => undefined);
    const transferOwnership = vi.fn(async () => undefined);

    const prepare = createMigrationAgentStorePreparer({
      readGateway: async (id) => {
        if (id === "shared-c1") return { gatewayClass: "shared", ownerUid: null, builderSlug: null, agentStoreShardId: "agent_store_01" };
        if (id === "shared-c2-a") return { gatewayClass: "shared", ownerUid: null, builderSlug: null, agentStoreShardId: "agent_store_02" };
        if (id === "shared-c2-b") return { gatewayClass: "shared", ownerUid: null, builderSlug: null, agentStoreShardId: "agent_store_02" };
        if (id === "iso-bob") return { gatewayClass: "isolated", ownerUid: "uid-bob", builderSlug: "bob", agentStoreShardId: "agent_store_02" };
        return null;
      },
      readUserBySlug: async () => ({ uid: "uid-bob", slug: "bob", agentStoreShardId: "agent_store_02" }),
      ensureCredentials,
      transferOwnership,
    });

    await expect(prepare("shared-c1", "bob")).rejects.toThrow(CrossCellMigrationError);
    expect(ensureCredentials).not.toHaveBeenCalled();
    expect(transferOwnership).not.toHaveBeenCalled();

    await prepare("iso-bob", "bob");
    await prepare("shared-c2-b", "bob");
    expect(transferOwnership).toHaveBeenNthCalledWith(
      1,
      { uid: "uid-bob", slug: "bob", agentStoreShardId: "agent_store_02" },
      { gatewayClass: "isolated", gatewayId: "iso-bob", agentStoreShardId: "agent_store_02" },
    );
    expect(transferOwnership).toHaveBeenNthCalledWith(
      2,
      { uid: "uid-bob", slug: "bob", agentStoreShardId: "agent_store_02" },
      { gatewayClass: "shared", gatewayId: "shared-c2-b", agentStoreShardId: "agent_store_02" },
    );
  });

  it("refuses cross-cell migrate-user before quiesce with structured error", async () => {
    const quiesce = vi.fn();
    const setAssignmentState = vi.fn();
    const handler = createMigrateUserHandler({
      readUser: async () => ({ slug: "alice", currentGatewayId: "shared-c1", agentStoreShardId: "agent_store_01" }),
      resolveSourcePlacement: async () => ({ release: 1, gatewayClass: "shared", epoch: 1, agentStoreShardId: "agent_store_01" }),
      resolveTargetPlacement: async () => ({ ok: true, release: 1, gatewayClass: "shared", agentStoreShardId: "agent_store_02" }),
      readOperation: async () => null,
      readUserAgentIds: async () => [],
      readUserSnapshot: async () => null,
      readGatewaySystemConfigCommit: async () => null,
      readOpenClawBuild: async () => null,
      commitCutover: vi.fn(),
      readScheduleTransfer: async () => null,
      saveScheduleTransfer: vi.fn(),
      recordScheduleRestore: vi.fn(),
      resolveGatewayUrl: async () => "http://gw",
      buildClient: () => ({ quiesce }) as never,
      setAssignmentState,
      readGatewayRootFence: async () => null,
      commitV2Cutover: vi.fn(),
      useDurableMigration: async () => false,
      findPreemptedVm: async () => null,
      prepareNativeVmReturn: async () => null,
      retireNativeSchedulerBeforeStage: vi.fn(),
      reportMigrationProgress: vi.fn(),
      recordMigrationProgress: vi.fn(),
      genMigrationId: (id) => `mig-${id}`,
      now: () => 1_000,
      sleep: async () => undefined,
      log: vi.fn(),
    });

    const result = await handler(
      {
        id: "op-cross-cell",
        kind: "migrate-user",
        status: "running",
        createdAt: 1,
        createdBy: "admin",
        startedAt: 2,
        completedAt: null,
        input: { uid: "uid-alice", fromGatewayId: "shared-c1", toGatewayId: "shared-c2" },
        steps: [],
      },
      {
        reportStep: vi.fn(async () => undefined),
      },
    );

    expect(result.success).toBe(false);
    expect(result.rolledBack).toBe(false);
    expect(result.error).toContain("cross-cell-agent-store-mismatch");
    expect(quiesce).not.toHaveBeenCalled();
    expect(setAssignmentState).not.toHaveBeenCalled();
  });

  it("pins desired-placement shared gateway fallback to the user's cell and preserves agentStoreShardId in cleanup context", async () => {
    const now = 50_000;
    const sharedRoot = (gatewayId: string, agentStoreShardId: string) => ({
      gatewayId,
      createdAt: 1,
      createdBy: "test",
      updatedAt: 1,
      updatedBy: "test",
      latestRelease: 1,
      desiredRelease: 1,
      liveRelease: 1,
      desiredStatus: "running",
      configSchemaVersion: 1,
      profile: null,
      gatewayClass: "shared",
      imageProfile: "standard",
      sizingTier: null,
      gcpProject: null,
      gatewayContainerSecurityContext: null,
      serviceAccountName: null,
      serviceAccount: null,
      builderAccess: null,
      ownerUid: null,
      builderSlug: null,
      modelBrokerLimits: null,
      agentStoreShardId,
    });
    const runtime = (gatewayId: string) => ({
      docKind: "runtime",
      gatewayId,
      release: 1,
      lifecycle: "serving",
      createdAt: 1,
      createdByOperationId: null,
      helm: {
        releaseName: `octogee-gw-${gatewayId}`,
        deploymentName: `octogee-gateway-${gatewayId}`,
        gatewayServiceName: `octogee-gateway-${gatewayId}`,
        gatewayEdgeServiceName: `gateway-edge-${gatewayId}`,
        serviceAccountName: "octogee-gateway",
        imageRepository: "registry/gw",
        imageTag: "v1",
        replicas: 1,
        availableReplicas: 1,
        lastAppliedAt: 1,
      },
      heartbeat: {
        status: "ready",
        lastHeartbeatAt: now,
        version: "v1",
        openclawVersion: "1.0.0",
        internalUrl: `http://${gatewayId}:8080`,
        startedAt: 1,
        mountedCustomers: [],
        migratingIn: [],
      },
      lastError: { message: null, at: null },
    });

    const store = createDocumentFixtureStore({
      "gateways/shared-c1": sharedRoot("shared-c1", "agent_store_01"),
      "gateways/shared-c2": sharedRoot("shared-c2", "agent_store_02"),
      "glmGateways/shared-c1": runtime("shared-c1"),
      "glmGateways/shared-c2": runtime("shared-c2"),
      "users/uid-bob": {
        onboardingStep: "complete",
        agentStoreShardId: "agent_store_02",
        provisioning: { status: "complete", openclaw: { slug: "bob" } },
      },
    });

    const roots = await store.gateways.roots.list();
    const runtimes = await store.fleetRegistry.list();
    expect(
      selectHealthiestSharedGateway({ roots, runtimes, assignments: [], now, agentStoreShardId: "agent_store_02" })?.gatewayId,
    ).toBe("shared-c2");
    expect(
      selectHealthiestSharedGateway({ roots, runtimes, assignments: [], now, agentStoreShardId: "agent_store_03" }),
    ).toBeNull();

    const reverted = await revertUserToShared({ store, now: () => now }, "uid-bob");
    expect(reverted.ok).toBe(true);
    if (reverted.ok) {
      expect(reverted.gatewayId).toBe("shared-c2");
    }

    const cleanup = await loadUserCleanupContext(
      {
        store,
        accounts: {
          get: async () => ({
            uid: "uid-bob",
            username: "bob",
            email: "bob@example.com",
            displayName: "Bob",
            lastActive: 1,
            planInputs: {},
            usage: {},
            mattermostUsername: "bob",
          }),
          getMany: async () => new Map(),
          list: async () => new Map(),
        },
        product: null,
      },
      "uid-bob",
    );
    expect(cleanup?.agentStoreShardId).toBe("agent_store_02");
  });

  it("uses the same isolated-owner cell resolution for issuance, revocation, retirement verification, and migration handoff", async () => {
    const store = createDocumentFixtureStore({
      "users/uid-bob": {
        onboardingStep: "complete",
        agentStoreShardId: "agent_store_02",
        provisioning: { status: "complete", openclaw: { slug: "bob" } },
      },
      "gateways/iso-bob-unset": {
        gatewayId: "iso-bob-unset",
        createdAt: 1,
        createdBy: "test",
        updatedAt: 1,
        updatedBy: "test",
        latestRelease: 1,
        desiredRelease: 1,
        liveRelease: 1,
        desiredStatus: "running",
        configSchemaVersion: 1,
        profile: null,
        gatewayClass: "isolated",
        imageProfile: "standard",
        sizingTier: null,
        gcpProject: null,
        gatewayContainerSecurityContext: null,
        serviceAccountName: null,
        serviceAccount: null,
        builderAccess: null,
        ownerUid: "uid-bob",
        builderSlug: "bob",
        modelBrokerLimits: null,
      },
      "gateways/iso-bob-mismatch": {
        gatewayId: "iso-bob-mismatch",
        createdAt: 1,
        createdBy: "test",
        updatedAt: 1,
        updatedBy: "test",
        latestRelease: 1,
        desiredRelease: 1,
        liveRelease: 1,
        desiredStatus: "running",
        configSchemaVersion: 1,
        profile: null,
        gatewayClass: "isolated",
        imageProfile: "standard",
        sizingTier: null,
        gcpProject: null,
        gatewayContainerSecurityContext: null,
        serviceAccountName: null,
        serviceAccount: null,
        builderAccess: null,
        ownerUid: "uid-bob",
        builderSlug: "bob",
        modelBrokerLimits: null,
        agentStoreShardId: "agent_store_01",
      },
    });

    expect(await resolveStoredGatewayAgentStoreShardId(store, "iso-bob-unset")).toBe("agent_store_02");
    await expect(resolveStoredGatewayAgentStoreShardId(store, "iso-bob-mismatch")).rejects.toThrow(CrossCellMigrationError);

    const ensureCredentials = vi.fn(async () => undefined);
    const transferOwnership = vi.fn(async () => undefined);
    const prepare = createMigrationAgentStorePreparer({
      readGateway: async (gatewayId) => store.gateways.roots.get(gatewayId),
      readUserBySlug: async () => ({ uid: "uid-bob", slug: "bob", agentStoreShardId: "agent_store_02" }),
      ensureCredentials,
      transferOwnership,
    });

    await prepare("iso-bob-unset", "bob");
    expect(transferOwnership).toHaveBeenCalledWith(
      { uid: "uid-bob", slug: "bob", agentStoreShardId: "agent_store_02" },
      { gatewayClass: "isolated", gatewayId: "iso-bob-unset", agentStoreShardId: "agent_store_02" },
    );
  });

  it("allocates cells and rolls over to agent_store_02 during PUT /api/admin/users/:uid/account admission", async () => {
    const base = createDocumentFixtureStore({});
    const accountsByUid = new Map<string, { uid: string; name: string; email: string }>();
    const wrapUsers = (users: typeof base.users) => ({
      ...users,
      accounts: {
        get: async (uid: string) => accountsByUid.get(uid) ?? null,
        create: async (record: { uid: string; name: string; email: string }) => {
          accountsByUid.set(record.uid, record);
        },
      },
    });
    const store = {
      ...base,
      users: wrapUsers(base.users),
      transaction: <T>(
        options: Parameters<typeof base.transaction>[0],
        body: (tx: Parameters<Parameters<typeof base.transaction>[1]>[0]) => Promise<T>,
      ) => base.transaction(options, (tx) => body({ ...tx, users: wrapUsers(tx.users) } as never)),
    } as unknown as typeof base;
    const app = express();
    app.use(express.json());
    const router = express.Router();
    router.use(rateLimit({ windowMs: 60_000, max: 100 }));
    router.use((req, _res, next) => {
      req.uid = "operator:cli";
      req.isAdmin = true;
      next();
    });
    addAdminAccountRoutes(router, {
      store,
      agentStoreCells: { activeCellIds: ["agent_store_01", "agent_store_02"], maxUsersPerCell: 1 },
      now: () => 1_700_000_001_000,
      log: vi.fn(),
    });
    app.use("/api/admin", router);

    const first = await request(app)
      .put("/api/admin/users/uid-1/account")
      .send({ slug: "alice", email: "alice@example.com" });
    expect(first.status).toBe(200);
    expect((await store.users.records.get("uid-1"))?.agentStoreShardId).toBe("agent_store_01");

    const second = await request(app)
      .put("/api/admin/users/uid-2/account")
      .send({ slug: "bob", email: "bob@example.com" });
    expect(second.status).toBe(200);
    expect((await store.users.records.get("uid-2"))?.agentStoreShardId).toBe("agent_store_02");

    const third = await request(app)
      .put("/api/admin/users/uid-3/account")
      .send({ slug: "carol", email: "carol@example.com" });
    expect(third.status).toBe(503);
    expect(third.body.error).toBe("agent_store_capacity_exhausted");
  });
});
