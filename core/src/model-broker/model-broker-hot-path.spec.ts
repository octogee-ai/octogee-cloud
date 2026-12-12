import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { userAccountFromData, type UserAccountReader } from "../user-account.js";
import type { FundedBudget } from "./budget.js";
import {
  InFlightSpendReservationTracker,
  estimateRequestReservationUsd,
  fundedBudgetProjectedDenial,
  spendWindowGate,
} from "./gate.js";
import { createCachedOwnerModelBrokerGrantResolver } from "./limits.js";
import { operatorRailRegistry } from "./rails.js";
import {
  InMemoryModelBrokerTokenStore,
  Sha256TtlLruCache,
  createCachedModelBrokerTokenStore,
  createModelBrokerTokenStore,
  hashModelBrokerToken,
} from "./tokens.js";
import { InMemoryModelBrokerUsageStore, windowOwnerKey } from "./usage.js";

function gatewayRoot(gatewayId: string): Record<string, unknown> {
  return {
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
    modelBrokerLimits: { spendWindowUsd: 5, spendWeekUsd: 25, requestsPerMinute: 60 },
    preemption: null,
  };
}

describe("Sha256TtlLruCache", () => {
  it("hashes keys with SHA-256, evicts least-recently-used entries, and expires after TTL", () => {
    let now = 10_000;
    const cache = new Sha256TtlLruCache<string>({
      ttlMs: 30_000,
      maxEntries: 2,
      now: () => now,
    });

    cache.set("raw-secret-a", "val-a");
    cache.set("raw-secret-b", "val-b");
    expect(cache.get("raw-secret-a")).toBe("val-a");
    cache.set("raw-secret-c", "val-c");

    expect(cache.get("raw-secret-b")).toBeUndefined();
    expect(cache.get("raw-secret-a")).toBe("val-a");
    expect(cache.get("raw-secret-c")).toBe("val-c");
    expect(cache.hasRawKeyStored("raw-secret-a")).toBe(false);

    now += 30_000;
    expect(cache.get("raw-secret-a")).toBeUndefined();
    expect(cache.get("raw-secret-c")).toBeUndefined();
    expect(cache.size).toBe(0);
  });
});

describe("createCachedOwnerModelBrokerGrantResolver hot-path caching", () => {
  it("serves warm grant hits without querying PostgreSQL before checking the cache", async () => {
    const state = createDocumentFixtureStore({
      "gateways/shared-1": gatewayRoot("shared-1"),
    });
    const gatewayGetSpy = vi.spyOn(state.gateways.roots, "get");
    const accountGet = vi.fn(async (uid: string) => userAccountFromData(uid, { username: "alice" }));
    const accounts: UserAccountReader = {
      get: accountGet,
      getMany: async () => new Map(),
      list: async () => new Map(),
    };
    const resolveGrant = createCachedOwnerModelBrokerGrantResolver({
      rails: operatorRailRegistry(),
      state,
      accounts,
      ttlMs: 30_000,
    });

    const first = await resolveGrant({ gatewayId: "shared-1", ownerUid: "uid-1", now: 100_000 });
    const second = await resolveGrant({ gatewayId: "shared-1", ownerUid: "uid-1", now: 110_000 });
    const third = await resolveGrant({ gatewayId: "shared-1", ownerUid: "uid-1", now: 129_999 });

    expect(second).toEqual(first);
    expect(third).toEqual(first);
    expect(gatewayGetSpy).toHaveBeenCalledTimes(1);
    expect(accountGet).toHaveBeenCalledTimes(1);

    await resolveGrant({ gatewayId: "shared-1", ownerUid: "uid-1", now: 130_000 });
    expect(gatewayGetSpy).toHaveBeenCalledTimes(2);
    expect(accountGet).toHaveBeenCalledTimes(2);
  });
});

describe("InFlightSpendReservationTracker & concurrent cap gating", () => {
  it("prevents concurrent long-context requests from blowing past spendWindowUsd and spendWeekUsd", async () => {
    const usageStore = new InMemoryModelBrokerUsageStore();
    const tracker = new InFlightSpendReservationTracker();
    const estimated = estimateRequestReservationUsd({
      provider: "anthropic",
      model: "claude-opus-4-6",
      bodyBytes: 400_000,
      maxOutputTokens: 4_096,
      cacheWriteTtl: "5m",
    });
    expect(estimated).toBeGreaterThan(0.5);

    const budgetUsd = estimated * 2.2;
    const ownerKey = windowOwnerKey({ gatewayId: "shared-1", ownerUid: "uid-1" });
    const admitted: Array<{ release: () => void }> = [];
    let degradedCount = 0;

    await Promise.all(
      Array.from({ length: 6 }, () =>
        tracker.runSerialized(ownerKey, async () => {
          const wrapped = tracker.wrapUsageStore(usageStore);
          const gate = await spendWindowGate(
            {
              grant: {
                limits: { spendWindowUsd: budgetUsd, spendWeekUsd: budgetUsd, requestsPerMinute: null },
                policy: { freeTier: false, houseFallback: true },
                rail: "operator",
                fundedBudget: null,
              },
              gatewayId: "shared-1",
              ownerUid: "uid-1",
              usageStore: wrapped,
              now: () => 50_000,
            },
            budgetUsd,
            budgetUsd,
            estimated,
          );
          if ("allowed" in gate) throw new Error("unexpected denial");
          if (gate.degrade) {
            degradedCount += 1;
            return;
          }
          admitted.push(tracker.reserve({ ownerKey, amountUsd: estimated }));
        }),
      ),
    );

    expect(admitted).toHaveLength(2);
    expect(degradedCount).toBe(4);
    expect(tracker.reservedSpendUsd(ownerKey)).toBeCloseTo(estimated * 2, 8);

    for (const hold of admitted) {
      hold.release();
      hold.release();
    }
    expect(tracker.reservedSpendUsd(ownerKey)).toBe(0);
  });

  it("denies concurrent requests once projected spend exceeds fundedBudget.hardCapUsd", async () => {
    const budget: FundedBudget = {
      ownerUid: "uid-1",
      ledgerCollection: "fundedBudgets",
      ledgerKey: "uid-1_budget",
      ledgerBinding: { grantId: "g1" },
      ledgerRetentionMs: 60_000,
      expiresAtMs: 1_000_000,
      capUsd: 2,
      hardCapUsd: 2,
      nextCapIncreaseAtMs: null,
      logFields: {},
    };
    const usageStore = new InMemoryModelBrokerUsageStore();
    usageStore.fundedBudgetLedgers.set(budget.ledgerKey, {
      ownerUid: "uid-1",
      grantId: "g1",
      chargeUsd: 0.5,
      requestCount: 1,
      totalTokens: 100,
      updatedAt: 10_000,
    });
    const tracker = new InFlightSpendReservationTracker();
    const hold = tracker.reserve({
      ownerKey: "owner:uid-1",
      amountUsd: 1.0,
      fundedBudgetLedgerKey: budget.ledgerKey,
    });

    const wrapped = tracker.wrapUsageStore(usageStore)!;
    const ledger = await wrapped.readFundedBudgetLedger!(budget);
    expect(ledger?.chargeUsd).toBeCloseTo(1.5, 8);

    const denial = fundedBudgetProjectedDenial(budget, ledger!, 0.6, 50_000);
    expect(denial).toMatchObject({
      allowed: false,
      status: 402,
      budgetInterruption: "exhausted",
    });

    hold.release();
    const afterRelease = await wrapped.readFundedBudgetLedger!(budget);
    expect(afterRelease?.chargeUsd).toBeCloseTo(0.5, 8);
    expect(fundedBudgetProjectedDenial(budget, afterRelease!, 0.6, 50_000)).toBeNull();
  });

  it("applies balance holds and projected charge only during concurrent flights, leaving single sequential turns unlocked", async () => {
    const usageStore = new InMemoryModelBrokerUsageStore();
    const balanceRef = { collection: "creditBalances", ownerUid: "uid-1" };
    usageStore.setBalance(balanceRef, 0.4);
    const tracker = new InFlightSpendReservationTracker();

    const sequentialWrapped = tracker.wrapUsageStore(usageStore, 3.2)!;
    expect(await sequentialWrapped.readBalance!(balanceRef)).toBeCloseTo(0.4, 8);

    const hold = tracker.reserve({
      ownerKey: windowOwnerKey({ gatewayId: "shared-1", ownerUid: "uid-1" }),
      amountUsd: 0.3,
      balanceDebit: balanceRef,
    });
    const concurrentWrapped = tracker.wrapUsageStore(usageStore, 0.2)!;
    expect(await concurrentWrapped.readBalance!(balanceRef)).toBe(0);

    hold.release();
    expect(await concurrentWrapped.readBalance!(balanceRef)).toBeCloseTo(0.4, 8);
  });
});

describe("model broker token pointers, revocation, and SHA-256 LRU cache", () => {
  it("supports preservePreviousOnReissue pointers and revokes stale tokens on old gateways", async () => {
    const platform = createDocumentFixtureStore(new Map());
    const store = createModelBrokerTokenStore(platform);

    const old1 = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      pointerKey: "agent-model-token:shared-1:uid-alice:anthropic:model",
      preservePreviousOnReissue: true,
      ttlSeconds: 3_600,
      now: 1_000,
    });
    const old2 = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      pointerKey: "agent-model-token:shared-1:uid-alice:anthropic:model",
      preservePreviousOnReissue: true,
      ttlSeconds: 3_600,
      now: 2_000,
    });

    await expect(store.lookupToken(old1.token, 2_500)).resolves.toMatchObject({ outcome: "valid" });
    await expect(store.lookupToken(old2.token, 2_500)).resolves.toMatchObject({ outcome: "valid" });
    const pointer = await platform.access.modelBrokerGatewayTokens.get(
      "agent-model-token:shared-1:uid-alice:anthropic:model",
    );
    expect(pointer?.tokenHash).toBe(hashModelBrokerToken(old2.token));

    const moved = await store.issueToken({
      gatewayId: "shared-2",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-2-uid-alice",
      pointerKey: "agent-model-token:shared-2:uid-alice:anthropic:model",
      preservePreviousOnReissue: true,
      ttlSeconds: 3_600,
      now: 3_000,
    });
    const listForOwner = vi.spyOn(platform.access.modelBrokerTokens, "listForOwner");
    const revoked = await store.revokeOwnerGatewayTokens!({
      ownerUid: "uid-alice",
      excludeGatewayId: "shared-2",
      now: 3_000,
    });

    expect(listForOwner).toHaveBeenCalledWith("uid-alice", { omitRevoked: true });
    expect(revoked.revokedCount).toBe(2);
    await expect(store.lookupToken(old1.token, 3_500)).resolves.toMatchObject({ outcome: "revoked" });
    await expect(store.lookupToken(old2.token, 3_500)).resolves.toMatchObject({ outcome: "revoked" });
    await expect(store.lookupToken(moved.token, 3_500)).resolves.toMatchObject({ outcome: "valid" });
    expect(
      await platform.access.modelBrokerGatewayTokens.get(
        "agent-model-token:shared-1:uid-alice:anthropic:model",
      ),
    ).toBeNull();
  });

  it("caches valid lookups by SHA-256 and invalidates immediately on local revocation", async () => {
    const now = 10_000;
    const raw = new InMemoryModelBrokerTokenStore();
    const lookupSpy = vi.spyOn(raw, "lookupToken");
    const cached = createCachedModelBrokerTokenStore(raw, { ttlMs: 30_000, now: () => now });

    const issued = await cached.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "gateway-model-key-shared-1",
      ttlSeconds: 120,
      now,
    });

    await expect(cached.lookupToken(issued.token, now)).resolves.toMatchObject({ outcome: "valid" });
    await expect(cached.lookupToken(issued.token, now + 5_000)).resolves.toMatchObject({ outcome: "valid" });
    expect(cached.hasValidCachedToken(issued.token, now + 5_000)).toBe(true);
    expect(lookupSpy).toHaveBeenCalledTimes(1);

    await expect(cached.lookupTokenUncached(issued.token, now + 5_500)).resolves.toMatchObject({ outcome: "valid" });
    expect(lookupSpy).toHaveBeenCalledTimes(2);

    await cached.revokeGatewayToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "gateway-model-key-shared-1",
      now: now + 6_000,
    });
    expect(cached.hasValidCachedToken(issued.token, now + 6_000)).toBe(false);
    await expect(cached.lookupToken(issued.token, now + 6_000)).resolves.toMatchObject({ outcome: "revoked" });
  });
});
