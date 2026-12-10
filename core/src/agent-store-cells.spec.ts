import { afterEach, describe, expect, it, vi } from "vitest";
import pg from "pg";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import {
  AgentStoreCellCapacityError,
  CrossCellMigrationError,
  DEFAULT_AGENT_STORE_SHARD_ID,
  assignUserAgentStoreShard,
  createAgentStoreCellRegistry,
  createAgentStoreCellRegistryFromEnv,
  parseAgentStoreCellDsnMap,
  resolveAgentStoreRuntimeDsn,
} from "./agent-store-cells.js";
import {
  assertNoUserAgentStores,
  createAgentStoreCredentialProvisioner,
  createAgentStoreCredentialRetirementVerifier,
  createAgentStoreCredentialRevoker,
  createAgentStoreOwnershipTransferer,
  createHeldReturnDatabaseBarrier,
  createHeldReturnStoreCustodyVerifier,
  createHeldSharedDatabaseBarrier,
  eraseUserAgentStores,
} from "./agent-store-credentials.js";
import { closeAgentStorePools, queryAgentStore, writeAgentStore } from "./agent-postgres.js";
import { PLATFORM_STATE_MIGRATIONS } from "./platform-state/postgres/migrations.js";
import { FenceMismatchError } from "./platform-state/errors.js";
import { commitInitialPlacement, planOperatorPlacement } from "./operator-placement.js";
import {
  CONTINUOUS_PLACEMENT_SOURCE,
  continuousPlacementMigrationOperationId,
  enqueuePlacementMigrationInTransaction,
} from "./placement-migrations.js";
import { PlacementPreconditionFailed } from "./placement-refusal.js";
import { runUserMigrationV2 } from "./user-migration-v2.js";

const CELL_1_ADMIN = "postgresql://admin:pass@cell1.internal:5432/agent_store_01";
const CELL_1_CLIENT = "postgresql://client:pass@cell1.internal:5432/agent_store_01";
const CELL_2_ADMIN = "postgresql://admin:pass@cell2.internal:5432/agent_store_02";
const CELL_2_CLIENT = "postgresql://client:pass@cell2.internal:5432/agent_store_02";

afterEach(async () => {
  vi.restoreAllMocks();
  vi.unstubAllEnvs();
  await closeAgentStorePools();
});

describe("agent-store-cells migration and sticky platform-state persistence", () => {
  it("registers migration 36 adding sticky agent_store_shard_id columns, checks, indexes, and triggers", () => {
    const migration = PLATFORM_STATE_MIGRATIONS.find((entry) => entry.name === "agent-store-shard-id");
    expect(migration).toBeDefined();
    expect(migration?.version).toBe(PLATFORM_STATE_MIGRATIONS.length);
    expect(migration?.sql).toContain("ALTER TABLE users");
    expect(migration?.sql).toContain("ALTER TABLE gateways");
    expect(migration?.sql).toContain("agent_store_shard_id ~ '^agent_store_[0-9]{2,4}$'");
    expect(migration?.sql).toContain("users_agent_store_shard_sticky");
    expect(migration?.sql).toContain("gateways_agent_store_shard_sticky");
  });

  it("allocates users across cells with configurable capacity rollover to agent_store_02 and sticky persistence", async () => {
    const store = createDocumentFixtureStore({});
    const activeCellIds = ["agent_store_01", "agent_store_02"];

    for (let index = 0; index < 3; index += 1) {
      await store.users.records.create({ uid: `u-c1-${index}`, createdAt: 100 + index, agentStoreShardId: "agent_store_01" });
    }
    await store.users.records.create({ uid: "u-new-1", createdAt: 200 });
    await store.users.records.create({ uid: "u-new-2", createdAt: 201 });

    const assigned1 = await assignUserAgentStoreShard(store, "u-new-1", { activeCellIds, maxUsersPerCell: 3 });
    expect(assigned1).toBe("agent_store_02");
    expect((await store.users.records.get("u-new-1"))?.agentStoreShardId).toBe("agent_store_02");

    const stickyRepeat = await assignUserAgentStoreShard(store, "u-new-1", {
      activeCellIds: ["agent_store_01"],
      maxUsersPerCell: 10,
    });
    expect(stickyRepeat).toBe("agent_store_02");

    await expect(store.users.records.patch("u-new-1", { agentStoreShardId: "agent_store_01" })).rejects.toThrow(
      FenceMismatchError,
    );

    await store.users.records.create({ uid: "u-c2-a", createdAt: 202, agentStoreShardId: "agent_store_02" });
    await store.users.records.create({ uid: "u-c2-b", createdAt: 203, agentStoreShardId: "agent_store_02" });
    await expect(
      assignUserAgentStoreShard(store, "u-new-2", { activeCellIds, maxUsersPerCell: 3 }),
    ).rejects.toThrow(AgentStoreCellCapacityError);
  });

  it("persists sticky agentStoreShardId on gateways and supports filtering by cell", async () => {
    const store = createDocumentFixtureStore({});
    const base = {
      createdAt: 1,
      createdBy: "test",
      updatedAt: 1,
      updatedBy: "test",
      latestRelease: 1,
      desiredRelease: 1,
      liveRelease: 1,
      desiredStatus: "running" as const,
      configSchemaVersion: 1 as const,
      profile: null,
      gatewayClass: "shared" as const,
      imageProfile: "standard" as const,
      sizingTier: null,
      gcpProject: null,
      gatewayContainerSecurityContext: null,
      serviceAccountName: null,
      serviceAccount: null,
      builderAccess: null,
      ownerUid: null,
      builderSlug: null,
      modelBrokerLimits: null,
    };
    await store.gateways.roots.create({ ...base, gatewayId: "shared-a" });
    await store.gateways.roots.create({ ...base, gatewayId: "shared-b", agentStoreShardId: "agent_store_02" });

    const cell1 = await store.gateways.roots.list({ gatewayClass: "shared", agentStoreShardId: "agent_store_01" });
    const cell2 = await store.gateways.roots.list({ gatewayClass: "shared", agentStoreShardId: "agent_store_02" });
    expect(cell1.map((root) => root.gatewayId)).toEqual(["shared-a"]);
    expect(cell2.map((root) => root.gatewayId)).toEqual(["shared-b"]);

    await expect(
      store.gateways.roots.patch("shared-b", { agentStoreShardId: "agent_store_01" }),
    ).rejects.toThrow(FenceMismatchError);
  });
});

describe("multi-cell DSN resolution and pool-per-DSN keying", () => {
  it("resolves multi-cell JSON maps with single-DSN fallback for agent_store_01 and fails closed on unknown cells", () => {
    const single = createAgentStoreCellRegistryFromEnv({
      OPENCLAW_AGENT_STORE_ADMIN_DSN: CELL_1_ADMIN,
      OPENCLAW_AGENT_STORE_CLIENT_DSN: CELL_1_CLIENT,
    });
    expect(single.cellIds).toEqual([DEFAULT_AGENT_STORE_SHARD_ID]);
    expect(single.resolveAdminDsn()).toBe(CELL_1_ADMIN);
    expect(single.resolveAdminDsn("agent_store_01")).toBe(CELL_1_ADMIN);
    expect(single.resolveClientDsn(null)).toBe(CELL_1_CLIENT);
    expect(() => single.resolveAdminDsn("agent_store_02")).toThrow(/No PostgreSQL agent-store admin DSN configured for cell agent_store_02/);

    const multi = createAgentStoreCellRegistryFromEnv({
      AGENT_STORE_CELL_ADMIN_DSNS: JSON.stringify({ agent_store_01: CELL_1_ADMIN, agent_store_02: CELL_2_ADMIN }),
      AGENT_STORE_CELL_DSNS: JSON.stringify({ agent_store_01: CELL_1_CLIENT, agent_store_02: CELL_2_CLIENT }),
      AGENT_STORE_ACTIVE_CELLS: "agent_store_02",
      AGENT_STORE_MAX_USERS_PER_CELL: "2000",
    });
    expect(multi.cellIds).toEqual(["agent_store_01", "agent_store_02"]);
    expect(multi.activeCellIds).toEqual(["agent_store_02"]);
    expect(multi.maxUsersPerCell).toBe(2000);
    expect(multi.resolveAdminDsn("agent_store_02")).toBe(CELL_2_ADMIN);
    expect(multi.resolveClientDsn("agent_store_02")).toBe(CELL_2_CLIENT);
    expect(parseAgentStoreCellDsnMap(undefined, "AGENT_STORE_CELL_DSNS")).toEqual({});

    expect(
      resolveAgentStoreRuntimeDsn(
        { shardId: "agent_store_02" },
        { AGENT_STORE_CELL_DSNS: JSON.stringify({ agent_store_02: CELL_2_CLIENT }) },
      ),
    ).toBe(CELL_2_CLIENT);
    expect(
      resolveAgentStoreRuntimeDsn(
        { shardId: "agent_store_01" },
        { OPENCLAW_AGENT_STORE_DSN: CELL_1_CLIENT },
      ),
    ).toBe(CELL_1_CLIENT);
    expect(() =>
      resolveAgentStoreRuntimeDsn(
        { shardId: "agent_store_02" },
        { OPENCLAW_AGENT_STORE_DSN: CELL_1_CLIENT },
      ),
    ).toThrow(/No PostgreSQL agent-store DSN configured for cell agent_store_02/);
  });

  it("keys agent-postgres pools by resolved DSN so multi-cell queries reuse per-cell pools without closing peers", async () => {
    const createdDsns: string[] = [];
    const endedDsns: string[] = [];
    const queriedByDsn: string[] = [];

    class FakePool {
      readonly connectionString: string;
      constructor(config?: { connectionString?: string }) {
        this.connectionString = config?.connectionString ?? "";
        createdDsns.push(this.connectionString);
      }
      on() {
        return this;
      }
      async query() {
        queriedByDsn.push(this.connectionString);
        return { rows: [{ ok: true }] };
      }
      async connect() {
        const dsn = this.connectionString;
        return {
          query: async (sql: string) => {
            if (sql.includes("INSERT")) queriedByDsn.push(`write:${dsn}`);
            return { rows: [] };
          },
          release: () => undefined,
        };
      }
      async end() {
        endedDsns.push(this.connectionString);
      }
    }

    vi.spyOn(pg, "Pool").mockImplementation(FakePool as unknown as typeof pg.Pool);
    vi.stubEnv("OPENCLAW_AGENT_STORE_DSN", CELL_1_CLIENT);
    vi.stubEnv("AGENT_STORE_CELL_DSNS", JSON.stringify({ agent_store_01: CELL_1_CLIENT, agent_store_02: CELL_2_CLIENT }));

    const anchor = { storeId: "11111111-1111-1111-1111-111111111111", schema: "agent_alice" };
    await queryAgentStore(anchor, "SELECT 1 FROM $schema.items");
    await queryAgentStore(anchor, "SELECT 1 FROM $schema.items", [], { shardId: "agent_store_02" });
    await writeAgentStore(anchor, async (client, schema) => {
      await client.query(`INSERT INTO ${schema}.items VALUES (1)`);
    }, { shardId: "agent_store_02" });
    await queryAgentStore(anchor, "SELECT 1 FROM $schema.items", [], { shardId: "agent_store_01" });

    expect(createdDsns).toEqual([CELL_1_CLIENT, CELL_2_CLIENT]);
    expect(endedDsns).toEqual([]);
    expect(queriedByDsn).toEqual([CELL_1_CLIENT, CELL_2_CLIENT, `write:${CELL_2_CLIENT}`, CELL_1_CLIENT]);
  });
});

describe("cell-aware credentials, handoffs, erasure, and cross-cell refusal", () => {
  it("routes provision, transfer, revoke, retire-verify, barriers, and erasure to exact cell DSNs and refuses cross-cell transfer", async () => {
    const poolDsns: string[] = [];
    const clientDsns: string[] = [];

    class FakePool {
      readonly connectionString: string;
      constructor(config?: { connectionString?: string }) {
        this.connectionString = config?.connectionString ?? "";
        poolDsns.push(this.connectionString);
      }
      on() {
        return this;
      }
      async connect() {
        const db = decodeURIComponent(new URL(this.connectionString).pathname.slice(1));
        return {
          query: async (sql: string) => {
            if (sql.includes("SELECT current_user, current_database()")) {
              return { rowCount: 1, rows: [{ current_user: "admin", current_database: db }] };
            }
            if (sql.includes("SELECT current_user")) {
              return { rowCount: 1, rows: [{ current_user: "admin" }] };
            }
            if (sql.includes("SELECT pg_try_advisory_xact_lock")) {
              return { rowCount: 1, rows: [{ acquired: true }] };
            }
            if (sql.includes("SELECT rolconnlimit")) {
              return { rowCount: 1, rows: [{ rolconnlimit: 16 }] };
            }
            return { rowCount: 0, rows: [] };
          },
          release: () => undefined,
        };
      }
      async query() {
        return { rowCount: 1, rows: [{ found: 1, source_owns: true, target_grants: false, target_locks: false, target_sessions: false }] };
      }
    }

    class FakeClient {
      readonly connectionString: string;
      constructor(config?: { connectionString?: string }) {
        this.connectionString = config?.connectionString ?? "";
        clientDsns.push(this.connectionString);
      }
      async connect() {
        return undefined;
      }
      async query() {
        return { rowCount: 0, rows: [] };
      }
      async end() {
        return undefined;
      }
    }

    vi.spyOn(pg, "Pool").mockImplementation(FakePool as unknown as typeof pg.Pool);
    vi.spyOn(pg, "Client").mockImplementation(FakeClient as unknown as typeof pg.Client);

    const registry = createAgentStoreCellRegistry({
      adminDsns: { agent_store_01: CELL_1_ADMIN, agent_store_02: CELL_2_ADMIN },
      clientDsns: { agent_store_01: CELL_1_CLIENT, agent_store_02: CELL_2_CLIENT },
    });

    const provision = createAgentStoreCredentialProvisioner(registry);
    const cell2SharedDsn = await provision(
      { gatewayId: "shared-c2", gatewayClass: "shared", token: "tok-c2", agentStoreShardId: "agent_store_02" },
      async () => undefined,
    );
    expect(cell2SharedDsn).toContain("@cell2.internal:5432/agent_store_02");
    expect(poolDsns).toEqual([CELL_2_ADMIN]);

    await expect(
      provision(
        {
          gatewayId: "iso-mismatch",
          gatewayClass: "isolated",
          token: "tok-bad",
          agentStoreShardId: "agent_store_02",
          user: { uid: "u1", slug: "alice", agentStoreShardId: "agent_store_01" },
        },
        async () => undefined,
      ),
    ).rejects.toThrow(CrossCellMigrationError);

    const transfer = createAgentStoreOwnershipTransferer(registry, async () => []);
    await expect(
      transfer(
        { uid: "u1", slug: "alice", agentStoreShardId: "agent_store_01" },
        { gatewayClass: "shared", gatewayId: "shared-c2", agentStoreShardId: "agent_store_02" },
      ),
    ).rejects.toThrow(CrossCellMigrationError);
    expect(poolDsns).toEqual([CELL_2_ADMIN]);

    await transfer(
      { uid: "u2", slug: "bob", agentStoreShardId: "agent_store_02" },
      { gatewayClass: "isolated", gatewayId: "iso-bob", agentStoreShardId: "agent_store_02" },
    );
    await transfer(
      { uid: "u2", slug: "bob", agentStoreShardId: "agent_store_02" },
      { gatewayClass: "shared", gatewayId: "shared-c2-b", agentStoreShardId: "agent_store_02" },
    );
    expect(poolDsns).toEqual([CELL_2_ADMIN, CELL_2_ADMIN]);

    const revoke = createAgentStoreCredentialRevoker(registry);
    await revoke("shared-c2", async () => undefined, { agentStoreShardId: "agent_store_02" });
    const verifyRetired = createAgentStoreCredentialRetirementVerifier(registry);
    expect(await verifyRetired("shared-c2", async () => undefined, { agentStoreShardId: "agent_store_02" })).toBe(true);
    const verifyCustody = createHeldReturnStoreCustodyVerifier(registry);
    await verifyCustody({
      uid: "u2",
      sourceGatewayId: "iso-bob",
      targetGatewayId: "shared-c2",
      schemas: ["agent_bob"],
      agentStoreShardId: "agent_store_02",
    });

    const returnBarrier = createHeldReturnDatabaseBarrier(registry);
    expect(typeof returnBarrier.inspect).toBe("function");
    const sharedBarrier = createHeldSharedDatabaseBarrier(registry);
    expect(typeof sharedBarrier.inspect).toBe("function");

    await eraseUserAgentStores(
      registry,
      { uid: "u2", slug: "bob", agentStoreShardId: "agent_store_02" },
      {
        assertCurrent: async () => undefined,
        assertWritersStopped: async () => [],
        bindTargets: async (targets) => targets,
      },
    );
    await assertNoUserAgentStores(registry, { uid: "u2", slug: "bob", agentStoreShardId: "agent_store_02" });
    expect(clientDsns).toEqual([CELL_2_ADMIN, CELL_2_ADMIN]);
  });

  it("refuses cross-cell initial placement, operator placement, placement migration enqueue, and v2 migration before quiesce", async () => {
    const now = 10_000;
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
    const servingRuntime = (gatewayId: string) => ({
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
      kubernetes: { status: "ready", totalPods: 1, readyPods: 1, observedAt: now },
      lastError: { message: null, at: null },
    });

    const store = createDocumentFixtureStore({
      "gateways/shared-c1": sharedRoot("shared-c1", "agent_store_01"),
      "gateways/shared-c2": sharedRoot("shared-c2", "agent_store_02"),
      "glmGateways/shared-c1": servingRuntime("shared-c1"),
      "glmGateways/shared-c2": servingRuntime("shared-c2"),
      "users/u-c1": {
        onboardingStep: "complete",
        agentStoreShardId: "agent_store_01",
        provisioning: { status: "in_progress", openclaw: { slug: "alice" } },
      },
    });

    const crossInitial = await commitInitialPlacement(store, {
      uid: "u-c1",
      slug: "alice",
      gatewayId: "shared-c2",
      expectedTargetUsersAtMost: 10,
      now,
    });
    expect(crossInitial).toMatchObject({ kind: "refused", reason: "agent-store-cell-mismatch" });

    const crossOperator = await planOperatorPlacement(store, { uid: "u-c1", gatewayId: "shared-c2" });
    expect(crossOperator).toMatchObject({ kind: "refused", reason: "agent-store-cell-mismatch" });

    const sameInitial = await commitInitialPlacement(store, {
      uid: "u-c1",
      slug: "alice",
      gatewayId: "shared-c1",
      expectedTargetUsersAtMost: 10,
      now,
    });
    expect(sameInitial).toEqual({ kind: "assigned" });

    const opId = continuousPlacementMigrationOperationId({
      uid: "u-c1",
      builderSlug: "alice",
      fromGatewayId: "shared-c1",
      toGatewayId: "shared-c2",
      sourceAssignmentEpoch: 0,
    });
    await expect(
      store.transaction({ label: "test.cross-cell-enqueue" }, (tx) =>
        enqueuePlacementMigrationInTransaction(
          tx,
          {
            requireOwner: async () => undefined,
            now,
            platformArtifact: null,
            operationFailureIsTransient: () => false,
            gatewayStartupUnavailable: () => false,
            sourceRecoveryForwardRetryable: () => false,
          },
          {
            uid: "u-c1",
            builderSlug: "alice",
            fromGatewayId: "shared-c1",
            toGatewayId: "shared-c2",
            source: CONTINUOUS_PLACEMENT_SOURCE,
            operationId: opId,
          },
        ),
      ),
    ).rejects.toMatchObject({ name: PlacementPreconditionFailed.name, reasonCode: "agent-store-cell-mismatch" });

    const quiesce = vi.fn();
    const v2Result = await runUserMigrationV2(
      {
        migrationId: "mig-cross-cell",
        uid: "u-c1",
        slug: "alice",
        fromGatewayId: "shared-c1",
        toGatewayId: "shared-c2",
        userAgentStoreShardId: "agent_store_01",
        sourceAgentStoreShardId: "agent_store_01",
        targetAgentStoreShardId: "agent_store_02",
      },
      {
        client: { quiesce } as never,
        commitCutover: vi.fn(),
        readScheduleTransfer: vi.fn(),
        saveScheduleTransfer: vi.fn(),
        recordScheduleRestore: vi.fn(),
        setAssignmentState: vi.fn(),
        log: vi.fn(),
        now: () => now,
        wait: async () => undefined,
      },
    );
    expect(v2Result.success).toBe(false);
    expect(v2Result.finalPhase).toBe("initialized");
    expect(v2Result.rolledBack).toBe(false);
    expect(v2Result.errorAt?.error).toContain("Cross-cell live migration refused");
    expect(quiesce).not.toHaveBeenCalled();
  });
});
