export const DEFAULT_AGENT_STORE_SHARD_ID = "agent_store_01";
export const DEFAULT_MAX_USERS_PER_AGENT_STORE_CELL = 1750;
export const AGENT_STORE_SHARD_ID_PATTERN = /^agent_store_\d{2,4}$/;
const SAFE_CONFIGURED_CELL_ID_PATTERN = /^[a-z][a-z0-9_]{0,62}$/;

export function isValidAgentStoreShardId(
  value: unknown,
  configuredCellIds?: readonly string[],
): value is string {
  if (typeof value !== "string" || value.length === 0) return false;
  if (AGENT_STORE_SHARD_ID_PATTERN.test(value)) return true;
  return (
    configuredCellIds !== undefined &&
    SAFE_CONFIGURED_CELL_ID_PATTERN.test(value) &&
    configuredCellIds.includes(value)
  );
}

export function normalizeAgentStoreShardId(
  value: unknown,
  configuredCellIds?: readonly string[],
): string | null {
  return isValidAgentStoreShardId(value, configuredCellIds) ? value : null;
}

export function effectiveAgentStoreShardId(
  value: string | null | undefined,
  configuredCellIds?: readonly string[],
): string {
  if (value === undefined || value === null) return DEFAULT_AGENT_STORE_SHARD_ID;
  if (!isValidAgentStoreShardId(value, configuredCellIds)) {
    throw new Error(`Invalid agentStoreShardId: ${JSON.stringify(value)}`);
  }
  return value;
}

export interface AgentStoreCellLoad {
  readonly shardId: string;
  readonly userCount: number;
  readonly active?: boolean;
}

export class AgentStoreCellCapacityError extends Error {
  readonly code = "agent-store-cells-at-capacity" as const;

  constructor(
    readonly maxUsersPerCell: number,
    readonly activeCellIds: readonly string[],
  ) {
    super(
      activeCellIds.length === 0
        ? "No active agent-store PostgreSQL cells are available for user assignment"
        : `All active agent-store PostgreSQL cells (${activeCellIds.join(", ")}) reached capacity (${maxUsersPerCell} users/cell)`,
    );
    this.name = "AgentStoreCellCapacityError";
  }
}

export interface CrossCellMigrationDetails {
  readonly uid?: string;
  readonly userShardId?: string;
  readonly sourceGatewayId?: string;
  readonly sourceShardId?: string;
  readonly targetGatewayId?: string;
  readonly targetShardId: string;
}

export class CrossCellMigrationError extends Error {
  readonly code = "cross-cell-agent-store-mismatch" as const;
  readonly details: CrossCellMigrationDetails;

  constructor(message: string, details: CrossCellMigrationDetails) {
    super(message);
    this.name = "CrossCellMigrationError";
    this.details = details;
  }
}

export function isCrossCellMigrationError(error: unknown): error is CrossCellMigrationError {
  return (
    error instanceof CrossCellMigrationError ||
    (error instanceof Error && (error as { code?: unknown }).code === "cross-cell-agent-store-mismatch")
  );
}

export function computeAgentStoreCellLoads(
  activeCellIds: readonly string[],
  users: readonly { readonly agentStoreShardId?: string | null }[],
): AgentStoreCellLoad[] {
  const uniqueIds = [...new Set(activeCellIds)].sort((a, b) => a.localeCompare(b));
  for (const shardId of uniqueIds) {
    if (!isValidAgentStoreShardId(shardId, uniqueIds)) {
      throw new Error(`Invalid agent-store cell id: ${JSON.stringify(shardId)}`);
    }
  }
  const counts = new Map<string, number>(uniqueIds.map((id) => [id, 0]));
  for (const user of users) {
    const shardId = effectiveAgentStoreShardId(user.agentStoreShardId, uniqueIds);
    if (counts.has(shardId)) {
      counts.set(shardId, (counts.get(shardId) ?? 0) + 1);
    }
  }
  return uniqueIds.map((shardId) => ({
    shardId,
    userCount: counts.get(shardId) ?? 0,
    active: true,
  }));
}

export function allocateAgentStoreShardId(input: {
  readonly existingShardId?: string | null;
  readonly cellLoads: readonly AgentStoreCellLoad[];
  readonly maxUsersPerCell?: number;
}): string {
  const configuredIds = input.cellLoads.map((entry) => entry.shardId);
  if (input.existingShardId !== undefined && input.existingShardId !== null) {
    return effectiveAgentStoreShardId(input.existingShardId, configuredIds);
  }
  const maxUsersPerCell = input.maxUsersPerCell ?? DEFAULT_MAX_USERS_PER_AGENT_STORE_CELL;
  if (!Number.isSafeInteger(maxUsersPerCell) || maxUsersPerCell < 1) {
    throw new Error(`maxUsersPerCell must be a positive integer, got ${String(maxUsersPerCell)}`);
  }
  if (input.cellLoads.length === 0) {
    return DEFAULT_AGENT_STORE_SHARD_ID;
  }
  const active = input.cellLoads.filter((entry) => entry.active !== false);
  for (const entry of active) {
    if (!isValidAgentStoreShardId(entry.shardId, configuredIds)) {
      throw new Error(`Invalid agent-store cell id: ${JSON.stringify(entry.shardId)}`);
    }
    if (!Number.isSafeInteger(entry.userCount) || entry.userCount < 0) {
      throw new Error(`Invalid userCount for cell ${entry.shardId}: ${String(entry.userCount)}`);
    }
  }
  const eligible = active.filter((entry) => entry.userCount < maxUsersPerCell);
  if (eligible.length === 0) {
    throw new AgentStoreCellCapacityError(
      maxUsersPerCell,
      active.map((entry) => entry.shardId).sort((a, b) => a.localeCompare(b)),
    );
  }
  eligible.sort((left, right) => {
    const loadDiff = left.userCount - right.userCount;
    return loadDiff !== 0 ? loadDiff : left.shardId.localeCompare(right.shardId);
  });
  return eligible[0]!.shardId;
}

function crossCellDetails(input: {
  readonly uid?: string;
  readonly userShard?: string;
  readonly sourceGatewayId?: string;
  readonly sourceShard?: string;
  readonly targetGatewayId?: string;
  readonly targetShard: string;
}): CrossCellMigrationDetails {
  return {
    ...(input.uid !== undefined ? { uid: input.uid } : {}),
    ...(input.userShard !== undefined ? { userShardId: input.userShard } : {}),
    ...(input.sourceGatewayId !== undefined ? { sourceGatewayId: input.sourceGatewayId } : {}),
    ...(input.sourceShard !== undefined ? { sourceShardId: input.sourceShard } : {}),
    ...(input.targetGatewayId !== undefined ? { targetGatewayId: input.targetGatewayId } : {}),
    targetShardId: input.targetShard,
  };
}

function resolveOptionalShard(
  present: boolean,
  shardId: string | null | undefined,
  configuredCellIds?: readonly string[],
): string | undefined {
  return present ? effectiveAgentStoreShardId(shardId, configuredCellIds) : undefined;
}

export function assertSameAgentStoreCell(input: {
  readonly uid?: string;
  readonly userShardId?: string | null;
  readonly sourceGatewayId?: string;
  readonly sourceShardId?: string | null;
  readonly targetGatewayId?: string;
  readonly targetShardId?: string | null;
  readonly configuredCellIds?: readonly string[];
}): string {
  const targetShard = effectiveAgentStoreShardId(input.targetShardId, input.configuredCellIds);
  const sourceShard = resolveOptionalShard(
    input.sourceGatewayId !== undefined || input.sourceShardId !== undefined,
    input.sourceShardId,
    input.configuredCellIds,
  );
  const userShard = resolveOptionalShard(
    input.uid !== undefined || input.userShardId !== undefined,
    input.userShardId,
    input.configuredCellIds,
  );
  const details = crossCellDetails({
    uid: input.uid,
    userShard,
    sourceGatewayId: input.sourceGatewayId,
    sourceShard,
    targetGatewayId: input.targetGatewayId,
    targetShard,
  });
  const sourceLabel = input.sourceGatewayId ?? "(unknown)";
  const targetLabel = input.targetGatewayId ?? "(unknown)";
  const userLabel = input.uid ?? "(unknown)";

  if (sourceShard !== undefined && sourceShard !== targetShard) {
    throw new CrossCellMigrationError(
      `Cross-cell live migration refused: source gateway ${sourceLabel} is in ${sourceShard} but target gateway ${targetLabel} is in ${targetShard}`,
      details,
    );
  }
  if (userShard !== undefined && userShard !== targetShard) {
    throw new CrossCellMigrationError(
      `Cross-cell placement refused: user ${userLabel} is pinned to ${userShard} but target gateway ${targetLabel} is in ${targetShard}`,
      details,
    );
  }
  if (userShard !== undefined && sourceShard !== undefined && userShard !== sourceShard) {
    throw new CrossCellMigrationError(
      `Cross-cell migration refused: user ${userLabel} is pinned to ${userShard} but source gateway ${sourceLabel} is in ${sourceShard}`,
      details,
    );
  }
  return targetShard;
}
