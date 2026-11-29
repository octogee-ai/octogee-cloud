import { describe, expect, it, vi } from "vitest";
import { usageWindowStartMs, weekWindowStartMs } from "@octogee/shared/types/model-broker-usage";
import {
  createInMemoryModelBrokerUsageLedger,
  createPostgresModelBrokerUsageLedger,
  FundedBudgetConflictError,
  type ModelBrokerUsageLedgerEntry,
} from "./model-broker-usage-ledger.js";
import type { OwnerModelBrokerGrant } from "./model-broker/limits.js";

const NOW = 1_800_000_000_000;

function sampleEntry(overrides: Partial<ModelBrokerUsageLedgerEntry> = {}): ModelBrokerUsageLedgerEntry {
  return {
    eventId: "evt-1",
    ownerKey: "uid-a",
    createdAt: NOW,
    expiresAt: NOW + 1_000_000,
    event: {
      eventId: "evt-1",
      ownerUid: "uid-a",
      totalTokens: 1_000,
      costUsd: 0.5,
      chargeUsd: 0.75,
    },
    totalTokens: 1_000,
    costUsd: 0.5,
    chargeUsd: 0.75,
    spendPeriods: [
      { period: "window", startMs: usageWindowStartMs(NOW) },
      { period: "week", startMs: weekWindowStartMs(NOW) },
    ],
    ...overrides,
  };
}

const sampleGrant: OwnerModelBrokerGrant = {
  rail: "prepaid_balance",
  limits: { spendWindowUsd: 10, spendWeekUsd: 50, requestsPerMinute: 30 },
  policy: { freeTier: false, houseFallback: false },
  priceMultiplier: 1.25,
  fundedBudget: null,
};

describe("model broker usage ledger (in-memory contract)", () => {
  it("applies balance adjustments idempotently and debits balance atomically once per eventId", async () => {
    const ledger = createInMemoryModelBrokerUsageLedger();

    expect(await ledger.readBalance("uid-a")).toBe(0);
    expect(await ledger.adjustBalance({ idempotencyKey: "adj-1", ownerUid: "uid-a", deltaUsd: 10, nowMs: NOW }))
      .toEqual({ ownerUid: "uid-a", balanceUsd: 10, applied: true });
    expect(await ledger.adjustBalance({ idempotencyKey: "adj-1", ownerUid: "uid-a", deltaUsd: 10, nowMs: NOW + 1 }))
      .toEqual({ ownerUid: "uid-a", balanceUsd: 10, applied: false });
    expect(await ledger.adjustBalance({ idempotencyKey: "adj-2", ownerUid: "uid-a", deltaUsd: -2.5, nowMs: NOW + 2 }))
      .toEqual({ ownerUid: "uid-a", balanceUsd: 7.5, applied: true });

    const debit = sampleEntry({ eventId: "evt-debit", balanceDebitOwnerUid: "uid-a", spendPeriods: [] });
    expect(await ledger.record(debit)).toBe(true);
    expect(await ledger.record(debit)).toBe(false);
    expect(await ledger.readBalance("uid-a")).toBeCloseTo(6.75, 8);
  });

  it("manages funded budget upserts, binding conflicts, and atomic charges", async () => {
    const ledger = createInMemoryModelBrokerUsageLedger();
    const binding = { campaign: "launch", revision: 1 };

    const created = await ledger.upsertFundedBudget({
      ledgerKey: "fb-1",
      ownerUid: "uid-a",
      binding,
      expiresAtMs: NOW + 100_000,
      nowMs: NOW,
    });
    expect(created).toEqual({
      ledgerKey: "fb-1",
      ownerUid: "uid-a",
      binding,
      chargeUsd: 0,
      requestCount: 0,
      totalTokens: 0,
      updatedAt: NOW,
      expiresAtMs: NOW + 100_000,
    });

    await expect(ledger.record(sampleEntry({
      eventId: "evt-missing-fb",
      fundedBudget: { ledgerKey: "fb-missing", ownerUid: "uid-a", binding, expiresAtMs: NOW + 100_000 },
    }))).rejects.toThrow(/ledger missing/);

    await expect(ledger.record(sampleEntry({
      eventId: "evt-wrong-binding",
      fundedBudget: { ledgerKey: "fb-1", ownerUid: "uid-a", binding: { campaign: "launch", revision: 2 }, expiresAtMs: NOW + 100_000 },
    }))).rejects.toThrow(/ledger missing/);

    expect(await ledger.record(sampleEntry({
      eventId: "evt-fb-1",
      spendPeriods: [],
      fundedBudget: { ledgerKey: "fb-1", ownerUid: "uid-a", binding, expiresAtMs: NOW + 150_000 },
    }))).toBe(true);
    expect(await ledger.record(sampleEntry({
      eventId: "evt-fb-1",
      spendPeriods: [],
      fundedBudget: { ledgerKey: "fb-1", ownerUid: "uid-a", binding, expiresAtMs: NOW + 150_000 },
    }))).toBe(false);

    const updated = await ledger.upsertFundedBudget({
      ledgerKey: "fb-1",
      ownerUid: "uid-a",
      binding,
      expiresAtMs: NOW + 200_000,
      nowMs: NOW + 50,
    });
    expect(updated).toMatchObject({
      chargeUsd: 0.75,
      requestCount: 1,
      totalTokens: 1_000,
      expiresAtMs: NOW + 200_000,
    });

    await expect(ledger.upsertFundedBudget({
      ledgerKey: "fb-1",
      ownerUid: "uid-b",
      binding,
      expiresAtMs: NOW + 200_000,
      nowMs: NOW + 60,
    })).rejects.toThrow(FundedBudgetConflictError);
  });

  it("stores, reads, and deletes owner grants", async () => {
    const ledger = createInMemoryModelBrokerUsageLedger();

    expect(await ledger.getOwnerGrant("uid-a")).toBeNull();
    expect(await ledger.putOwnerGrant("uid-a", sampleGrant, NOW)).toEqual({
      ownerUid: "uid-a",
      grant: sampleGrant,
      updatedAt: NOW,
    });
    expect(await ledger.getOwnerGrant("uid-a")).toEqual({
      ownerUid: "uid-a",
      grant: sampleGrant,
      updatedAt: NOW,
    });
    expect(await ledger.deleteOwnerGrant("uid-a")).toBe(true);
    expect(await ledger.deleteOwnerGrant("uid-a")).toBe(false);
    expect(await ledger.getOwnerGrant("uid-a")).toBeNull();
  });

  it("paginates usage events strictly by seq cursor and builds owner usage summaries", async () => {
    const ledger = createInMemoryModelBrokerUsageLedger();
    await ledger.adjustBalance({ idempotencyKey: "topup-1", ownerUid: "uid-a", deltaUsd: 20, nowMs: NOW });
    await ledger.upsertFundedBudget({
      ledgerKey: "fb-active",
      ownerUid: "uid-a",
      binding: { id: "a" },
      expiresAtMs: NOW + 10_000,
      nowMs: NOW,
    });
    await ledger.upsertFundedBudget({
      ledgerKey: "fb-expired",
      ownerUid: "uid-a",
      binding: { id: "b" },
      expiresAtMs: NOW - 1,
      nowMs: NOW - 10,
    });

    await ledger.record(sampleEntry({ eventId: "evt-1" }));
    await ledger.record(sampleEntry({ eventId: "evt-2", ownerKey: "uid-b" }));
    await ledger.record(sampleEntry({ eventId: "evt-3", balanceDebitOwnerUid: "uid-a", spendPeriods: [] }));

    const page1 = await ledger.listUsageEvents({ afterSeq: 0, limit: 2 });
    expect(page1.events.map((e) => [e.seq, e.eventId])).toEqual([[1, "evt-1"], [2, "evt-2"]]);
    expect(page1.nextSeq).toBe(2);

    const page2 = await ledger.listUsageEvents({ afterSeq: page1.nextSeq, limit: 2 });
    expect(page2.events.map((e) => [e.seq, e.eventId])).toEqual([[3, "evt-3"]]);
    expect(page2.nextSeq).toBe(3);

    const empty = await ledger.listUsageEvents({ afterSeq: page2.nextSeq, limit: 2 });
    expect(empty).toEqual({ events: [], nextSeq: 3 });

    const summary = await ledger.readOwnerUsageSummary("uid-a", NOW);
    expect(summary).toMatchObject({
      ownerUid: "uid-a",
      nowMs: NOW,
      window: { startMs: usageWindowStartMs(NOW), requestCount: 1, totalTokens: 1_000, costUsd: 0.5, chargeUsd: 0.75 },
      week: { startMs: weekWindowStartMs(NOW), requestCount: 1, totalTokens: 1_000, costUsd: 0.5, chargeUsd: 0.75 },
      lifetime: { requestCount: 2, totalTokens: 2_000, costUsd: 1, chargeUsd: 1.5 },
      balanceUsd: 19.25,
    });
    expect(summary.activeFundedBudgets.map((b) => b.ledgerKey)).toEqual(["fb-active"]);
  });
});

describe("postgres model broker usage ledger query wiring", () => {
  it("passes balance debit and funded budget parameters into the single atomic CTE query", async () => {
    const query = vi.fn(async () => ({ rows: [{ recorded: 1, existed: 0, funded_matched: 1 }] }));
    const ledger = createPostgresModelBrokerUsageLedger({ query } as unknown as Parameters<typeof createPostgresModelBrokerUsageLedger>[0], "public");

    const ok = await ledger.record(sampleEntry({
      balanceDebitOwnerUid: "uid-a",
      fundedBudget: { ledgerKey: "fb-1", ownerUid: "uid-a", binding: { k: 1 }, expiresAtMs: NOW + 1_000 },
    }));

    expect(ok).toBe(true);
    expect(query).toHaveBeenCalledTimes(1);
    const [sql, params] = query.mock.calls[0] as unknown as [string, unknown[]];
    expect(sql).toContain("model_broker_balances");
    expect(sql).toContain("model_broker_funded_budgets");
    expect(JSON.parse(params[8] as string)).toEqual({
      spendPeriods: [
        { period: "window", start_ms: usageWindowStartMs(NOW) },
        { period: "week", start_ms: weekWindowStartMs(NOW) },
      ],
      balanceOwner: "uid-a",
      funded: {
        ledgerKey: "fb-1",
        ownerUid: "uid-a",
        binding: { k: 1 },
        expiresAtMs: NOW + 1_000,
      },
    });
  });

  it("throws when funded budget binding did not match on a fresh event", async () => {
    const query = vi.fn(async () => ({ rows: [{ recorded: 0, existed: 0, funded_matched: 0 }] }));
    const ledger = createPostgresModelBrokerUsageLedger({ query } as unknown as Parameters<typeof createPostgresModelBrokerUsageLedger>[0], "public");

    await expect(ledger.record(sampleEntry({
      fundedBudget: { ledgerKey: "fb-1", ownerUid: "uid-a", binding: { k: 1 }, expiresAtMs: NOW + 1_000 },
    }))).rejects.toThrow(/funded budget ledger missing/);
  });

  it("throws FundedBudgetConflictError when upsertFundedBudget returns no row", async () => {
    const query = vi.fn(async () => ({ rows: [] }));
    const ledger = createPostgresModelBrokerUsageLedger({ query } as unknown as Parameters<typeof createPostgresModelBrokerUsageLedger>[0], "public");

    await expect(ledger.upsertFundedBudget({
      ledgerKey: "fb-1",
      ownerUid: "uid-a",
      binding: { k: 1 },
      expiresAtMs: NOW + 1_000,
      nowMs: NOW,
    })).rejects.toThrow(FundedBudgetConflictError);
  });

  it("parses cursor rows with numeric seq and computes nextSeq", async () => {
    const query = vi.fn(async () => ({
      rows: [
        { seq: "41", event_id: "e-41", owner_key: "uid-a", created_at: "100", expires_at: "200", event: { a: 1 } },
        { seq: "42", event_id: "e-42", owner_key: "uid-a", created_at: "101", expires_at: "201", event: { a: 2 } },
      ],
    }));
    const ledger = createPostgresModelBrokerUsageLedger({ query } as unknown as Parameters<typeof createPostgresModelBrokerUsageLedger>[0], "public");

    const result = await ledger.listUsageEvents({ afterSeq: 40, limit: 10 });
    expect(result).toEqual({
      events: [
        { seq: 41, eventId: "e-41", ownerKey: "uid-a", createdAt: 100, expiresAt: 200, event: { a: 1 } },
        { seq: 42, eventId: "e-42", ownerKey: "uid-a", createdAt: 101, expiresAt: 201, event: { a: 2 } },
      ],
      nextSeq: 42,
    });
  });
});
