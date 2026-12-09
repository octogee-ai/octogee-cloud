import { readGatewayAuthorizationInStore, } from "../gateway-live-release.js";
import { Sha256TtlLruCache, normalizeModelBrokerTokenLimits, normalizeModelBrokerTokenPolicy, } from "./tokens.js";
export class MissingOwnerModelBrokerGrantError extends Error {
    constructor() {
        super("model broker owner grant required");
        this.name = "MissingOwnerModelBrokerGrantError";
    }
}
function finiteNumber(value) {
    return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}
export function parseOptionalLimitNumber(raw) {
    if (raw === undefined || raw === "")
        return null;
    const value = Number(raw);
    return Number.isFinite(value) && value >= 0 ? value : null;
}
export function envDefaultModelBrokerLimits(env = process.env) {
    return {
        spendWindowUsd: parseOptionalLimitNumber(env.MODEL_BROKER_SPEND_WINDOW_USD),
        spendWeekUsd: parseOptionalLimitNumber(env.MODEL_BROKER_SPEND_WEEK_USD),
        requestsPerMinute: parseOptionalLimitNumber(env.MODEL_BROKER_REQUESTS_PER_MINUTE),
    };
}
async function readOwnerProfile(accounts, ownerUid, now, rails) {
    if (!ownerUid)
        return null;
    const account = await accounts.get(ownerUid);
    if (!account)
        return null;
    return rails.resolveOwnerProfile({ ...account.planInputs }, ownerUid, now);
}
async function readGatewayLimitOverrides(state, gatewayId, authorization) {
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
function tighterLimit(owner, gateway) {
    if (gateway == null)
        return owner;
    return owner === null ? gateway : Math.min(owner, gateway);
}
function storedGrantLimits(limits, overrides, requireStoredGrant) {
    if (!requireStoredGrant)
        return normalizeModelBrokerTokenLimits({ ...limits, ...overrides });
    const owner = normalizeModelBrokerTokenLimits(limits);
    return {
        spendWindowUsd: tighterLimit(owner.spendWindowUsd, overrides.spendWindowUsd),
        spendWeekUsd: tighterLimit(owner.spendWeekUsd, overrides.spendWeekUsd),
        requestsPerMinute: tighterLimit(owner.requestsPerMinute, overrides.requestsPerMinute),
    };
}
function applyStoredOwnerGrant(storedGrant, overrides, requireStoredGrant) {
    return {
        limits: storedGrantLimits(storedGrant.limits, overrides, requireStoredGrant),
        policy: normalizeModelBrokerTokenPolicy(storedGrant.policy),
        rail: storedGrant.rail,
        fundedBudget: storedGrant.fundedBudget ?? null,
        ...(storedGrant.priceMultiplier !== undefined ? { priceMultiplier: storedGrant.priceMultiplier } : {}),
        ...(storedGrant.webPriceMultiplier !== undefined ? { webPriceMultiplier: storedGrant.webPriceMultiplier } : {}),
    };
}
export async function resolveOwnerModelBrokerGrant(input) {
    const overrides = await readGatewayLimitOverrides(input.state, input.gatewayId, input.gatewayAuthorization);
    if (input.ownerUid && input.ownerGrants) {
        const stored = await input.ownerGrants.getOwnerGrant(input.ownerUid);
        if (stored) {
            return applyStoredOwnerGrant(stored.grant, overrides, input.requireStoredGrant === true);
        }
    }
    if (input.ownerUid && input.requireStoredGrant)
        throw new MissingOwnerModelBrokerGrantError();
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
const DEFAULT_GRANT_CACHE_TTL_MS = 30_000;
const DEFAULT_GRANT_CACHE_MAX_ENTRIES = 10_000;
function cachedGrantBudgetIsFresh(grant, now) {
    const budget = grant.fundedBudget;
    if (!budget)
        return true;
    if (now >= budget.expiresAtMs)
        return false;
    if (budget.unlockSchedule && budget.unlockSchedule.length > 0)
        return true;
    return budget.nextCapIncreaseAtMs === null || now < budget.nextCapIncreaseAtMs;
}
function grantCacheKey(gatewayId, ownerUid) {
    return `${gatewayId}\0${ownerUid ?? ""}`;
}
export function createCachedOwnerModelBrokerGrantResolver(opts) {
    const ttlMs = opts.ttlMs ?? DEFAULT_GRANT_CACHE_TTL_MS;
    const maxEntries = opts.maxEntries ?? DEFAULT_GRANT_CACHE_MAX_ENTRIES;
    const cache = new Sha256TtlLruCache({ ttlMs, maxEntries });
    const resolve = (async ({ gatewayId, ownerUid, now, requireStoredGrant }) => {
        if (requireStoredGrant) {
            return resolveOwnerModelBrokerGrant({
                ...opts,
                gatewayId,
                ownerUid: ownerUid ?? undefined,
                now,
                requireStoredGrant,
            });
        }
        const key = grantCacheKey(gatewayId, ownerUid);
        const cached = cache.get(key, now);
        if (cached && cachedGrantBudgetIsFresh(cached.grant, now)) {
            return cached.grant;
        }
        if (cached)
            cache.delete(key);
        const authorization = await readGatewayAuthorizationInStore(opts.state, gatewayId);
        if (!authorization) {
            throw new Error(`durable root config unavailable for gateways/${gatewayId}`);
        }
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
        cache.set(key, { gatewayId, ownerUid, grant }, now);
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
    });
    resolve.invalidate = (gatewayId, ownerUid) => {
        if (ownerUid !== undefined) {
            cache.delete(grantCacheKey(gatewayId, ownerUid));
            return;
        }
        cache.deleteWhere((entry) => entry.gatewayId === gatewayId);
    };
    resolve.invalidateOwner = (ownerUid) => {
        cache.deleteWhere((entry) => entry.ownerUid === ownerUid);
    };
    resolve.clear = () => {
        cache.clear();
    };
    return resolve;
}
