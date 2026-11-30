import { describe, expect, it, vi } from "vitest";

import { operatorRailRegistry, platformBalanceLedger, platformRailRegistry } from "@octogee/core/model-broker/rails";
import { InMemoryModelBrokerUsageStore } from "@octogee/core/model-broker/usage";
import { createWebResearchService } from "../lib/web-research-service.js";

const NOW = 12_000;

describe("web research with no product rails", () => {
  it("charges operator-rail web research at provider cost", async () => {
    const usageStore = new InMemoryModelBrokerUsageStore();
    const service = createWebResearchService({
      rails: operatorRailRegistry(),
      usageStore,
      resolveGrant: async () => ({
        limits: { spendWindowUsd: 1, spendWeekUsd: null, requestsPerMinute: null },
        policy: { freeTier: false, houseFallback: true },
        rail: "operator",
        fundedBudget: null,
      }),
      braveSearch: async () => ({ provider: "brave" as const, requestId: "br-1", results: [] }),
      now: () => NOW,
      braveCostPerRequestUsd: 0.01,
      tavilyCostPerCreditUsd: 0.008,
    });

    await service.search({ gatewayId: "jack", ownerUid: "uid-jack", agentId: "a", requestId: "r", provider: "brave", query: "q" });

    expect(usageStore.events[0]).toMatchObject({ costUsd: 0.01, chargeUsd: 0.01 });
  });
});

it("honors hosted web pricing and prepaid balance, stopping before provider calls without a grant", async () => {
  const usageStore = new InMemoryModelBrokerUsageStore();
  const balance = platformBalanceLedger("uid-jack");
  usageStore.setBalance(balance, 1);
  const braveSearch = vi.fn(async () => ({ provider: "brave" as const, requestId: "br-1", results: [] }));
  const service = createWebResearchService({
    rails: platformRailRegistry(),
    usageStore,
    resolveGrant: vi.fn().mockResolvedValueOnce({
      limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
      policy: { freeTier: false, houseFallback: false },
      rail: "prepaid_balance",
      priceMultiplier: 1.25,
      webPriceMultiplier: 2,
    }).mockRejectedValueOnce(new Error("grant unavailable")),
    braveSearch,
    now: () => NOW,
    braveCostPerRequestUsd: 0.01,
    tavilyCostPerCreditUsd: 0.008,
  });
  const call = { gatewayId: "jack", ownerUid: "uid-jack", agentId: "a", provider: "brave" as const, query: "q" };

  await service.search({ ...call, requestId: "r1" });
  expect(usageStore.events[0]).toMatchObject({ costUsd: 0.01, chargeUsd: 0.02 });
  await expect(usageStore.readBalance(balance)).resolves.toBeCloseTo(0.98);
  await expect(service.search({ ...call, requestId: "r2" })).rejects.toMatchObject({ code: "billing_unavailable" });
  expect(braveSearch).toHaveBeenCalledTimes(1);
});
