import type { UserAccountReader } from "../user-account.js";
import {
  readGatewayAuthorizationInStore,
  type GatewayAuthorization,
  type GatewayRootReader,
} from "../gateway-live-release.js";
import {
  normalizeModelBrokerTokenLimits,
  normalizeModelBrokerTokenPolicy,
  type ModelBrokerTokenLimits,
  type ModelBrokerTokenPolicy,
} from "./tokens.js";
import type { FundedBudget } from "./budget.js";
import type { ModelBrokerRailRegistry, OwnerRailProfile } from "./rails.js";

export interface OwnerModelBrokerGrant {
  limits: ModelBrokerTokenLimits;
  policy: ModelBrokerTokenPolicy;
  rail: string;
  fundedBudget?: FundedBudget | null;
  priceMultiplier?: number;
  webPriceMultiplier?: number | null;
}

export class MissingOwnerModelBrokerGrantError extends Error {
  constructor() {
    super("model broker owner grant required");
    this.name = "MissingOwnerModelBrokerGrantError";
  }
}

export interface OwnerGrantReader {
  getOwnerGrant(ownerUid: string): Promise<{ readonly grant: OwnerModelBrokerGrant } | null>;
}

export interface ModelBrokerGrantReaders {
  readonly state: GatewayRootReader;
  readonly accounts: UserAccountReader;
  readonly ownerGrants?: OwnerGrantReader;
}

function finiteNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}

export function parseOptionalLimitNumber(raw: string | undefined): number | null {
  if (raw === undefined || raw === "") return null;
  const value = Number(raw);
  return Number.isFinite(value) && value >= 0 ? value : null;
}

export function envDefaultModelBrokerLimits(
  env: NodeJS.ProcessEnv = process.env,
): Partial<ModelBrokerTokenLimits> {
  return {
    spendWindowUsd: parseOptionalLimitNumber(env.MODEL_BROKER_SPEND_WINDOW_USD),
    spendWeekUsd: parseOptionalLimitNumber(env.MODEL_BROKER_SPEND_WEEK_USD),
    requestsPerMinute: parseOptionalLimitNumber(env.MODEL_BROKER_REQUESTS_PER_MINUTE),
  };
}

async function readOwnerProfile(
  accounts: UserAccountReader,
  ownerUid: string | undefined,
  now: number,
  rails: ModelBrokerRailRegistry,
): Promise<OwnerRailProfile | null> {
  if (!ownerUid) return null;
  const account = await accounts.get(ownerUid);
  if (!account) return null;
  return rails.resolveOwnerProfile({ ...account.planInputs }, ownerUid, now);
}

async function readGatewayLimitOverrides(
  state: GatewayRootReader,
  gatewayId: string,
  authorization?: GatewayAuthorization,
): Promise<Partial<ModelBrokerTokenLimits>> {
  const resolved = authorization ?? await readGatewayAuthorizationInStore(state, gatewayId);
  if (!resolved) {
    throw new Error(`durable root config unavailable for gateways/${gatewayId}`);
  }
  const raw = resolved.config.modelBrokerLimits ?? {};
  const spendWindowUsd = finiteNumber(raw.spendWindowUsd);
  const spendWeekUsd = finiteNumber(raw.spendWeekUsd);
  const requestsPerMinute = finiteNumber(raw.requestsPerMinute);
  return {
    ...(spendWindowUsd === null ? {} : { spendWindowUsd }),
    ...(spendWeekUsd === null ? {} : { spendWeekUsd }),
    ...(requestsPerMinute === null ? {} : { requestsPerMinute }),
  };
}

function tighterLimit(owner: number | null, gateway: number | null | undefined): number | null {
  if (gateway == null) return owner;
  return owner === null ? gateway : Math.min(owner, gateway);
}

function storedGrantLimits(
  limits: ModelBrokerTokenLimits,
  overrides: Partial<ModelBrokerTokenLimits>,
  requireStoredGrant: boolean,
): ModelBrokerTokenLimits {
  if (!requireStoredGrant) return normalizeModelBrokerTokenLimits({ ...limits, ...overrides });
  const owner = normalizeModelBrokerTokenLimits(limits);
  return {
    spendWindowUsd: tighterLimit(owner.spendWindowUsd, overrides.spendWindowUsd),
    spendWeekUsd: tighterLimit(owner.spendWeekUsd, overrides.spendWeekUsd),
    requestsPerMinute: tighterLimit(owner.requestsPerMinute, overrides.requestsPerMinute),
  };
}

function applyStoredOwnerGrant(
  storedGrant: OwnerModelBrokerGrant,
  overrides: Partial<ModelBrokerTokenLimits>,
  requireStoredGrant: boolean,
): OwnerModelBrokerGrant {
  return {
    limits: storedGrantLimits(storedGrant.limits, overrides, requireStoredGrant),
    policy: normalizeModelBrokerTokenPolicy(storedGrant.policy),
    rail: storedGrant.rail,
    fundedBudget: storedGrant.fundedBudget ?? null,
    ...(storedGrant.priceMultiplier !== undefined ? { priceMultiplier: storedGrant.priceMultiplier } : {}),
    ...(storedGrant.webPriceMultiplier !== undefined ? { webPriceMultiplier: storedGrant.webPriceMultiplier } : {}),
  };
}

export async function resolveOwnerModelBrokerGrant(input: ModelBrokerGrantReaders & {
  gatewayId: string;
  ownerUid?: string;
  now: number;
  defaults?: Partial<ModelBrokerTokenLimits> | null;
  gatewayAuthorization?: GatewayAuthorization;
  requireStoredGrant?: boolean;
  rails: ModelBrokerRailRegistry;
}): Promise<OwnerModelBrokerGrant> {
  const overrides = await readGatewayLimitOverrides(
    input.state,
    input.gatewayId,
    input.gatewayAuthorization,
  );
  if (input.ownerUid && input.ownerGrants) {
    const stored = await input.ownerGrants.getOwnerGrant(input.ownerUid);
    if (stored) {
      return applyStoredOwnerGrant(stored.grant, overrides, input.requireStoredGrant === true);
    }
  }
  if (input.ownerUid && input.requireStoredGrant) throw new MissingOwnerModelBrokerGrantError();
  const tier = await readOwnerProfile(input.accounts, input.ownerUid, input.now, input.rails);
  const rail = tier?.rail ?? input.rails.defaultRailId;
  const limits = normalizeModelBrokerTokenLimits({
    ...(input.defaults ?? {}),
    ...(tier === null || !tier.windowBudgets
      ? {}
      : { spendWindowUsd: tier.spendWindowUsd, spendWeekUsd: tier.spendWeekUsd }),
    ...overrides,
  });
  const policy = normalizeModelBrokerTokenPolicy({
    freeTier: tier?.freeTier === true,
    houseFallback: tier?.houseFallback !== false,
  });
  return { limits, policy, rail, fundedBudget: tier?.fundedBudget ?? null };
}

export interface LiveOwnerGrantInput {
  gatewayId: string;
  ownerUid: string | null;
  requireStoredGrant?: boolean;
  now: number;
}

export type LiveOwnerGrantResolver = (
  input: LiveOwnerGrantInput,
) => Promise<OwnerModelBrokerGrant>;

export type CachedOwnerGrantResolver = LiveOwnerGrantResolver & {
  invalidateOwner(ownerUid: string): void;
  clear(): void;
};

const DEFAULT_GRANT_CACHE_TTL_MS = 60_000;
const DEFAULT_GRANT_CACHE_MAX_ENTRIES = 10_000;

function cachedGrantIsFresh(
  entry: { grant: OwnerModelBrokerGrant; resolvedAt: number },
  now: number,
  ttlMs: number,
): boolean {
  if (now - entry.resolvedAt >= ttlMs) return false;
  const budget = entry.grant.fundedBudget;
  if (!budget) return true;
  if (now >= budget.expiresAtMs) return false;
  if (budget.unlockSchedule && budget.unlockSchedule.length > 0) return true;
  return budget.nextCapIncreaseAtMs === null || now < budget.nextCapIncreaseAtMs;
}

function mutableLimitFingerprint(authorization: GatewayAuthorization): string {
  const limits = authorization.config.modelBrokerLimits;
  return [
    authorization.gateway.updatedAt,
    authorization.config.configSchemaVersion,
    limits?.spendWindowUsd ?? null,
    limits?.spendWeekUsd ?? null,
    limits?.requestsPerMinute ?? null,
  ].join(":");
}

export function createCachedOwnerModelBrokerGrantResolver(opts: ModelBrokerGrantReaders & {
  rails: ModelBrokerRailRegistry;
  defaults?: Partial<ModelBrokerTokenLimits> | null;
  ttlMs?: number;
  maxEntries?: number;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
}): CachedOwnerGrantResolver {
  const ttlMs = opts.ttlMs ?? DEFAULT_GRANT_CACHE_TTL_MS;
  const maxEntries = opts.maxEntries ?? DEFAULT_GRANT_CACHE_MAX_ENTRIES;
  const cache = new Map<string, { grant: OwnerModelBrokerGrant; resolvedAt: number; ownerUid: string | null }>();
  const keysByOwner = new Map<string, Set<string>>();

  const deleteKey = (key: string): void => {
    const entry = cache.get(key);
    if (!entry) return;
    cache.delete(key);
    if (entry.ownerUid) {
      const ownerKeys = keysByOwner.get(entry.ownerUid);
      ownerKeys?.delete(key);
      if (ownerKeys && ownerKeys.size === 0) keysByOwner.delete(entry.ownerUid);
    }
  };

  const setKey = (key: string, grant: OwnerModelBrokerGrant, resolvedAt: number, ownerUid: string | null): void => {
    cache.set(key, { grant, resolvedAt, ownerUid });
    if (ownerUid) {
      let ownerKeys = keysByOwner.get(ownerUid);
      if (!ownerKeys) {
        ownerKeys = new Set();
        keysByOwner.set(ownerUid, ownerKeys);
      }
      ownerKeys.add(key);
    }
  };

  const sweepExpired = (now: number): void => {
    if (cache.size < maxEntries) return;
    let evicted = 0;
    for (const [key, entry] of cache) {
      if (now - entry.resolvedAt >= ttlMs) {
        deleteKey(key);
        evicted += 1;
      }
    }
    while (cache.size >= maxEntries) {
      const oldest = cache.keys().next().value;
      if (oldest === undefined) break;
      deleteKey(oldest);
      evicted += 1;
    }
    opts.log?.("llm-broker grant cache swept", { evicted, remaining: cache.size });
  };

  const resolve: LiveOwnerGrantResolver = async ({ gatewayId, ownerUid, now, requireStoredGrant }) => {
    if (requireStoredGrant) {
      return resolveOwnerModelBrokerGrant({ ...opts, gatewayId, ownerUid: ownerUid ?? undefined, now, requireStoredGrant });
    }
    const authorization = await readGatewayAuthorizationInStore(opts.state, gatewayId);
    if (!authorization) {
      throw new Error(`durable root config unavailable for gateways/${gatewayId}`);
    }
    const key = `${gatewayId}:${mutableLimitFingerprint(authorization)}:${ownerUid ?? ""}`;
    const cached = cache.get(key);
    if (cached && cachedGrantIsFresh(cached, now, ttlMs)) return cached.grant;
    if (cached) deleteKey(key);
    sweepExpired(now);

    const grant = await resolveOwnerModelBrokerGrant({
      state: opts.state,
      accounts: opts.accounts,
      ownerGrants: opts.ownerGrants,
      gatewayId,
      ownerUid: ownerUid ?? undefined,
      now,
      defaults: opts.defaults,
      gatewayAuthorization: authorization,
      rails: opts.rails,
    });
    setKey(key, grant, now, ownerUid);
    opts.log?.("llm-broker grant resolved", {
      gatewayId,
      ownerUid,
      spendWindowUsd: grant.limits.spendWindowUsd,
      spendWeekUsd: grant.limits.spendWeekUsd,
      requestsPerMinute: grant.limits.requestsPerMinute,
      freeTier: grant.policy.freeTier,
      rail: grant.rail,
      ...grant.fundedBudget?.logFields,
    });
    return grant;
  };

  return Object.assign(resolve, {
    invalidateOwner(ownerUid: string): void {
      const ownerKeys = keysByOwner.get(ownerUid);
      if (!ownerKeys) return;
      for (const key of [...ownerKeys]) deleteKey(key);
    },
    clear(): void {
      cache.clear();
      keysByOwner.clear();
    },
  });
}
