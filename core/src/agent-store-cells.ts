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
  type AgentStoreCellLoad,
} from "@octogee/shared/types/agent-store-cells";
import type { PlatformStateRepositories, PlatformStateStore, PlatformStateTransaction } from "./platform-state/store.js";

export {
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
  type AgentStoreCellLoad,
};

export interface AgentStoreCellDsnMap {
  readonly adminDsns: Readonly<Record<string, string>>;
  readonly clientDsns?: Readonly<Record<string, string>>;
  readonly activeCellIds?: readonly string[];
  readonly maxUsersPerCell?: number;
}

export interface AgentStoreCellRegistry {
  readonly cellIds: readonly string[];
  readonly activeCellIds: readonly string[];
  readonly maxUsersPerCell: number;
  resolveAdminDsn(shardId?: string | null): string;
  resolveClientDsn(shardId?: string | null): string;
  hasCell(shardId: string): boolean;
  allAdminDsns(): readonly { readonly shardId: string; readonly adminDsn: string }[];
}

export interface AgentStoreRuntimeDsnOptions {
  readonly dsn?: string;
  readonly shardId?: string | null;
  readonly cellDsns?: Readonly<Record<string, string>>;
}

export interface AgentStoreCellAllocationConfig {
  readonly activeCellIds: readonly string[];
  readonly maxUsersPerCell?: number;
}

let cachedEnvCellDsns: { readonly raw: string; readonly parsed: Readonly<Record<string, string>> } | null = null;

function parseCachedEnvCellDsns(raw: string | undefined): Readonly<Record<string, string>> {
  if (raw === undefined || raw.trim() === "") return {};
  if (cachedEnvCellDsns !== null && cachedEnvCellDsns.raw === raw) {
    return cachedEnvCellDsns.parsed;
  }
  const parsed = parseAgentStoreCellDsnMap(raw, "AGENT_STORE_CELL_DSNS");
  cachedEnvCellDsns = { raw, parsed };
  return parsed;
}

function assertValidDsn(dsn: string, label: string): string {
  const trimmed = dsn.trim();
  if (!trimmed) throw new Error(`${label} must be a non-empty PostgreSQL URL`);
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    throw new Error(`${label} is not a valid URL`);
  }
  if (!parsed.pathname.slice(1)) {
    throw new Error(`${label} must include a database name`);
  }
  return trimmed;
}

export function parseAgentStoreCellDsnMap(
  raw: string | undefined,
  envVarName: string,
): Record<string, string> {
  if (raw === undefined || raw.trim() === "") return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error(`${envVarName} must be valid JSON mapping cell ids to PostgreSQL DSNs`);
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(`${envVarName} must be a JSON object mapping cell ids to PostgreSQL DSNs`);
  }
  const entries = Object.entries(parsed as Record<string, unknown>);
  const result: Record<string, string> = {};
  for (const [shardId, value] of entries) {
    if (!isValidAgentStoreShardId(shardId)) {
      throw new Error(`${envVarName} contains invalid cell id ${JSON.stringify(shardId)}`);
    }
    if (typeof value !== "string") {
      throw new Error(`${envVarName}[${shardId}] must be a PostgreSQL DSN string`);
    }
    result[shardId] = assertValidDsn(value, `${envVarName}[${shardId}]`);
  }
  return result;
}

function parseActiveCellIds(raw: string | undefined, knownCellIds: readonly string[]): string[] {
  if (raw === undefined || raw.trim() === "") return [...knownCellIds];
  const trimmed = raw.trim();
  let parsed: string[];
  if (trimmed.startsWith("[")) {
    let json: unknown;
    try {
      json = JSON.parse(trimmed);
    } catch {
      throw new Error("AGENT_STORE_ACTIVE_CELLS must be a JSON array or comma-separated list of cell ids");
    }
    if (!Array.isArray(json) || !json.every((item): item is string => typeof item === "string")) {
      throw new Error("AGENT_STORE_ACTIVE_CELLS JSON must be an array of cell id strings");
    }
    parsed = json.map((item) => item.trim()).filter(Boolean);
  } else {
    parsed = trimmed.split(",").map((item) => item.trim()).filter(Boolean);
  }
  const unique = [...new Set(parsed)].sort((a, b) => a.localeCompare(b));
  for (const shardId of unique) {
    if (!knownCellIds.includes(shardId)) {
      throw new Error(`AGENT_STORE_ACTIVE_CELLS references unconfigured cell ${shardId}`);
    }
  }
  return unique;
}

function parseMaxUsersPerCell(raw: string | undefined): number {
  if (raw === undefined || raw.trim() === "") return DEFAULT_MAX_USERS_PER_AGENT_STORE_CELL;
  const parsed = Number(raw.trim());
  if (!Number.isSafeInteger(parsed) || parsed < 1) {
    throw new Error(`AGENT_STORE_MAX_USERS_PER_CELL must be a positive integer, got ${JSON.stringify(raw)}`);
  }
  return parsed;
}

export function createAgentStoreCellRegistry(config: AgentStoreCellDsnMap): AgentStoreCellRegistry {
  const adminEntries = Object.entries(config.adminDsns);
  const clientEntries = Object.entries(config.clientDsns ?? {});
  const allKeys = [...new Set([...adminEntries.map(([k]) => k), ...clientEntries.map(([k]) => k)])].sort((a, b) => a.localeCompare(b));
  if (allKeys.length === 0) {
    throw new Error("At least one agent-store PostgreSQL cell DSN must be configured");
  }
  const adminMap = new Map<string, string>();
  for (const [shardId, dsn] of adminEntries) {
    if (!isValidAgentStoreShardId(shardId)) {
      throw new Error(`Invalid agent-store cell id: ${JSON.stringify(shardId)}`);
    }
    adminMap.set(shardId, assertValidDsn(dsn, `agent-store admin DSN for ${shardId}`));
  }
  const clientMap = new Map<string, string>();
  for (const [shardId, dsn] of clientEntries) {
    if (!isValidAgentStoreShardId(shardId)) {
      throw new Error(`Invalid agent-store cell id: ${JSON.stringify(shardId)}`);
    }
    clientMap.set(shardId, assertValidDsn(dsn, `agent-store client DSN for ${shardId}`));
  }
  const maxUsersPerCell = config.maxUsersPerCell ?? DEFAULT_MAX_USERS_PER_AGENT_STORE_CELL;
  if (!Number.isSafeInteger(maxUsersPerCell) || maxUsersPerCell < 1) {
    throw new Error(`maxUsersPerCell must be a positive integer, got ${String(maxUsersPerCell)}`);
  }
  const activeCellIds = config.activeCellIds !== undefined
    ? [...new Set(config.activeCellIds)].sort((a, b) => a.localeCompare(b))
    : allKeys;
  for (const shardId of activeCellIds) {
    if (!allKeys.includes(shardId)) {
      throw new Error(`Active agent-store cell ${shardId} is not configured`);
    }
  }
  return {
    cellIds: allKeys,
    activeCellIds,
    maxUsersPerCell,
    hasCell(shardId: string): boolean {
      return adminMap.has(shardId) || clientMap.has(shardId);
    },
    resolveAdminDsn(shardId?: string | null): string {
      const target = effectiveAgentStoreShardId(shardId);
      const dsn = adminMap.get(target);
      if (!dsn) {
        throw new Error(`No PostgreSQL agent-store admin DSN configured for cell ${target}`);
      }
      return dsn;
    },
    resolveClientDsn(shardId?: string | null): string {
      const target = effectiveAgentStoreShardId(shardId);
      const dsn = clientMap.get(target);
      if (!dsn) {
        throw new Error(`No PostgreSQL agent-store client DSN configured for cell ${target}`);
      }
      return dsn;
    },
    allAdminDsns() {
      return [...adminMap.entries()]
        .sort(([left], [right]) => left.localeCompare(right))
        .map(([shardId, adminDsn]) => ({ shardId, adminDsn }));
    },
  };
}

function applyDefaultCellFallback(
  dsns: Record<string, string>,
  fallback: string | undefined,
  envVarName: string,
): void {
  const trimmed = fallback?.trim();
  if (trimmed && !dsns[DEFAULT_AGENT_STORE_SHARD_ID]) {
    dsns[DEFAULT_AGENT_STORE_SHARD_ID] = assertValidDsn(trimmed, envVarName);
  }
}

function assertClientDsnsPresent(adminKeys: readonly string[], clientDsns: Readonly<Record<string, string>>): void {
  for (const shardId of adminKeys) {
    if (clientDsns[shardId]) continue;
    throw new Error(
      shardId === DEFAULT_AGENT_STORE_SHARD_ID
        ? "OPENCLAW_AGENT_STORE_CLIENT_DSN or AGENT_STORE_CELL_DSNS is required"
        : `AGENT_STORE_CELL_DSNS is missing a client DSN for cell ${shardId}`,
    );
  }
}

export function createAgentStoreCellRegistryFromEnv(
  env: NodeJS.ProcessEnv = process.env,
  options?: { readonly requireClientDsns?: boolean },
): AgentStoreCellRegistry {
  const adminDsns = parseAgentStoreCellDsnMap(env.AGENT_STORE_CELL_ADMIN_DSNS, "AGENT_STORE_CELL_ADMIN_DSNS");
  const rawClientCells = env.AGENT_STORE_CELL_DSNS ?? env.AGENT_STORE_CELL_CLIENT_DSNS;
  const clientDsns = parseAgentStoreCellDsnMap(rawClientCells, "AGENT_STORE_CELL_DSNS");

  applyDefaultCellFallback(adminDsns, env.OPENCLAW_AGENT_STORE_ADMIN_DSN, "OPENCLAW_AGENT_STORE_ADMIN_DSN");
  applyDefaultCellFallback(
    clientDsns,
    env.OPENCLAW_AGENT_STORE_CLIENT_DSN ?? env.OPENCLAW_AGENT_STORE_DSN,
    "OPENCLAW_AGENT_STORE_CLIENT_DSN",
  );

  const adminKeys = Object.keys(adminDsns);
  if (adminKeys.length === 0) {
    throw new Error("OPENCLAW_AGENT_STORE_ADMIN_DSN or AGENT_STORE_CELL_ADMIN_DSNS is required");
  }
  if (options?.requireClientDsns !== false) {
    assertClientDsnsPresent(adminKeys, clientDsns);
  }
  const knownCellIds = [...new Set([...adminKeys, ...Object.keys(clientDsns)])].sort((a, b) => a.localeCompare(b));
  const activeCellIds = parseActiveCellIds(env.AGENT_STORE_ACTIVE_CELLS, knownCellIds);
  const maxUsersPerCell = parseMaxUsersPerCell(env.AGENT_STORE_MAX_USERS_PER_CELL);
  return createAgentStoreCellRegistry({ adminDsns, clientDsns, activeCellIds, maxUsersPerCell });
}

export function resolveAgentStoreCellAllocationFromEnv(
  env: NodeJS.ProcessEnv = process.env,
): AgentStoreCellAllocationConfig | null {
  const hasCellEnv = Boolean(
    env.AGENT_STORE_CELL_ADMIN_DSNS?.trim() ||
    env.AGENT_STORE_CELL_DSNS?.trim() ||
    env.AGENT_STORE_CELL_CLIENT_DSNS?.trim() ||
    env.AGENT_STORE_ACTIVE_CELLS?.trim() ||
    env.AGENT_STORE_MAX_USERS_PER_CELL?.trim(),
  );
  if (!hasCellEnv) return null;
  const adminDsns = parseAgentStoreCellDsnMap(env.AGENT_STORE_CELL_ADMIN_DSNS, "AGENT_STORE_CELL_ADMIN_DSNS");
  const rawClientCells = env.AGENT_STORE_CELL_DSNS ?? env.AGENT_STORE_CELL_CLIENT_DSNS;
  const clientDsns = parseAgentStoreCellDsnMap(rawClientCells, "AGENT_STORE_CELL_DSNS");
  applyDefaultCellFallback(adminDsns, env.OPENCLAW_AGENT_STORE_ADMIN_DSN, "OPENCLAW_AGENT_STORE_ADMIN_DSN");
  applyDefaultCellFallback(
    clientDsns,
    env.OPENCLAW_AGENT_STORE_CLIENT_DSN ?? env.OPENCLAW_AGENT_STORE_DSN,
    "OPENCLAW_AGENT_STORE_CLIENT_DSN",
  );
  const knownCellIds = [...new Set([...Object.keys(adminDsns), ...Object.keys(clientDsns)])].sort((a, b) =>
    a.localeCompare(b),
  );
  const fallbackCells = knownCellIds.length > 0 ? knownCellIds : [DEFAULT_AGENT_STORE_SHARD_ID];
  return {
    activeCellIds: parseActiveCellIds(env.AGENT_STORE_ACTIVE_CELLS, fallbackCells),
    maxUsersPerCell: parseMaxUsersPerCell(env.AGENT_STORE_MAX_USERS_PER_CELL),
  };
}

function rawEnvClientCellDsns(env: NodeJS.ProcessEnv): string | undefined {
  return env.AGENT_STORE_CELL_DSNS?.trim()
    ? env.AGENT_STORE_CELL_DSNS
    : env.AGENT_STORE_CELL_CLIENT_DSNS;
}

function resolveExplicitShardRuntimeDsn(
  shardId: string,
  options: AgentStoreRuntimeDsnOptions | undefined,
  env: NodeJS.ProcessEnv,
): string {
  const target = effectiveAgentStoreShardId(shardId);
  const overrideDsn = options?.cellDsns?.[target]?.trim();
  if (overrideDsn) return overrideDsn;
  const envCellDsn = parseCachedEnvCellDsns(rawEnvClientCellDsns(env))[target];
  if (envCellDsn) return envCellDsn;
  const defaultEnvDsn = env.OPENCLAW_AGENT_STORE_DSN?.trim();
  if (target === DEFAULT_AGENT_STORE_SHARD_ID && defaultEnvDsn) return defaultEnvDsn;
  throw new Error(`No PostgreSQL agent-store DSN configured for cell ${target}`);
}

export function resolveAgentStoreRuntimeDsn(
  options?: AgentStoreRuntimeDsnOptions,
  env: NodeJS.ProcessEnv = process.env,
): string {
  const explicitDsn = options?.dsn?.trim();
  if (explicitDsn) return explicitDsn;
  if (options?.shardId != null) {
    return resolveExplicitShardRuntimeDsn(options.shardId, options, env);
  }
  const defaultEnvDsn = env.OPENCLAW_AGENT_STORE_DSN?.trim();
  if (defaultEnvDsn) return defaultEnvDsn;
  const overrideDefault = options?.cellDsns?.[DEFAULT_AGENT_STORE_SHARD_ID]?.trim();
  if (overrideDefault) return overrideDefault;
  const envCellDefault = parseCachedEnvCellDsns(rawEnvClientCellDsns(env))[DEFAULT_AGENT_STORE_SHARD_ID];
  if (envCellDefault) return envCellDefault;
  throw new Error("OPENCLAW_AGENT_STORE_DSN is required for the PostgreSQL agent store");
}

export async function readAgentStoreCellLoads(
  reader: Pick<PlatformStateRepositories, "users">,
  activeCellIds: readonly string[] = [DEFAULT_AGENT_STORE_SHARD_ID],
): Promise<AgentStoreCellLoad[]> {
  const users = await reader.users.records.listAll();
  const occupiedUsers = users.filter(
    (user) => user.accountLifecycle?.status !== "erasing" && (user.admitted || user.agentStoreShardId != null),
  );
  return computeAgentStoreCellLoads(activeCellIds, occupiedUsers);
}

export async function selectAgentStoreShardForAdmission(
  reader: Pick<PlatformStateRepositories, "users">,
  options: {
    readonly existingShardId?: string | null;
    readonly activeCellIds?: readonly string[];
    readonly maxUsersPerCell?: number;
  },
): Promise<string> {
  if (options.existingShardId != null) {
    return effectiveAgentStoreShardId(options.existingShardId);
  }
  const activeCellIds = options.activeCellIds?.length ? options.activeCellIds : [DEFAULT_AGENT_STORE_SHARD_ID];
  const cellLoads = await readAgentStoreCellLoads(reader, activeCellIds);
  return allocateAgentStoreShardId({
    existingShardId: options.existingShardId,
    cellLoads,
    maxUsersPerCell: options.maxUsersPerCell,
  });
}

export async function assignUserAgentStoreShardInTransaction(
  tx: PlatformStateTransaction,
  uid: string,
  options?: {
    readonly activeCellIds?: readonly string[];
    readonly maxUsersPerCell?: number;
  },
): Promise<string> {
  const user = await tx.users.records.get(uid);
  if (user === null) {
    throw new Error(`Cannot assign agent-store cell: user ${uid} does not exist`);
  }
  if (user.agentStoreShardId != null) {
    return effectiveAgentStoreShardId(user.agentStoreShardId);
  }
  const allocated = await selectAgentStoreShardForAdmission(tx, {
    existingShardId: user.agentStoreShardId,
    activeCellIds: options?.activeCellIds,
    maxUsersPerCell: options?.maxUsersPerCell,
  });
  await tx.users.records.patch(uid, { agentStoreShardId: allocated });
  return allocated;
}

export async function assignUserAgentStoreShard(
  store: PlatformStateStore,
  uid: string,
  options?: {
    readonly activeCellIds?: readonly string[];
    readonly maxUsersPerCell?: number;
  },
): Promise<string> {
  return store.transaction({ label: "agent-store-cells.assign-user" }, (tx) =>
    assignUserAgentStoreShardInTransaction(tx, uid, options),
  );
}
