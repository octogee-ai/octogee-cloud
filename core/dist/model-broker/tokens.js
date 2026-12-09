import * as crypto from "node:crypto";
const DEFAULT_LRU_TTL_MS = 30_000;
const DEFAULT_LRU_MAX_ENTRIES = 10_000;
export class Sha256TtlLruCache {
    ttlMs;
    maxEntries;
    now;
    entries = new Map();
    constructor(options = {}) {
        this.ttlMs = Math.max(0, options.ttlMs ?? DEFAULT_LRU_TTL_MS);
        this.maxEntries = Math.max(1, Math.floor(options.maxEntries ?? DEFAULT_LRU_MAX_ENTRIES));
        this.now = options.now ?? Date.now;
    }
    static hashKey(rawKey) {
        return crypto.createHash("sha256").update(rawKey, "utf8").digest("hex");
    }
    get size() {
        return this.entries.size;
    }
    hasRawKeyStored(rawKey) {
        return this.entries.has(rawKey);
    }
    get(rawKey, nowMs = this.now()) {
        return this.getByHash(Sha256TtlLruCache.hashKey(rawKey), nowMs);
    }
    getByHash(hash, nowMs = this.now()) {
        const entry = this.entries.get(hash);
        if (!entry)
            return undefined;
        if (nowMs >= entry.expiresAt) {
            this.entries.delete(hash);
            return undefined;
        }
        this.entries.delete(hash);
        this.entries.set(hash, entry);
        return entry.value;
    }
    set(rawKey, value, nowMs = this.now()) {
        const hash = Sha256TtlLruCache.hashKey(rawKey);
        this.setByHash(hash, value, nowMs);
        return hash;
    }
    setByHash(hash, value, nowMs = this.now()) {
        if (this.ttlMs <= 0)
            return;
        if (this.entries.has(hash)) {
            this.entries.delete(hash);
        }
        else if (this.entries.size >= this.maxEntries) {
            this.evict(nowMs);
        }
        this.entries.set(hash, { value, expiresAt: nowMs + this.ttlMs });
    }
    delete(rawKey) {
        return this.entries.delete(Sha256TtlLruCache.hashKey(rawKey));
    }
    deleteByHash(hash) {
        return this.entries.delete(hash);
    }
    deleteWhere(predicate) {
        let removed = 0;
        for (const [hash, entry] of this.entries) {
            if (predicate(entry.value, hash)) {
                this.entries.delete(hash);
                removed += 1;
            }
        }
        return removed;
    }
    clear() {
        this.entries.clear();
    }
    evict(nowMs) {
        for (const [hash, entry] of this.entries) {
            if (nowMs >= entry.expiresAt)
                this.entries.delete(hash);
        }
        while (this.entries.size >= this.maxEntries) {
            const oldest = this.entries.keys().next().value;
            if (oldest === undefined)
                break;
            this.entries.delete(oldest);
        }
    }
}
export function hashModelBrokerToken(token) {
    return crypto.createHash("sha256").update(token, "utf8").digest("hex");
}
function normalizeTtlSeconds(ttlSeconds) {
    if (ttlSeconds === null || ttlSeconds === undefined)
        return null;
    if (!Number.isFinite(ttlSeconds) || ttlSeconds <= 0)
        return null;
    return Math.floor(ttlSeconds);
}
function nonNegativeLimit(value) {
    return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}
export function normalizeModelBrokerTokenLimits(limits) {
    return {
        spendWindowUsd: nonNegativeLimit(limits?.spendWindowUsd),
        spendWeekUsd: nonNegativeLimit(limits?.spendWeekUsd),
        requestsPerMinute: nonNegativeLimit(limits?.requestsPerMinute),
    };
}
export function normalizeModelBrokerTokenPolicy(policy) {
    return {
        freeTier: policy?.freeTier === true,
        houseFallback: policy?.houseFallback !== false,
    };
}
function traceSource(value) {
    return value === "gateway_model_key_issuer" || value === "shared_agent_model_token"
        ? value
        : null;
}
function optionalTraceString(value) {
    return typeof value === "string" && value.length > 0 ? value : null;
}
function normalizeModelBrokerTokenTrace(trace) {
    const source = traceSource(trace?.source);
    if (!source)
        return null;
    return {
        source,
        ownerSlug: optionalTraceString(trace?.ownerSlug),
        agentId: optionalTraceString(trace?.agentId),
    };
}
function mintModelBrokerToken(input) {
    const now = input.now ?? Date.now();
    const ttl = normalizeTtlSeconds(input.ttlSeconds);
    const randomBytes = input.randomBytes ?? crypto.randomBytes;
    const token = `ogk_${input.gatewayId}_${randomBytes(32).toString("base64url")}`;
    return {
        token,
        record: {
            tokenHash: hashModelBrokerToken(token),
            gatewayId: input.gatewayId,
            ownerUid: input.ownerUid ?? null,
            provider: input.provider,
            purpose: input.purpose ?? "model",
            capped: true,
            secretName: input.secretName,
            createdAt: now,
            expiresAt: ttl ? now + ttl * 1000 : null,
            limits: normalizeModelBrokerTokenLimits(input.limits),
            policy: normalizeModelBrokerTokenPolicy(input.policy),
            trace: normalizeModelBrokerTokenTrace(input.trace),
            revoked: false,
        },
    };
}
function lookupOutcome(record, now) {
    if (record.revoked)
        return { outcome: "revoked", record };
    if (record.expiresAt !== null && record.expiresAt <= now)
        return { outcome: "expired", record };
    return { outcome: "valid", record };
}
function storedToken(record) {
    return {
        tokenHash: record.tokenHash,
        gatewayId: record.gatewayId,
        ownerUid: record.ownerUid,
        provider: record.provider,
        purpose: record.purpose,
        secretName: record.secretName,
        createdAt: record.createdAt,
        expiresAt: record.expiresAt,
        limits: record.limits,
        railPolicy: { ...record.policy },
        trace: record.trace === null ? null : { ...record.trace },
        revoked: record.revoked,
        revokedAt: record.revokedAt ?? null,
    };
}
function tokenRecord(token) {
    return {
        tokenHash: token.tokenHash,
        gatewayId: token.gatewayId,
        ownerUid: token.ownerUid,
        provider: token.provider,
        purpose: token.purpose,
        capped: true,
        secretName: token.secretName,
        createdAt: token.createdAt,
        expiresAt: token.expiresAt,
        limits: normalizeModelBrokerTokenLimits(token.limits),
        policy: normalizeModelBrokerTokenPolicy(token.railPolicy),
        trace: normalizeModelBrokerTokenTrace(token.trace),
        revoked: token.revoked,
        ...(token.revokedAt === null ? {} : { revokedAt: token.revokedAt }),
    };
}
function matchesGatewayRevocationFilter(gatewayId, input) {
    if (input.gatewayId !== undefined && gatewayId !== input.gatewayId)
        return false;
    if (input.excludeGatewayId !== undefined && gatewayId === input.excludeGatewayId)
        return false;
    return true;
}
export class InMemoryModelBrokerTokenStore {
    tokens = new Map();
    pointers = new Map();
    async issueToken(input) {
        const { token, record } = mintModelBrokerToken(input);
        const { tokenHash, createdAt: now } = record;
        this.tokens.set(tokenHash, record);
        if (!input.skipPointer) {
            const pointerKey = input.pointerKey ?? input.gatewayId;
            const previousHash = this.pointers.get(pointerKey);
            if (!input.preservePreviousOnReissue &&
                previousHash &&
                previousHash !== tokenHash &&
                this.tokens.has(previousHash)) {
                const previous = this.tokens.get(previousHash);
                this.tokens.set(previousHash, { ...previous, revoked: true, revokedAt: now });
            }
            this.pointers.set(pointerKey, tokenHash);
        }
        return { token, record };
    }
    async revokeGatewayToken(input) {
        const pointerKey = input.pointerKey ?? input.gatewayId;
        const tokenHash = this.pointers.get(pointerKey);
        if (!tokenHash)
            return { revoked: false };
        const existing = this.tokens.get(tokenHash);
        this.pointers.delete(pointerKey);
        if (!existing || existing.provider !== input.provider || existing.secretName !== input.secretName) {
            return { revoked: false };
        }
        this.tokens.set(tokenHash, {
            ...existing,
            revoked: true,
            revokedAt: input.now ?? Date.now(),
        });
        return { revoked: true };
    }
    async revokeOwnerGatewayTokens(input) {
        const revokedAt = input.now ?? Date.now();
        let revokedCount = 0;
        const revokedHashes = new Set();
        for (const [tokenHash, record] of this.tokens) {
            if (record.ownerUid !== input.ownerUid ||
                record.revoked ||
                !matchesGatewayRevocationFilter(record.gatewayId, input)) {
                continue;
            }
            this.tokens.set(tokenHash, { ...record, revoked: true, revokedAt });
            revokedHashes.add(tokenHash);
            revokedCount += 1;
        }
        for (const [pointerKey, tokenHash] of this.pointers) {
            const record = this.tokens.get(tokenHash);
            if (revokedHashes.has(tokenHash) ||
                (record &&
                    record.ownerUid === input.ownerUid &&
                    matchesGatewayRevocationFilter(record.gatewayId, input))) {
                this.pointers.delete(pointerKey);
            }
        }
        return { revokedCount };
    }
    async lookupToken(token, now = Date.now()) {
        const record = this.tokens.get(hashModelBrokerToken(token));
        return record ? lookupOutcome(record, now) : { outcome: "unknown" };
    }
}
async function replaceGatewayToken(state, token, pointerKey, preservePreviousOnReissue) {
    await state.transaction({ label: "model-broker-token.issue" }, async (tx) => {
        const pointer = preservePreviousOnReissue
            ? null
            : await tx.access.modelBrokerGatewayTokens.get(pointerKey);
        const previous = pointer === null ? null : await tx.access.modelBrokerTokens.get(pointer.tokenHash);
        await tx.access.modelBrokerTokens.create(token);
        if (previous !== null)
            await tx.access.modelBrokerTokens.revoke(previous.tokenHash, token.createdAt);
        await tx.access.modelBrokerGatewayTokens.put({
            pointerKey,
            gatewayId: token.gatewayId,
            ownerUid: token.ownerUid,
            provider: token.provider,
            secretName: token.secretName,
            tokenHash: token.tokenHash,
            updatedAt: token.createdAt,
        });
    });
}
export function createModelBrokerTokenStore(state) {
    return {
        async issueToken(input) {
            const issued = mintModelBrokerToken(input);
            const token = storedToken(issued.record);
            await (input.skipPointer
                ? state.access.modelBrokerTokens.create(token)
                : replaceGatewayToken(state, token, input.pointerKey ?? input.gatewayId, input.preservePreviousOnReissue === true));
            return issued;
        },
        async revokeGatewayToken(input) {
            const pointerKey = input.pointerKey ?? input.gatewayId;
            const revokedAt = input.now ?? Date.now();
            return state.transaction({ label: "model-broker-token.revoke" }, async (tx) => {
                const pointer = await tx.access.modelBrokerGatewayTokens.get(pointerKey);
                if (pointer === null || pointer.provider !== input.provider || pointer.secretName !== input.secretName) {
                    return { revoked: false };
                }
                await tx.access.modelBrokerTokens.revoke(pointer.tokenHash, revokedAt);
                await tx.access.modelBrokerGatewayTokens.delete(pointerKey);
                return { revoked: true };
            });
        },
        async revokeOwnerGatewayTokens(input) {
            const revokedAt = input.now ?? Date.now();
            const [tokens, pointers] = await Promise.all([
                state.access.modelBrokerTokens.listForOwner(input.ownerUid),
                state.access.modelBrokerGatewayTokens.listForOwner(input.ownerUid),
            ]);
            const tokensToRevoke = tokens.filter((record) => !record.revoked && matchesGatewayRevocationFilter(record.gatewayId, input));
            const pointersToDelete = pointers.filter((pointer) => matchesGatewayRevocationFilter(pointer.gatewayId, input));
            if (tokensToRevoke.length === 0 && pointersToDelete.length === 0) {
                return { revokedCount: 0 };
            }
            await state.transaction({ label: "model-broker-token.revoke-owner" }, async (tx) => {
                for (const record of tokensToRevoke) {
                    await tx.access.modelBrokerTokens.revoke(record.tokenHash, revokedAt);
                }
                for (const pointer of pointersToDelete) {
                    await tx.access.modelBrokerGatewayTokens.delete(pointer.pointerKey);
                }
            });
            return { revokedCount: tokensToRevoke.length };
        },
        async lookupToken(token, now = Date.now()) {
            const stored = await state.access.modelBrokerTokens.get(hashModelBrokerToken(token));
            return stored === null ? { outcome: "unknown" } : lookupOutcome(tokenRecord(stored), now);
        },
    };
}
export function createCachedModelBrokerTokenStore(store, options = {}) {
    const cache = new Sha256TtlLruCache(options);
    return {
        async issueToken(input) {
            const issued = await store.issueToken(input);
            if (!input.skipPointer && !input.preservePreviousOnReissue) {
                cache.deleteWhere((record) => record.gatewayId === input.gatewayId &&
                    record.provider === input.provider &&
                    record.secretName === input.secretName &&
                    record.tokenHash !== issued.record.tokenHash);
            }
            return issued;
        },
        async revokeGatewayToken(input) {
            const result = await store.revokeGatewayToken(input);
            cache.deleteWhere((record) => record.gatewayId === input.gatewayId &&
                record.provider === input.provider &&
                record.secretName === input.secretName);
            return result;
        },
        async revokeOwnerGatewayTokens(input) {
            const result = store.revokeOwnerGatewayTokens
                ? await store.revokeOwnerGatewayTokens(input)
                : { revokedCount: 0 };
            cache.deleteWhere((record) => record.ownerUid === input.ownerUid &&
                matchesGatewayRevocationFilter(record.gatewayId, input));
            return result;
        },
        async lookupToken(token, now = options.now?.() ?? Date.now()) {
            if (!token)
                return { outcome: "unknown" };
            const tokenHash = hashModelBrokerToken(token);
            const cached = cache.getByHash(tokenHash, now);
            if (cached) {
                const outcome = lookupOutcome(cached, now);
                if (outcome.outcome === "valid")
                    return outcome;
                cache.deleteByHash(tokenHash);
                return outcome;
            }
            const lookup = await store.lookupToken(token, now);
            if (lookup.outcome === "valid") {
                cache.setByHash(tokenHash, lookup.record, now);
            }
            else {
                cache.deleteByHash(tokenHash);
            }
            return lookup;
        },
        async lookupTokenUncached(token, now = options.now?.() ?? Date.now()) {
            if (!token)
                return { outcome: "unknown" };
            const tokenHash = hashModelBrokerToken(token);
            const lookup = await store.lookupToken(token, now);
            if (lookup.outcome === "valid") {
                cache.setByHash(tokenHash, lookup.record, now);
            }
            else {
                cache.deleteByHash(tokenHash);
            }
            return lookup;
        },
        hasValidCachedToken(token, now = options.now?.() ?? Date.now()) {
            if (!token)
                return false;
            const tokenHash = hashModelBrokerToken(token);
            const cached = cache.getByHash(tokenHash, now);
            if (!cached)
                return false;
            const outcome = lookupOutcome(cached, now);
            if (outcome.outcome !== "valid" || cached.capped !== true) {
                cache.deleteByHash(tokenHash);
                return false;
            }
            return true;
        },
        invalidateToken(token) {
            if (!token)
                return;
            cache.deleteByHash(hashModelBrokerToken(token));
        },
        invalidateTokenHash(tokenHash) {
            cache.deleteByHash(tokenHash);
        },
        invalidateOwner(ownerUid) {
            cache.deleteWhere((record) => record.ownerUid === ownerUid);
        },
        clearCache() {
            cache.clear();
        },
    };
}
