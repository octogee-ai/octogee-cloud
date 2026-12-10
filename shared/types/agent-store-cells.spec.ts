import { describe, expect, it } from "vitest";
import {
  AgentStoreCellCapacityError,
  CrossCellMigrationError,
  DEFAULT_AGENT_STORE_SHARD_ID,
  DEFAULT_MAX_USERS_PER_AGENT_STORE_CELL,
  allocateAgentStoreShardId,
  assertSameAgentStoreCell,
  computeAgentStoreCellLoads,
  effectiveAgentStoreShardId,
  isCrossCellMigrationError,
  isValidAgentStoreShardId,
} from "./agent-store-cells.js";
import {
  planSharedGatewayRebalance,
  selectSharedGateway,
  type SharedGatewayPoolCandidate,
  type SharedGatewayPoolConfig,
} from "./shared-gateway-pool.js";

function sharedCandidate(overrides: Partial<SharedGatewayPoolCandidate> & { gatewayId: string }): SharedGatewayPoolCandidate {
  return {
    gatewayClass: "shared",
    desiredStatus: "running",
    ready: true,
    serving: true,
    heartbeatFresh: true,
    liveReleaseReady: true,
    rosterComplete: true,
    incomingMigrationCount: 0,
    assignmentCount: 0,
    ...overrides,
  };
}

describe("agent-store-cells", () => {
  it("validates cell identifiers and defaults unset values to agent_store_01", () => {
    expect(isValidAgentStoreShardId("agent_store_01")).toBe(true);
    expect(isValidAgentStoreShardId("agent_store_02")).toBe(true);
    expect(isValidAgentStoreShardId("agent_store_1000")).toBe(true);
    expect(isValidAgentStoreShardId("agent_store_1")).toBe(false);
    expect(isValidAgentStoreShardId("agent_store_00001")).toBe(false);
    expect(isValidAgentStoreShardId("invalid-shard")).toBe(false);
    expect(isValidAgentStoreShardId("custom_cell_a")).toBe(false);
    expect(effectiveAgentStoreShardId(undefined)).toBe(DEFAULT_AGENT_STORE_SHARD_ID);
    expect(effectiveAgentStoreShardId(null)).toBe("agent_store_01");
    expect(effectiveAgentStoreShardId("agent_store_03")).toBe("agent_store_03");
    expect(() => effectiveAgentStoreShardId("bad-cell")).toThrow(/Invalid agentStoreShardId/);
  });

  it("allocates to least-loaded active cell below capacity and rolls over to agent_store_02", () => {
    expect(DEFAULT_MAX_USERS_PER_AGENT_STORE_CELL).toBe(1750);

    expect(
      allocateAgentStoreShardId({
        cellLoads: [
          { shardId: "agent_store_01", userCount: 1749 },
          { shardId: "agent_store_02", userCount: 0 },
        ],
        maxUsersPerCell: 1750,
      }),
    ).toBe("agent_store_02");

    expect(
      allocateAgentStoreShardId({
        cellLoads: [
          { shardId: "agent_store_01", userCount: 1750 },
          { shardId: "agent_store_02", userCount: 0 },
        ],
        maxUsersPerCell: 1750,
      }),
    ).toBe("agent_store_02");

    expect(
      allocateAgentStoreShardId({
        cellLoads: [
          { shardId: "agent_store_02", userCount: 10 },
          { shardId: "agent_store_01", userCount: 10 },
        ],
        maxUsersPerCell: 1750,
      }),
    ).toBe("agent_store_01");

    expect(
      allocateAgentStoreShardId({
        cellLoads: [
          { shardId: "agent_store_01", userCount: 10, active: false },
          { shardId: "agent_store_02", userCount: 500, active: true },
        ],
        maxUsersPerCell: 1750,
      }),
    ).toBe("agent_store_02");
  });

  it("keeps existing agentStoreShardId sticky even when the cell is full or inactive", () => {
    expect(
      allocateAgentStoreShardId({
        existingShardId: "agent_store_01",
        cellLoads: [
          { shardId: "agent_store_01", userCount: 2500, active: false },
          { shardId: "agent_store_02", userCount: 0, active: true },
        ],
        maxUsersPerCell: 1750,
      }),
    ).toBe("agent_store_01");
  });

  it("throws AgentStoreCellCapacityError when every active cell is at capacity or active set is empty", () => {
    expect(() =>
      allocateAgentStoreShardId({
        cellLoads: [
          { shardId: "agent_store_01", userCount: 1750 },
          { shardId: "agent_store_02", userCount: 1750 },
        ],
        maxUsersPerCell: 1750,
      }),
    ).toThrow(AgentStoreCellCapacityError);

    expect(() =>
      allocateAgentStoreShardId({
        cellLoads: [],
        maxUsersPerCell: 1750,
      }),
    ).toThrow(AgentStoreCellCapacityError);
  });

  it("computes cell loads treating unset legacy users as agent_store_01", () => {
    const loads = computeAgentStoreCellLoads(
      ["agent_store_02", "agent_store_01"],
      [{}, { agentStoreShardId: null }, { agentStoreShardId: "agent_store_01" }, { agentStoreShardId: "agent_store_02" }],
    );
    expect(loads).toEqual([
      { shardId: "agent_store_01", userCount: 3, active: true },
      { shardId: "agent_store_02", userCount: 1, active: true },
    ]);
  });

  it("enforces same-cell boundaries and fails closed with structured CrossCellMigrationError", () => {
    expect(
      assertSameAgentStoreCell({
        uid: "u1",
        userShardId: undefined,
        sourceGatewayId: "shared-a",
        sourceShardId: "agent_store_01",
        targetGatewayId: "iso-u1",
        targetShardId: undefined,
      }),
    ).toBe("agent_store_01");

    try {
      assertSameAgentStoreCell({
        uid: "u2",
        userShardId: "agent_store_01",
        sourceGatewayId: "shared-a",
        sourceShardId: "agent_store_01",
        targetGatewayId: "shared-b",
        targetShardId: "agent_store_02",
      });
      expect.unreachable("should refuse cross-cell migration");
    } catch (error) {
      expect(isCrossCellMigrationError(error)).toBe(true);
      expect(error).toBeInstanceOf(CrossCellMigrationError);
      expect((error as CrossCellMigrationError).code).toBe("cross-cell-agent-store-mismatch");
      expect((error as CrossCellMigrationError).details).toEqual({
        uid: "u2",
        userShardId: "agent_store_01",
        sourceGatewayId: "shared-a",
        sourceShardId: "agent_store_01",
        targetGatewayId: "shared-b",
        targetShardId: "agent_store_02",
      });
    }
  });

  it("pins selectSharedGateway and planSharedGatewayRebalance to the user's cell", () => {
    const config: SharedGatewayPoolConfig = {
      defaultGatewayId: "shared-a",
      sharedGatewayIds: ["shared-a", "shared-b", "shared-c"],
    };
    const candidates: SharedGatewayPoolCandidate[] = [
      sharedCandidate({ gatewayId: "shared-a", assignmentCount: 5, agentStoreShardId: "agent_store_01" }),
      sharedCandidate({ gatewayId: "shared-b", assignmentCount: 0, agentStoreShardId: "agent_store_02" }),
      sharedCandidate({ gatewayId: "shared-c", assignmentCount: 2, agentStoreShardId: "agent_store_02" }),
    ];

    expect(
      selectSharedGateway({
        uid: "u1",
        config,
        candidates,
        purpose: "initial-placement",
        buildersPerGateway: 10,
        agentStoreShardId: "agent_store_01",
      }),
    ).toEqual({ kind: "selected", gatewayId: "shared-a", load: 5, retainedCurrent: false });

    expect(
      selectSharedGateway({
        uid: "u2",
        config,
        candidates,
        purpose: "initial-placement",
        buildersPerGateway: 10,
        agentStoreShardId: "agent_store_02",
      }),
    ).toEqual({ kind: "selected", gatewayId: "shared-b", load: 0, retainedCurrent: false });

    expect(
      selectSharedGateway({
        uid: "u3",
        config,
        candidates,
        purpose: "initial-placement",
        buildersPerGateway: 10,
        agentStoreShardId: "agent_store_03",
      }),
    ).toEqual({ kind: "blocked", reason: "no-accepting-shared-gateway" });

    expect(planSharedGatewayRebalance({ config, candidates })).toEqual({
      fromGatewayId: "shared-c",
      toGatewayId: "shared-b",
    });

    expect(
      planSharedGatewayRebalance({
        config,
        candidates: [
          sharedCandidate({ gatewayId: "shared-a", assignmentCount: 8, agentStoreShardId: "agent_store_01" }),
          sharedCandidate({ gatewayId: "shared-b", assignmentCount: 0, agentStoreShardId: "agent_store_02" }),
        ],
      }),
    ).toBeNull();
  });
});
