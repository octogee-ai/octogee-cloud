import { describe, expect, it, vi } from "vitest";

import type { FundedBudget } from "./budget.js";
import type { OwnerModelBrokerGrant } from "./limits.js";
import {
  CHARGE_AT_COST,
  createModelBrokerRailRegistry,
  FUNDED_BUDGET_RAIL_ID,
  operatorRail,
  operatorRailRegistry,
  platformBalanceLedger,
  platformRailRegistry,
  PREPAID_BALANCE_RAIL_ID,
  requireSpendWindowAllowance,
  SPEND_WINDOW_RAIL_ID,
  UnknownModelBrokerRailError,
  type ModelBrokerRail,
} from "./rails.js";
import { InMemoryModelBrokerUsageStore } from "./usage.js";
import { WebResearchError } from "./web-research-error.js";

function grant(overrides: Partial<OwnerModelBrokerGrant> = {}): OwnerModelBrokerGrant {
  return {
    limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
    policy: { freeTier: false, houseFallback: true },
    rail: "operator",
    fundedBudget: null,
    ...overrides,
  };
}

const allowed = {
  allowed: true as const,
  degrade: false,
  degradeReason: null as string | null,
  houseModelDial: false,
  decision: null as string | null,
  windowCostUsd: null,
  weekCostUsd: null,
  balanceUsd: null,
  budgetFunded: false,
  budgetChargeUsd: null,
};

describe("model broker rail registry", () => {
  it("looks rails up by id and fails loud on an unregistered rail", () => {
    const registry = operatorRailRegistry();
    expect(registry.defaultRailId).toBe("operator");
    expect(registry.rail("operator")).toBe(operatorRail);
    expect(() => registry.rail("prepaid_credits")).toThrow(UnknownModelBrokerRailError);
    expect(() => registry.rail("prepaid_credits")).toThrow(/not registered: "prepaid_credits"/);
  });

  it("refuses duplicate ids and a default that is not registered", () => {
    const other: ModelBrokerRail = { ...operatorRail, id: "other" };
    expect(() => createModelBrokerRailRegistry({ rails: [operatorRail, operatorRail], defaultRailId: "operator" }))
      .toThrow(/unique/);
    expect(() => createModelBrokerRailRegistry({ rails: [other], defaultRailId: "operator" }))
      .toThrow(/default model broker rail is not registered/);
  });

  it("resolves no owner profile unless a registry supplies one", () => {
    expect(operatorRailRegistry().resolveOwnerProfile({ subscription: { tier: "personal" } }, "uid", 0)).toBeNull();
  });
});

describe("operator rail", () => {
  it("adds no gate of its own and never bills credits", async () => {
    const ctx = { grant: grant(), gatewayId: "g1", ownerUid: "u1", now: () => 0 };
    expect(operatorRail.requiresGate(grant(), "u1")).toBe(false);
    expect(await operatorRail.gate(ctx, { spendWindowUsd: 10, spendWeekUsd: 50 })).toBeNull();
    expect(operatorRail.meter({ grant: grant(), gate: { ...allowed, balanceUsd: 5 }, ownerUid: "u1" }))
      .toEqual({ countsTowardSpendWindow: true, charge: CHARGE_AT_COST });
    expect(operatorRail.meter({ grant: grant(), gate: { ...allowed, degrade: true }, ownerUid: "u1" }))
      .toEqual({ countsTowardSpendWindow: false, charge: CHARGE_AT_COST });
    expect(operatorRail.logFields(grant(), null)).toEqual({});
  });

  it("refuses a free-tier grant, which only a product rail can serve", async () => {
    const freeTier = grant({ policy: { freeTier: true, houseFallback: true } });
    const ctx = { grant: freeTier, gatewayId: "g1", ownerUid: "u1", now: () => 0 };
    expect(operatorRail.requiresGate(freeTier, "u1")).toBe(true);
    expect(await operatorRail.gate(ctx, { spendWindowUsd: null, spendWeekUsd: null })).toEqual({
      kind: "denied",
      decision: { allowed: false, status: 503, error: "free-tier policy needs a product model broker rail" },
    });
  });

  it("denies with 402 when the budget is exhausted and no house model is configured", async () => {
    const ctx = { grant: grant({ policy: { freeTier: false, houseFallback: false } }), gatewayId: "g1", ownerUid: "u1", now: () => 0 };
    const outcome = await operatorRail.budgetExhausted(ctx);
    expect(outcome).toMatchObject({ kind: "denied", decision: { allowed: false, status: 402 } });
    expect(outcome.kind === "denied" && outcome.decision.allowed === false ? outcome.decision.error : "")
      .toMatch(/no house model is configured/);
  });

  it("meters web research against the spend window and refuses when exhausted", async () => {
    const usageStore = new InMemoryModelBrokerUsageStore();
    const within = await operatorRail.allowance({
      usageStore,
      grant: grant({ limits: { spendWindowUsd: 10, spendWeekUsd: null, requestsPerMinute: null } }),
      gatewayId: "g1",
      ownerUid: "u1",
      now: 1_000,
    });
    expect(within).toEqual({ countsTowardSpendWindow: true, charge: CHARGE_AT_COST });

    await usageStore.recordUsage({
      eventId: "e1",
      requestId: "r1",
      upstreamId: null,
      provider: "anthropic",
      gatewayId: "g1",
      ownerUid: "u1",
      agentId: null,
      brokerTokenHash: "h",
      brokerTokenSecretName: "s",
      providerKeySource: "platform",
      providerKeySecretName: null,
      degraded: false,
      model: "claude-haiku-4-5",
      usage: { inputTokens: 0, outputTokens: 0, cacheCreationInputTokens: 0, cacheReadInputTokens: 0 },
      method: "POST",
      path: "/v1/messages",
      upstreamStatus: 200,
      now: 1_000,
      countsTowardSpendWindow: true,
      chargeUsd: 25,
      usageKind: "web_search",
    });
    await expect(operatorRail.allowance({
      usageStore,
      grant: grant({ limits: { spendWindowUsd: 10, spendWeekUsd: null, requestsPerMinute: null } }),
      gatewayId: "g1",
      ownerUid: "u1",
      now: 2_000,
    })).rejects.toMatchObject({ code: "allowance_exhausted", status: 429 });
  });

  it("lets a rail decide what happens when the window is exhausted without a house model", async () => {
    const usageStore = new InMemoryModelBrokerUsageStore();
    await usageStore.recordUsage({
      eventId: "e1",
      requestId: "r1",
      upstreamId: null,
      provider: "anthropic",
      gatewayId: "g1",
      ownerUid: "u1",
      agentId: null,
      brokerTokenHash: "h",
      brokerTokenSecretName: "s",
      providerKeySource: "platform",
      providerKeySecretName: null,
      degraded: false,
      model: "claude-haiku-4-5",
      usage: { inputTokens: 0, outputTokens: 0, cacheCreationInputTokens: 0, cacheReadInputTokens: 0 },
      method: "POST",
      path: "/v1/messages",
      upstreamStatus: 200,
      now: 1_000,
      countsTowardSpendWindow: true,
      chargeUsd: 25,
      usageKind: "web_search",
    });
    const input = {
      usageStore,
      grant: grant({
        limits: { spendWindowUsd: 10, spendWeekUsd: null, requestsPerMinute: null },
        policy: { freeTier: false, houseFallback: false },
      }),
      gatewayId: "g1",
      ownerUid: "u1",
      now: 2_000,
    };
    const fallback = { countsTowardSpendWindow: false, charge: { priceMultiplier: 1, balanceDebit: { collection: "balances", ownerUid: "u1" } } };
    expect(await requireSpendWindowAllowance(input, async () => fallback)).toEqual(fallback);
    await expect(requireSpendWindowAllowance(input, async () => {
      throw new WebResearchError("credits_exhausted", 402, "none");
    })).rejects.toMatchObject({ code: "credits_exhausted" });
  });
});

describe("operator rail spend throttle", () => {
  const under = {
    modelAccess: "catalog" as const,
    windowCostUsd: 1,
    windowBudgetUsd: 4,
    weekCostUsd: 2,
    weekBudgetUsd: 20,
    onOwnerCredential: false,
    houseFallback: false,
    balanceUsd: 9,
    fundedBudget: null,
    fundedLedger: null,
    now: 0,
  };

  it("stays clear while budgets have room", () => {
    expect(operatorRail.throttle(under)).toEqual({
      degraded: false,
      blocked: false,
      reason: null,
      balanceVisible: false,
    });
  });

  it("blocks a spent budget when no house model is configured, whatever the credit balance", () => {
    expect(operatorRail.throttle({ ...under, windowCostUsd: 4 })).toEqual({
      degraded: false,
      blocked: true,
      reason: "window_exhausted",
      balanceVisible: false,
    });
  });

  it("degrades a spent budget onto the house model when one is configured", () => {
    expect(operatorRail.throttle({ ...under, weekCostUsd: 20, houseFallback: true })).toEqual({
      degraded: true,
      blocked: false,
      reason: "week_exhausted",
      balanceVisible: false,
    });
  });

  it("ignores spend on the owner's own credential", () => {
    expect(operatorRail.throttle({ ...under, weekCostUsd: 20, onOwnerCredential: true }).blocked).toBe(false);
  });
});

describe("platform rail registry", () => {
  const registry = platformRailRegistry();

  it("registers operator, spend_window, prepaid_balance, and funded_budget rails", () => {
    expect(registry.defaultRailId).toBe("operator");
    expect(registry.railIds).toEqual([
      "operator",
      SPEND_WINDOW_RAIL_ID,
      PREPAID_BALANCE_RAIL_ID,
      FUNDED_BUDGET_RAIL_ID,
    ]);
    expect(registry.balanceLedger("u1")).toEqual(platformBalanceLedger("u1"));
  });

  describe("spend_window rail", () => {
    const rail = registry.rail(SPEND_WINDOW_RAIL_ID);

    it("degrades house-only grants onto the house model and 429s when the window is exhausted", async () => {
      const usageStore = new InMemoryModelBrokerUsageStore();
      const houseGrant = grant({
        rail: SPEND_WINDOW_RAIL_ID,
        limits: { spendWindowUsd: 5, spendWeekUsd: 20, requestsPerMinute: null },
        policy: { freeTier: true, houseFallback: true },
      });
      const ctx = { grant: houseGrant, gatewayId: "g1", ownerUid: "u1", usageStore, now: () => 1_000 };

      expect(rail.requiresGate(houseGrant, "u1")).toBe(true);
      expect(await rail.gate(ctx, { spendWindowUsd: 5, spendWeekUsd: 20 })).toMatchObject({
        kind: "state",
        degrade: true,
        degradeReason: "house_only",
        houseModelDial: true,
      });

      await usageStore.recordUsage({
        eventId: "e1",
        requestId: "r1",
        provider: "anthropic",
        gatewayId: "g1",
        ownerUid: "u1",
        model: "claude-haiku-4-5",
        usage: { inputTokens: 0, outputTokens: 0, cacheCreationInputTokens: 0, cacheReadInputTokens: 0 },
        method: "POST",
        path: "/v1/messages",
        upstreamStatus: 200,
        now: 1_000,
        chargeUsd: 6,
      });

      const denied = await rail.gate(ctx, { spendWindowUsd: 5, spendWeekUsd: 20 });
      expect(denied).toMatchObject({ kind: "denied", decision: { allowed: false, status: 429 } });
    });

    it("falls back to prepaid balance on exhaustion when houseFallback is false and applies priceMultiplier", async () => {
      const usageStore = new InMemoryModelBrokerUsageStore();
      usageStore.setBalance(platformBalanceLedger("u1"), 12);
      const paidGrant = grant({
        rail: SPEND_WINDOW_RAIL_ID,
        policy: { freeTier: false, houseFallback: false },
        priceMultiplier: 1.25,
      });
      const ctx = { grant: paidGrant, gatewayId: "g1", ownerUid: "u1", usageStore, now: () => 1_000 };

      const outcome = await rail.budgetExhausted(ctx);
      expect(outcome).toEqual({
        kind: "state",
        degrade: false,
        degradeReason: null,
        windowCostUsd: null,
        weekCostUsd: null,
        balanceUsd: 12,
      });
      expect(rail.meter({ grant: paidGrant, gate: { ...allowed, balanceUsd: 12 }, ownerUid: "u1" })).toEqual({
        countsTowardSpendWindow: false,
        charge: { priceMultiplier: 1.25, balanceDebit: platformBalanceLedger("u1") },
      });

      usageStore.setBalance(platformBalanceLedger("u1"), 0);
      expect(await rail.budgetExhausted(ctx)).toMatchObject({
        kind: "denied",
        decision: { allowed: false, status: 402 },
      });
    });
  });

  describe("prepaid_balance rail", () => {
    const rail = registry.rail(PREPAID_BALANCE_RAIL_ID);

    it("forwards when balance is positive and bills with grant priceMultiplier", async () => {
      const usageStore = new InMemoryModelBrokerUsageStore();
      usageStore.setBalance(platformBalanceLedger("u1"), 5);
      const prepaidGrant = grant({
        rail: PREPAID_BALANCE_RAIL_ID,
        policy: { freeTier: false, houseFallback: false },
        priceMultiplier: 1.4,
      });
      const ctx = { grant: prepaidGrant, gatewayId: "g1", ownerUid: "u1", usageStore, now: () => 1_000 };

      expect(rail.requiresGate(prepaidGrant, "u1")).toBe(true);
      expect(await rail.gate(ctx, { spendWindowUsd: null, spendWeekUsd: null })).toMatchObject({
        kind: "state",
        degrade: false,
        balanceUsd: 5,
      });
      expect(rail.meter({ grant: prepaidGrant, gate: { ...allowed, balanceUsd: 5 }, ownerUid: "u1" })).toEqual({
        countsTowardSpendWindow: false,
        charge: { priceMultiplier: 1.4, balanceDebit: platformBalanceLedger("u1") },
      });
    });

    it("degrades to house model when empty and houseFallback is true, or denies 402 when false", async () => {
      const usageStore = new InMemoryModelBrokerUsageStore();
      const withFallback = grant({
        rail: PREPAID_BALANCE_RAIL_ID,
        policy: { freeTier: false, houseFallback: true },
      });
      const withoutFallback = grant({
        rail: PREPAID_BALANCE_RAIL_ID,
        policy: { freeTier: false, houseFallback: false },
      });

      expect(await rail.gate(
        { grant: withFallback, gatewayId: "g1", ownerUid: "u1", usageStore, now: () => 1_000 },
        { spendWindowUsd: null, spendWeekUsd: null },
      )).toMatchObject({ kind: "state", degrade: true, degradeReason: "house_only" });

      expect(await rail.gate(
        { grant: withoutFallback, gatewayId: "g1", ownerUid: "u1", usageStore, now: () => 1_000 },
        { spendWindowUsd: null, spendWeekUsd: null },
      )).toMatchObject({ kind: "denied", decision: { allowed: false, status: 402 } });
    });
  });

  describe("funded_budget rail", () => {
    const rail = registry.rail(FUNDED_BUDGET_RAIL_ID);
    const budget: FundedBudget = {
      ownerUid: "u1",
      ledgerCollection: "model_broker_funded_budgets",
      ledgerKey: "fb-1",
      ledgerBinding: { grantId: "g-1" },
      ledgerRetentionMs: 60_000,
      expiresAtMs: 500_000,
      capUsd: 2,
      hardCapUsd: 6,
      nextCapIncreaseAtMs: null,
      unlockSchedule: [
        { atMs: 0, capUsd: 2 },
        { atMs: 100_000, capUsd: 6 },
      ],
      logFields: { campaign: "promo" },
    };

    function storeWithFunded(chargeUsd: number, balanceUsd = 0) {
      const usageStore = new InMemoryModelBrokerUsageStore();
      usageStore.fundedBudgetLedgers.set("fb-1", {
        ownerUid: "u1",
        grantId: "g-1",
        chargeUsd,
        requestCount: 1,
        totalTokens: 100,
        updatedAt: 1_000,
      });
      if (balanceUsd > 0) usageStore.setBalance(platformBalanceLedger("u1"), balanceUsd);
      return usageStore;
    }

    it("serves funded budget, transitions across unlockSchedule, falls back to prepaid balance, and reports interruptions", async () => {
      const fundedGrant = grant({
        rail: FUNDED_BUDGET_RAIL_ID,
        fundedBudget: budget,
        priceMultiplier: 1.3,
      });

      const activeStore = storeWithFunded(1.5);
      expect(await rail.gate(
        { grant: fundedGrant, gatewayId: "g1", ownerUid: "u1", usageStore: activeStore, now: () => 10_000 },
        { spendWindowUsd: null, spendWeekUsd: null },
      )).toMatchObject({ kind: "state", degrade: false, budgetFunded: true, budgetChargeUsd: 1.5 });

      const waitingStore = storeWithFunded(2);
      expect(await rail.gate(
        { grant: fundedGrant, gatewayId: "g1", ownerUid: "u1", usageStore: waitingStore, now: () => 40_000 },
        { spendWindowUsd: null, spendWeekUsd: null },
      )).toMatchObject({
        kind: "denied",
        decision: {
          allowed: false,
          status: 402,
          budgetInterruption: "awaiting_increase",
          retryAfterSeconds: 60,
        },
      });

      expect(await rail.gate(
        { grant: fundedGrant, gatewayId: "g1", ownerUid: "u1", usageStore: waitingStore, now: () => 100_000 },
        { spendWindowUsd: null, spendWeekUsd: null },
      )).toMatchObject({ kind: "state", degrade: false, budgetFunded: true });

      const fallbackStore = storeWithFunded(6, 9);
      expect(await rail.gate(
        { grant: fundedGrant, gatewayId: "g1", ownerUid: "u1", usageStore: fallbackStore, now: () => 120_000 },
        { spendWindowUsd: null, spendWeekUsd: null },
      )).toMatchObject({
        kind: "state",
        degrade: false,
        decision: "balance",
        balanceUsd: 9,
        budgetFunded: false,
      });
      expect(rail.meter({ grant: fundedGrant, gate: { ...allowed, balanceUsd: 9 }, ownerUid: "u1" })).toEqual({
        countsTowardSpendWindow: false,
        charge: { priceMultiplier: 1.3, balanceDebit: platformBalanceLedger("u1") },
      });

      const onBudgetInterruption = vi.fn();
      const exhaustedStore = storeWithFunded(6, 0);
      await expect(rail.allowance({
        usageStore: exhaustedStore,
        grant: fundedGrant,
        gatewayId: "g1",
        ownerUid: "u1",
        now: 120_000,
        onBudgetInterruption,
      })).rejects.toMatchObject({ code: "allowance_exhausted", status: 402 });
      expect(onBudgetInterruption).toHaveBeenCalledWith({ uid: "u1", reason: "exhausted" });
    });
  });
});
