import {
  fundedBudgetStanding,
  type FundedBudget,
  type FundedBudgetInterruption,
  type FundedBudgetLedger,
} from "./budget.js";
import type { OwnerModelBrokerGrant } from "./limits.js";
import type { ModelBrokerProvider, ModelBrokerTokenPurpose } from "./tokens.js";
import {
  estimateModelBrokerCost,
  windowOwnerKey,
  type AnthropicCacheWriteTtl,
  type BalanceLedgerRef,
  type ModelBrokerUsageStore,
} from "./usage.js";
import { readPlatformSpendState } from "./usage-allowance.js";

export interface GateDecisionAllowed {
  allowed: true;
  degrade: boolean;
  degradeReason: string | null;
  houseModelDial: boolean;
  decision: string | null;
  windowCostUsd: number | null;
  weekCostUsd: number | null;
  balanceUsd: number | null;
  budgetFunded: boolean;
  budgetChargeUsd: number | null;
}

export interface GateDecisionDenied {
  allowed: false;
  status: 402 | 429 | 503;
  error: string;
  retryAfterSeconds?: number;
  budgetInterruption?: FundedBudgetInterruption;
  budgetChargeUsd?: number;
}

export type GateDecision = GateDecisionAllowed | GateDecisionDenied;

export type DegradeOutcome =
  | { kind: "denied"; decision: GateDecision }
  | {
      kind: "state";
      degrade: boolean;
      degradeReason: GateDecisionAllowed["degradeReason"];
      houseModelDial?: boolean;
      decision?: string;
      windowCostUsd: number | null;
      weekCostUsd: number | null;
      balanceUsd: number | null;
      budgetFunded?: boolean;
      budgetChargeUsd?: number | null;
    };

export interface RailGateContext {
  grant: OwnerModelBrokerGrant;
  gatewayId: string;
  ownerUid: string | null;
  usageStore?: ModelBrokerUsageStore;
  now: () => number;
}

export interface SpendBudgets {
  spendWindowUsd: number | null;
  spendWeekUsd: number | null;
}

const DEFAULT_RESERVED_OUTPUT_TOKENS = 1_024;
const MAX_RESERVED_OUTPUT_TOKENS = 65_536;
const CHARS_PER_TOKEN_ESTIMATE = 4;
const FALLBACK_RESERVATION_USD = 0.01;

export interface EstimateRequestReservationInput {
  provider: ModelBrokerProvider;
  model: string | null;
  bodyBytes: number;
  maxOutputTokens?: number | null;
  cacheWriteTtl?: AnthropicCacheWriteTtl;
  purpose?: ModelBrokerTokenPurpose;
}

export function estimateRequestReservationUsd(
  input: EstimateRequestReservationInput,
): number {
  const inputTokens = input.bodyBytes > 0
    ? Math.max(1, Math.ceil(input.bodyBytes / CHARS_PER_TOKEN_ESTIMATE))
    : 1;
  let outputTokens = 0;
  if (input.purpose !== "embeddings") {
    const hasMaxOutput =
      typeof input.maxOutputTokens === "number" &&
      Number.isFinite(input.maxOutputTokens) &&
      input.maxOutputTokens > 0;
    outputTokens = hasMaxOutput
      ? Math.min(Math.ceil(input.maxOutputTokens!), MAX_RESERVED_OUTPUT_TOKENS)
      : DEFAULT_RESERVED_OUTPUT_TOKENS;
  }
  const model = input.model?.trim() || "unknown";
  try {
    const cost = estimateModelBrokerCost(
      input.provider,
      model,
      {
        inputTokens,
        outputTokens,
        cacheCreationInputTokens: 0,
        cacheReadInputTokens: 0,
      },
      input.cacheWriteTtl ?? "5m",
    );
    return Number.isFinite(cost.total) && cost.total > 0 ? cost.total : FALLBACK_RESERVATION_USD;
  } catch {
    return FALLBACK_RESERVATION_USD;
  }
}

function balanceHoldKey(ref: BalanceLedgerRef): string {
  return `${ref.collection}/${ref.ownerUid}`;
}

export interface InFlightSpendReservation {
  readonly ownerKey: string;
  readonly amountUsd: number;
  readonly fundedBudgetLedgerKey: string | null;
  readonly balanceKey: string | null;
  release(): void;
}

export interface ReserveInFlightSpendInput {
  ownerKey: string;
  amountUsd: number;
  fundedBudgetLedgerKey?: string | null;
  balanceDebit?: BalanceLedgerRef | null;
}

export class InFlightSpendReservationTracker {
  private readonly ownerHolds = new Map<string, number>();
  private readonly fundedHolds = new Map<string, number>();
  private readonly balanceHolds = new Map<string, number>();
  private readonly ownerChains = new Map<string, Promise<void>>();

  async runSerialized<T>(ownerKey: string, task: () => Promise<T>): Promise<T> {
    const previous = this.ownerChains.get(ownerKey) ?? Promise.resolve();
    let releaseTurn!: () => void;
    const current = new Promise<void>((resolve) => {
      releaseTurn = resolve;
    });
    const tail = previous.then(() => current);
    this.ownerChains.set(ownerKey, tail);
    await previous;
    try {
      return await task();
    } finally {
      releaseTurn();
      if (this.ownerChains.get(ownerKey) === tail) {
        this.ownerChains.delete(ownerKey);
      }
    }
  }

  reservedSpendUsd(ownerKey: string): number {
    return this.ownerHolds.get(ownerKey) ?? 0;
  }

  reservedFundedBudgetUsd(ledgerKey: string): number {
    return this.fundedHolds.get(ledgerKey) ?? 0;
  }

  reservedBalanceUsd(ref: BalanceLedgerRef): number {
    return this.balanceHolds.get(balanceHoldKey(ref)) ?? 0;
  }

  reserve(input: ReserveInFlightSpendInput): InFlightSpendReservation {
    const amountUsd = Number.isFinite(input.amountUsd) && input.amountUsd > 0 ? input.amountUsd : 0;
    const fundedBudgetLedgerKey = input.fundedBudgetLedgerKey ?? null;
    const balanceKey = input.balanceDebit ? balanceHoldKey(input.balanceDebit) : null;
    if (amountUsd > 0) {
      if (balanceKey) {
        this.balanceHolds.set(balanceKey, (this.balanceHolds.get(balanceKey) ?? 0) + amountUsd);
      } else if (fundedBudgetLedgerKey) {
        this.fundedHolds.set(
          fundedBudgetLedgerKey,
          (this.fundedHolds.get(fundedBudgetLedgerKey) ?? 0) + amountUsd,
        );
      } else {
        this.ownerHolds.set(
          input.ownerKey,
          (this.ownerHolds.get(input.ownerKey) ?? 0) + amountUsd,
        );
      }
    }
    let released = false;
    return {
      ownerKey: input.ownerKey,
      amountUsd,
      fundedBudgetLedgerKey,
      balanceKey,
      release: () => {
        if (released || amountUsd <= 0) return;
        released = true;
        if (balanceKey) {
          this.decrement(this.balanceHolds, balanceKey, amountUsd);
        } else if (fundedBudgetLedgerKey) {
          this.decrement(this.fundedHolds, fundedBudgetLedgerKey, amountUsd);
        } else {
          this.decrement(this.ownerHolds, input.ownerKey, amountUsd);
        }
      },
    };
  }

  wrapUsageStore(
    usageStore: ModelBrokerUsageStore | undefined,
    projectedChargeUsd = 0,
  ): ModelBrokerUsageStore | undefined {
    if (!usageStore) return undefined;
    const projected =
      Number.isFinite(projectedChargeUsd) && projectedChargeUsd > 0 ? projectedChargeUsd : 0;
    return {
      recordUsage: (input) => usageStore.recordUsage(input),
      ...(usageStore.reserveRateWindow
        ? { reserveRateWindow: (input) => usageStore.reserveRateWindow!(input) }
        : {}),
      ...(usageStore.readBalance
        ? {
            readBalance: async (ref) => {
              const balance = await usageStore.readBalance!(ref);
              const held = this.reservedBalanceUsd(ref);
              if (held <= 0) return balance;
              return Math.max(0, balance - (held + projected));
            },
          }
        : {}),
      ...(usageStore.readWindowUsage
        ? {
            readWindowUsage: async (input) => {
              const snapshot = await usageStore.readWindowUsage!(input);
              const held = this.reservedSpendUsd(windowOwnerKey(input));
              if (held <= 0) return snapshot;
              const delta = held + projected;
              return {
                ...snapshot,
                costUsd: snapshot.costUsd + delta,
                chargeUsd: snapshot.chargeUsd + delta,
              };
            },
          }
        : {}),
      ...(usageStore.readWeekUsage
        ? {
            readWeekUsage: async (input) => {
              const snapshot = await usageStore.readWeekUsage!(input);
              const held = this.reservedSpendUsd(windowOwnerKey(input));
              if (held <= 0) return snapshot;
              const delta = held + projected;
              return {
                ...snapshot,
                costUsd: snapshot.costUsd + delta,
                chargeUsd: snapshot.chargeUsd + delta,
              };
            },
          }
        : {}),
      ...(usageStore.readFundedBudgetLedger
        ? {
            readFundedBudgetLedger: async (ref) => {
              const ledger = await usageStore.readFundedBudgetLedger!(ref);
              if (!ledger) return null;
              const held = this.reservedFundedBudgetUsd(ref.ledgerKey);
              if (held <= 0) return ledger;
              return {
                ...ledger,
                chargeUsd: ledger.chargeUsd + held + projected,
              };
            },
          }
        : {}),
    };
  }

  private decrement(map: Map<string, number>, key: string, amountUsd: number): void {
    const next = (map.get(key) ?? 0) - amountUsd;
    if (next <= 1e-12) {
      map.delete(key);
    } else {
      map.set(key, next);
    }
  }
}

export function fundedBudgetProjectedDenial(
  budget: FundedBudget,
  ledger: FundedBudgetLedger,
  projectedChargeUsd: number,
  nowMs: number,
): GateDecisionDenied | null {
  const currentStanding = fundedBudgetStanding(budget, ledger, nowMs);
  if (currentStanding.state !== "funded") {
    return {
      allowed: false,
      status: 402,
      error:
        currentStanding.state === "awaiting_increase"
          ? "funded model budget cap reached until next scheduled increase"
          : "funded model budget exhausted",
      budgetInterruption: currentStanding.state,
      budgetChargeUsd: ledger.chargeUsd,
    };
  }
  const additional = Number.isFinite(projectedChargeUsd) && projectedChargeUsd > 0 ? projectedChargeUsd : 0;
  if (additional <= 0) return null;
  const projectedTotal = ledger.chargeUsd + additional;
  const effectiveCap = Math.min(budget.capUsd, budget.hardCapUsd);
  if (projectedTotal <= effectiveCap) return null;
  const interruption: FundedBudgetInterruption =
    budget.nextCapIncreaseAtMs !== null && projectedTotal <= budget.hardCapUsd
      ? "awaiting_increase"
      : "exhausted";
  return {
    allowed: false,
    status: 402,
    error:
      interruption === "awaiting_increase"
        ? "funded model budget cap reached until next scheduled increase"
        : "funded model budget exhausted",
    budgetInterruption: interruption,
    budgetChargeUsd: ledger.chargeUsd,
  };
}

function exceedsProjectedLimit(
  spentUsd: number | null,
  limitUsd: number | null,
  projectedChargeUsd: number,
): boolean {
  if (spentUsd === null || limitUsd === null || projectedChargeUsd <= 0) return false;
  return spentUsd + projectedChargeUsd > limitUsd;
}

export async function spendWindowGate(
  ctx: RailGateContext,
  spendWindowUsd: number | null,
  spendWeekUsd: number | null,
  projectedChargeUsd = 0,
): Promise<
  { degrade: boolean; windowCostUsd: number | null; weekCostUsd: number | null } | GateDecisionDenied
> {
  const state = await readPlatformSpendState({
    usageStore: ctx.usageStore,
    gatewayId: ctx.gatewayId,
    ownerUid: ctx.ownerUid,
    now: ctx.now(),
    spendWindowUsd,
    spendWeekUsd,
  });
  if (!state.available) {
    return { allowed: false, status: 503, error: "model broker spend gate unavailable" };
  }
  const projectedExhausted =
    exceedsProjectedLimit(state.windowChargeUsd, spendWindowUsd, projectedChargeUsd) ||
    exceedsProjectedLimit(state.weekChargeUsd, spendWeekUsd, projectedChargeUsd);
  return {
    degrade: state.exhausted || projectedExhausted,
    windowCostUsd: state.windowChargeUsd,
    weekCostUsd: state.weekChargeUsd,
  };
}
