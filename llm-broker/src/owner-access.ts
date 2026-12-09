import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import type { PlatformStateRepositories, PlatformUserRecord } from "@octogee/core/platform-state";
import {
  Sha256TtlLruCache,
  type ModelBrokerTokenTraceSource,
} from "@octogee/core/model-broker/tokens";

export interface ModelBrokerOwnerAccessInput {
  gatewayId: string;
  ownerUid: string | null;
  traceSource?: ModelBrokerTokenTraceSource | null;
  secretName?: string;
  bypassCache?: boolean;
}

export interface ModelBrokerOwnerAccessResolver {
  (input: ModelBrokerOwnerAccessInput): Promise<boolean>;
  invalidate?(gatewayId: string, ownerUid?: string | null): void;
  clearCache?(): void;
}

export interface ModelBrokerOwnerAccessResolverOptions {
  cacheTtlMs?: number;
  maxCacheEntries?: number;
  now?: () => number;
}

const DEFAULT_OWNER_ACCESS_CACHE_TTL_MS = 30_000;
const DEFAULT_OWNER_ACCESS_CACHE_MAX_ENTRIES = 10_000;

export function isSharedAgentTokenInput(
  input: Pick<ModelBrokerOwnerAccessInput, "traceSource" | "secretName">,
): boolean {
  if (input.traceSource === "shared_agent_model_token") return true;
  const secretName = input.secretName ?? "";
  return (
    secretName.startsWith("agent-model-token") ||
    secretName.startsWith("agent-embedding-token")
  );
}

function ownerAssignedForToken(
  user: PlatformUserRecord,
  input: ModelBrokerOwnerAccessInput,
): boolean {
  const assignedGatewayId = user.gateway?.gatewayId ?? null;
  if (isSharedAgentTokenInput(input)) {
    return assignedGatewayId === input.gatewayId;
  }
  return assignedGatewayId === null || assignedGatewayId === input.gatewayId;
}

function ownerAccessCacheKey(input: ModelBrokerOwnerAccessInput): string {
  return `${input.gatewayId}\0${input.ownerUid ?? ""}\0${isSharedAgentTokenInput(input) ? "1" : "0"}`;
}

export interface ModelBrokerOwnerResolver {
  (input: ModelBrokerOwnerAccessInput): Promise<string | null>;
  invalidate?(gatewayId: string, ownerUid?: string | null): void;
  clearCache?(): void;
}

export function createModelBrokerOwnerResolver(
  state: Pick<PlatformStateRepositories, "gateways" | "users">,
  options: ModelBrokerOwnerAccessResolverOptions = {},
): ModelBrokerOwnerResolver {
  const cacheTtlMs = options.cacheTtlMs ?? DEFAULT_OWNER_ACCESS_CACHE_TTL_MS;
  const now = options.now ?? Date.now;
  const cache = new Sha256TtlLruCache<{
    gatewayId: string;
    ownerUid: string;
  }>({
    ttlMs: cacheTtlMs,
    maxEntries: options.maxCacheEntries ?? DEFAULT_OWNER_ACCESS_CACHE_MAX_ENTRIES,
    now,
  });

  const resolve = (async (input: ModelBrokerOwnerAccessInput): Promise<string | null> => {
    const key = ownerAccessCacheKey(input);
    if (!input.bypassCache && cacheTtlMs > 0) {
      const cached = cache.get(key, now());
      if (cached) return cached.ownerUid;
    }

    const ownerUid = input.ownerUid || (await state.gateways.roots.get(input.gatewayId))?.ownerUid || null;
    if (!ownerUid) {
      cache.delete(key);
      return null;
    }
    const user = await state.users.records.get(ownerUid);
    const allowed =
      user !== null &&
      accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }) &&
      ownerAssignedForToken(user, input);
    if (allowed) {
      if (!input.bypassCache && cacheTtlMs > 0) {
        cache.set(key, { gatewayId: input.gatewayId, ownerUid }, now());
      }
      return ownerUid;
    }
    cache.delete(key);
    return null;
  }) as ModelBrokerOwnerResolver;

  resolve.invalidate = (gatewayId: string, ownerUid?: string | null) => {
    cache.deleteWhere(
      (entry) =>
        entry.gatewayId === gatewayId &&
        (ownerUid === undefined || entry.ownerUid === ownerUid),
    );
  };
  resolve.clearCache = () => {
    cache.clear();
  };

  return resolve;
}

export function createModelBrokerOwnerAccessResolver(
  state: Pick<PlatformStateRepositories, "gateways" | "users">,
  options: ModelBrokerOwnerAccessResolverOptions = {},
): ModelBrokerOwnerAccessResolver {
  const resolveOwner = createModelBrokerOwnerResolver(state, options);
  const resolve = (async (input: ModelBrokerOwnerAccessInput): Promise<boolean> =>
    (await resolveOwner(input)) !== null) as ModelBrokerOwnerAccessResolver;
  resolve.invalidate = resolveOwner.invalidate;
  resolve.clearCache = resolveOwner.clearCache;
  return resolve;
}
