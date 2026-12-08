import {
  exhaustedSpendBudget,
  MODEL_BROKER_USAGE_WINDOW_MS,
  MODEL_BROKER_WEEK_WINDOW_MS,
  usageWindowStartMs,
  weekWindowStartMs,
  type ModelAccess,
  type SpendThrottleState,
} from "@octogee/shared/types/model-broker-usage";

import {
  fundedBudgetStanding,
  type FundedBudget,
  type FundedBudgetInterruption,
  type FundedBudgetInterruptionHandler,
  type FundedBudgetLedger,
} from "./budget.js";
import {
  spendWindowGate,
  type DegradeOutcome,
  type GateDecisionAllowed,
  type RailGateContext,
  type SpendBudgets,
} from "./gate.js";
import type { OwnerModelBrokerGrant } from "./limits.js";
import {
  requirePriceMultiplier,
  type BalanceLedgerRef,
  type ModelBrokerUsageStore,
} from "./usage.js";
import { meterExhausted, readPlatformSpendState } from "./usage-allowance.js";
import { WebResearchError } from "./web-research-error.js";

export interface OwnerRailProfile {
  rail: string;
  spendWindowUsd: number;
  spendWeekUsd: number;
  windowBudgets: boolean;
  freeTier: boolean;
  houseFallback: boolean;
  fundedBudget: FundedBudget | null;
}

export interface RailAllowanceInput {
  usageStore: ModelBrokerUsageStore;
  grant: OwnerModelBrokerGrant;
  gatewayId: string;
  ownerUid: string;
  now: number;
  onBudgetInterruption?: FundedBudgetInterruptionHandler;
  onError?: (error: unknown) => void;
}

export interface RailCharge {
  priceMultiplier: number;
  balanceDebit: BalanceLedgerRef | null;
}

export const CHARGE_AT_COST: RailCharge = Object.freeze({ priceMultiplier: 1, balanceDebit: null });

export interface RailAllowanceResult {
  countsTowardSpendWindow: boolean;
  charge: RailCharge;
  fundedBudget?: FundedBudget;
}

export interface RailMeterInput {
  grant: OwnerModelBrokerGrant;
  gate: GateDecisionAllowed;
  ownerUid: string | null;
}

export interface RailMeter {
  countsTowardSpendWindow: boolean;
  charge: RailCharge;
}

export interface RailSpendObservation {
  modelAccess: ModelAccess;
  windowCostUsd: number;
  windowBudgetUsd: number;
  weekCostUsd: number;
  weekBudgetUsd: number;
  onOwnerCredential: boolean;
  houseFallback: boolean;
  balanceUsd: number;
  fundedBudget: FundedBudget | null;
  fundedLedger: FundedBudgetLedger | null;
  now: number;
}

export interface RailSpendThrottle extends SpendThrottleState {
  balanceVisible: boolean;
}

export interface ModelBrokerRail {
  readonly id: string;
  requiresGate(grant: OwnerModelBrokerGrant, ownerUid: string | null): boolean;
  gate(ctx: RailGateContext, budgets: SpendBudgets): Promise<DegradeOutcome | null>;
  budgetExhausted(ctx: RailGateContext): Promise<DegradeOutcome>;
  meter(input: RailMeterInput): RailMeter;
  allowance(input: RailAllowanceInput): Promise<RailAllowanceResult>;
  throttle(observation: RailSpendObservation): RailSpendThrottle;
  logFields(grant: OwnerModelBrokerGrant, served: GateDecisionAllowed | null): Record<string, unknown>;
}

export interface ModelBrokerRailRegistry {
  readonly defaultRailId: string;
  readonly railIds: readonly string[];
  rail(id: string): ModelBrokerRail;
  resolveOwnerProfile(ownerData: Record<string, unknown>, ownerUid: string, now: number): OwnerRailProfile | null;
  budgetInspection(budget: FundedBudget | null, ledger: FundedBudgetLedger | null): Record<string, unknown>;
  balanceLedger(ownerUid: string): BalanceLedgerRef | null;
}

export class UnknownModelBrokerRailError extends Error {
  constructor(public readonly railId: string) {
    super(`model broker rail is not registered: ${JSON.stringify(railId)}`);
    this.name = "UnknownModelBrokerRailError";
  }
}

export function createModelBrokerRailRegistry(input: {
  rails: readonly ModelBrokerRail[];
  defaultRailId: string;
  resolveOwnerProfile?: ModelBrokerRailRegistry["resolveOwnerProfile"];
  budgetInspection?: ModelBrokerRailRegistry["budgetInspection"];
  balanceLedger?: ModelBrokerRailRegistry["balanceLedger"];
}): ModelBrokerRailRegistry {
  const byId = new Map(input.rails.map((rail) => [rail.id, rail] as const));
  if (byId.size !== input.rails.length) throw new Error("model broker rail ids must be unique");
  if (!byId.has(input.defaultRailId)) {
    throw new Error(`default model broker rail is not registered: ${JSON.stringify(input.defaultRailId)}`);
  }
  return {
    defaultRailId: input.defaultRailId,
    railIds: input.rails.map((rail) => rail.id),
    rail(id) {
      const rail = byId.get(id);
      if (!rail) throw new UnknownModelBrokerRailError(id);
      return rail;
    },
    resolveOwnerProfile: input.resolveOwnerProfile ?? (() => null),
    budgetInspection: input.budgetInspection ?? (() => ({})),
    balanceLedger: input.balanceLedger ?? (() => null),
  };
}

export async function requireSpendWindowAllowance(
  input: RailAllowanceInput,
  onExhaustedWithoutHouse: () => Promise<RailAllowanceResult>,
): Promise<RailAllowanceResult> {
  const state = await readPlatformSpendState({
    usageStore: input.usageStore,
    gatewayId: input.gatewayId,
    ownerUid: input.ownerUid,
    now: input.now,
    spendWindowUsd: input.grant.limits.spendWindowUsd,
    spendWeekUsd: input.grant.limits.spendWeekUsd,
  });
  if (!state.available) {
    throw new WebResearchError("billing_unavailable", 503, "Platform allowance gate unavailable");
  }
  if (state.exhausted) {
    if (input.grant.policy.houseFallback === false) return onExhaustedWithoutHouse();
    throw new WebResearchError("allowance_exhausted", 429, "Platform allowance exhausted");
  }
  return { countsTowardSpendWindow: true, charge: CHARGE_AT_COST };
}

export const OPERATOR_RAIL_ID = "operator";
export const SPEND_WINDOW_RAIL_ID = "spend_window";
export const PREPAID_BALANCE_RAIL_ID = "prepaid_balance";
export const FUNDED_BUDGET_RAIL_ID = "funded_budget";

export const PLATFORM_BALANCE_LEDGER_COLLECTION = "model_broker_balances";

const HOUSE_ONLY_DEGRADE_REASON = "house_only";
const UNTHROTTLED: RailSpendThrottle = { degraded: false, blocked: false, reason: null, balanceVisible: false };

const PRODUCT_POLICY_REFUSED: DegradeOutcome = {
  kind: "denied",
  decision: { allowed: false, status: 503, error: "free-tier policy needs a product model broker rail" },
};

const BALANCE_GATE_UNAVAILABLE: DegradeOutcome = {
  kind: "denied",
  decision: { allowed: false, status: 503, error: "model broker balance gate unavailable" },
};

export function platformBalanceLedger(ownerUid: string): BalanceLedgerRef {
  return { collection: PLATFORM_BALANCE_LEDGER_COLLECTION, ownerUid };
}

function balanceReader(usageStore: ModelBrokerUsageStore | undefined) {
  const readBalance = usageStore?.readBalance?.bind(usageStore);
  return readBalance ? (ownerUid: string) => readBalance(platformBalanceLedger(ownerUid)) : null;
}

function grantPriceMultiplier(grant: OwnerModelBrokerGrant): number {
  return grant.priceMultiplier === undefined ? 1 : requirePriceMultiplier(grant.priceMultiplier);
}

function grantWebPriceMultiplier(grant: OwnerModelBrokerGrant): number {
  if (grant.webPriceMultiplier !== undefined && grant.webPriceMultiplier !== null) {
    return requirePriceMultiplier(grant.webPriceMultiplier);
  }
  return grantPriceMultiplier(grant);
}

function servedOnHouseOnly(gate: GateDecisionAllowed): boolean {
  return gate.degrade && gate.degradeReason === HOUSE_ONLY_DEGRADE_REASON;
}

function usesBalance(gate: GateDecisionAllowed): boolean {
  return gate.balanceUsd !== null;
}

function deniedNoBalancePath(): DegradeOutcome {
  return {
    kind: "denied",
    decision: {
      allowed: false,
      status: 402,
      error: "no active model allowance or prepaid balance available",
    },
  };
}

async function houseOnlyGateOutcome(ctx: RailGateContext, budgets: SpendBudgets): Promise<DegradeOutcome> {
  const { spendWindowUsd, spendWeekUsd } = budgets;
  if (spendWindowUsd === null && spendWeekUsd === null) {
    return {
      kind: "state",
      degrade: true,
      degradeReason: HOUSE_ONLY_DEGRADE_REASON,
      houseModelDial: true,
      windowCostUsd: null,
      weekCostUsd: null,
      balanceUsd: null,
    };
  }
  const spend = await spendWindowGate(ctx, spendWindowUsd, spendWeekUsd);
  if ("allowed" in spend) return { kind: "denied", decision: spend };
  if (spend.degrade) {
    const now = ctx.now();
    const refillAtMs = meterExhausted(spend.weekCostUsd, spendWeekUsd)
      ? weekWindowStartMs(now) + MODEL_BROKER_WEEK_WINDOW_MS
      : usageWindowStartMs(now) + MODEL_BROKER_USAGE_WINDOW_MS;
    return {
      kind: "denied",
      decision: {
        allowed: false,
        status: 429,
        error: "house-model spend allowance exhausted — resumes at the next refill",
        retryAfterSeconds: Math.max(1, Math.ceil((refillAtMs - now) / 1000)),
      },
    };
  }
  return {
    kind: "state",
    degrade: true,
    degradeReason: HOUSE_ONLY_DEGRADE_REASON,
    houseModelDial: true,
    windowCostUsd: spend.windowCostUsd,
    weekCostUsd: spend.weekCostUsd,
    balanceUsd: null,
  };
}

async function balanceFallbackOutcome(ctx: RailGateContext): Promise<DegradeOutcome> {
  if (!ctx.ownerUid) return deniedNoBalancePath();
  const readBalance = balanceReader(ctx.usageStore);
  if (!readBalance) return BALANCE_GATE_UNAVAILABLE;
  const balanceUsd = await readBalance(ctx.ownerUid);
  if (balanceUsd <= 0) return deniedNoBalancePath();
  return {
    kind: "state",
    degrade: false,
    degradeReason: null,
    windowCostUsd: null,
    weekCostUsd: null,
    balanceUsd,
  };
}

async function prepaidBalanceGateOutcome(ctx: RailGateContext, budgets: SpendBudgets): Promise<DegradeOutcome> {
  if (ctx.grant.policy.freeTier) return houseOnlyGateOutcome(ctx, budgets);
  if (!ctx.ownerUid) return deniedNoBalancePath();
  const readBalance = balanceReader(ctx.usageStore);
  if (!readBalance) return BALANCE_GATE_UNAVAILABLE;
  const balanceUsd = await readBalance(ctx.ownerUid);
  if (balanceUsd <= 0) {
    return ctx.grant.policy.houseFallback === false
      ? deniedNoBalancePath()
      : houseOnlyGateOutcome(ctx, budgets);
  }
  return {
    kind: "state",
    degrade: false,
    degradeReason: null,
    windowCostUsd: null,
    weekCostUsd: null,
    balanceUsd,
  };
}

async function fundedBudgetGateOutcome(ctx: RailGateContext): Promise<DegradeOutcome> {
  const budget = ctx.grant.fundedBudget;
  if (!budget || !ctx.usageStore?.readFundedBudgetLedger) {
    return {
      kind: "denied",
      decision: { allowed: false, status: 503, error: "funded budget gate unavailable" },
    };
  }
  const ledger = await ctx.usageStore.readFundedBudgetLedger(budget);
  if (!ledger) {
    throw new Error("funded budget ledger missing or does not match its binding");
  }
  const standing = fundedBudgetStanding(budget, ledger, ctx.now());
  if (standing.state === "funded") {
    return {
      kind: "state",
      degrade: false,
      degradeReason: null,
      windowCostUsd: null,
      weekCostUsd: null,
      balanceUsd: null,
      budgetFunded: true,
      budgetChargeUsd: ledger.chargeUsd,
    };
  }
  const readBalance = balanceReader(ctx.usageStore);
  if (ctx.ownerUid && readBalance) {
    const balanceUsd = await readBalance(ctx.ownerUid);
    if (balanceUsd > 0) {
      return {
        kind: "state",
        degrade: false,
        degradeReason: null,
        decision: "balance",
        windowCostUsd: null,
        weekCostUsd: null,
        balanceUsd,
        budgetFunded: false,
        budgetChargeUsd: ledger.chargeUsd,
      };
    }
  }
  const waiting = standing.state === "awaiting_increase";
  return {
    kind: "denied",
    decision: {
      allowed: false,
      status: 402,
      error: waiting
        ? "funded budget cap reached — unlocks again soon, or add prepaid balance to continue"
        : "funded budget exhausted — add prepaid balance to continue",
      ...(waiting
        ? { retryAfterSeconds: Math.max(1, Math.ceil((standing.increaseAtMs - ctx.now()) / 1000)) }
        : {}),
      budgetInterruption: standing.state,
      budgetChargeUsd: ledger.chargeUsd,
    },
  };
}

function balanceMeter(input: RailMeterInput, usingBalance: boolean): RailMeter {
  const { grant, gate, ownerUid } = input;
  const charge: RailCharge = usingBalance && !gate.degrade
    ? {
        priceMultiplier: grantPriceMultiplier(grant),
        balanceDebit: ownerUid ? platformBalanceLedger(ownerUid) : null,
      }
    : CHARGE_AT_COST;
  return {
    countsTowardSpendWindow: !usingBalance && (!gate.degrade || gate.degradeReason === HOUSE_ONLY_DEGRADE_REASON),
    charge,
  };
}

async function requirePrepaidBalanceAllowance(input: RailAllowanceInput): Promise<RailAllowanceResult> {
  const readBalance = balanceReader(input.usageStore);
  if (!readBalance) {
    throw new WebResearchError("billing_unavailable", 503, "Platform balance gate unavailable");
  }
  const balance = await readBalance(input.ownerUid);
  if (balance <= 0) {
    throw new WebResearchError("credits_exhausted", 402, "Prepaid balance exhausted");
  }
  return {
    countsTowardSpendWindow: false,
    charge: {
      priceMultiplier: grantWebPriceMultiplier(input.grant),
      balanceDebit: platformBalanceLedger(input.ownerUid),
    },
  };
}

async function reportBudgetInterruption(
  input: RailAllowanceInput,
  reason: FundedBudgetInterruption,
): Promise<void> {
  try {
    await input.onBudgetInterruption?.({ uid: input.ownerUid, reason });
  } catch (error) {
    input.onError?.(error);
  }
}

async function requireFundedBudgetAllowance(input: RailAllowanceInput): Promise<RailAllowanceResult> {
  const budget = input.grant.fundedBudget;
  if (!budget || !input.usageStore.readFundedBudgetLedger) {
    throw new WebResearchError("billing_unavailable", 503, "Funded budget gate unavailable");
  }
  const ledger = await input.usageStore.readFundedBudgetLedger(budget);
  if (!ledger) {
    throw new WebResearchError("billing_unavailable", 503, "Funded budget ledger unavailable");
  }
  const standing = fundedBudgetStanding(budget, ledger, input.now);
  if (standing.state === "funded") {
    return {
      countsTowardSpendWindow: false,
      charge: { priceMultiplier: grantWebPriceMultiplier(input.grant), balanceDebit: null },
      fundedBudget: budget,
    };
  }
  const readBalance = balanceReader(input.usageStore);
  if (readBalance && (await readBalance(input.ownerUid)) > 0) {
    return {
      countsTowardSpendWindow: false,
      charge: {
        priceMultiplier: grantWebPriceMultiplier(input.grant),
        balanceDebit: platformBalanceLedger(input.ownerUid),
      },
    };
  }
  await reportBudgetInterruption(input, standing.state);
  const message = standing.state === "awaiting_increase"
    ? "Funded budget capacity unlocks again soon"
    : "Funded budget allowance is complete";
  throw new WebResearchError("allowance_exhausted", 402, message);
}

function fundedBudgetLogFields(grant: OwnerModelBrokerGrant): Record<string, unknown> {
  const budget = grant.fundedBudget;
  if (!budget) return {};
  return {
    ...budget.logFields,
    capUsd: budget.capUsd,
    hardCapUsd: budget.hardCapUsd,
    nextCapIncreaseAtMs: budget.nextCapIncreaseAtMs,
  };
}

function commercialLogFields(
  grant: OwnerModelBrokerGrant,
  served: GateDecisionAllowed | null,
): Record<string, unknown> {
  const onHouseOnly = served !== null && servedOnHouseOnly(served);
  return {
    houseOnly: grant.policy.freeTier || onHouseOnly,
    ...fundedBudgetLogFields(grant),
  };
}

function fundedBudgetInspection(
  budget: FundedBudget | null,
  ledger: FundedBudgetLedger | null,
): Record<string, unknown> {
  if (!budget || !ledger) return { fundedBudget: null };
  const cap = Math.min(budget.capUsd, budget.hardCapUsd);
  return {
    fundedBudget: {
      currency: "USD",
      spent: ledger.chargeUsd,
      cap,
      hardCap: budget.hardCapUsd,
      remaining: Math.max(0, cap - ledger.chargeUsd),
      expiresAt: new Date(budget.expiresAtMs).toISOString(),
      nextCapIncreaseAt: budget.nextCapIncreaseAtMs === null ? null : new Date(budget.nextCapIncreaseAtMs).toISOString(),
    },
  };
}

function spendWindowThrottle(observation: RailSpendObservation): RailSpendThrottle {
  if (observation.onOwnerCredential) return UNTHROTTLED;
  const exhausted = exhaustedSpendBudget(observation);
  if (observation.modelAccess === "house_only") {
    if (exhausted) {
      return { degraded: false, blocked: true, reason: `${exhausted}_exhausted`, balanceVisible: false };
    }
    return { degraded: true, blocked: false, reason: HOUSE_ONLY_DEGRADE_REASON, balanceVisible: false };
  }
  if (!exhausted) return UNTHROTTLED;
  if (observation.houseFallback) {
    return { degraded: true, blocked: false, reason: `${exhausted}_exhausted`, balanceVisible: false };
  }
  if (observation.balanceUsd > 0) {
    return { degraded: false, blocked: false, reason: null, balanceVisible: true };
  }
  return { degraded: false, blocked: true, reason: `${exhausted}_exhausted`, balanceVisible: true };
}

function prepaidBalanceThrottle(observation: RailSpendObservation): RailSpendThrottle {
  if (observation.onOwnerCredential) {
    return { degraded: false, blocked: false, reason: null, balanceVisible: true };
  }
  if (observation.modelAccess !== "house_only" && observation.balanceUsd > 0) {
    return { degraded: false, blocked: false, reason: null, balanceVisible: true };
  }
  if (!observation.houseFallback) {
    return { degraded: false, blocked: true, reason: "balance_exhausted", balanceVisible: true };
  }
  const exhausted = exhaustedSpendBudget(observation);
  if (exhausted) {
    return { degraded: false, blocked: true, reason: `${exhausted}_exhausted`, balanceVisible: true };
  }
  return { degraded: true, blocked: false, reason: HOUSE_ONLY_DEGRADE_REASON, balanceVisible: true };
}

function fundedBudgetThrottle(observation: RailSpendObservation): RailSpendThrottle {
  const budget = observation.fundedBudget;
  if (!budget || observation.onOwnerCredential) return UNTHROTTLED;
  const ledger = observation.fundedLedger;
  if (!ledger) return { ...UNTHROTTLED, blocked: true, reason: "funded_budget_unavailable" };
  const standing = fundedBudgetStanding(budget, ledger, observation.now);
  if (standing.state === "funded") return UNTHROTTLED;
  if (observation.balanceUsd > 0) return { ...UNTHROTTLED, balanceVisible: true };
  return {
    ...UNTHROTTLED,
    blocked: true,
    reason: standing.state === "awaiting_increase" ? "funded_budget_waiting" : "funded_budget_exhausted",
  };
}

export const operatorRail: ModelBrokerRail = {
  id: OPERATOR_RAIL_ID,
  requiresGate: (grant) => grant.policy.freeTier,
  gate: async (ctx) => (ctx.grant.policy.freeTier ? PRODUCT_POLICY_REFUSED : null),
  budgetExhausted: async () => ({
    kind: "denied",
    decision: {
      allowed: false,
      status: 402,
      error: "model budget exhausted for this window and no house model is configured",
    },
  }),
  meter: ({ gate }) => ({ countsTowardSpendWindow: !gate.degrade, charge: CHARGE_AT_COST }),
  allowance: (input) =>
    requireSpendWindowAllowance(input, async () => {
      throw new WebResearchError("allowance_exhausted", 429, "Platform allowance exhausted");
    }),
  throttle: (observation) => {
    const exhausted = observation.onOwnerCredential ? null : exhaustedSpendBudget(observation);
    if (!exhausted) return { degraded: false, blocked: false, reason: null, balanceVisible: false };
    return {
      degraded: observation.houseFallback,
      blocked: !observation.houseFallback,
      reason: `${exhausted}_exhausted`,
      balanceVisible: false,
    };
  },
  logFields: () => ({}),
};

export const spendWindowRail: ModelBrokerRail = {
  id: SPEND_WINDOW_RAIL_ID,
  requiresGate: (grant) => grant.policy.freeTier,
  gate: (ctx, budgets) => (ctx.grant.policy.freeTier ? houseOnlyGateOutcome(ctx, budgets) : Promise.resolve(null)),
  budgetExhausted: balanceFallbackOutcome,
  meter: (input) => balanceMeter(input, usesBalance(input.gate)),
  allowance: async (input) => {
    const result = await requireSpendWindowAllowance(input, () => requirePrepaidBalanceAllowance(input));
    return {
      ...result,
      charge: {
        priceMultiplier: grantWebPriceMultiplier(input.grant),
        balanceDebit: result.charge.balanceDebit,
      },
    };
  },
  throttle: spendWindowThrottle,
  logFields: commercialLogFields,
};

export const prepaidBalanceRail: ModelBrokerRail = {
  id: PREPAID_BALANCE_RAIL_ID,
  requiresGate: (grant, ownerUid) => Boolean(ownerUid) || grant.policy.freeTier,
  gate: prepaidBalanceGateOutcome,
  budgetExhausted: balanceFallbackOutcome,
  meter: (input) =>
    balanceMeter(
      input,
      !servedOnHouseOnly(input.gate) && (Boolean(input.ownerUid) || usesBalance(input.gate)),
    ),
  allowance: requirePrepaidBalanceAllowance,
  throttle: prepaidBalanceThrottle,
  logFields: commercialLogFields,
};

export const fundedBudgetRail: ModelBrokerRail = {
  id: FUNDED_BUDGET_RAIL_ID,
  requiresGate: (grant, ownerUid) => Boolean(ownerUid) || grant.policy.freeTier,
  gate: fundedBudgetGateOutcome,
  budgetExhausted: balanceFallbackOutcome,
  meter: (input) => balanceMeter(input, usesBalance(input.gate)),
  allowance: requireFundedBudgetAllowance,
  throttle: fundedBudgetThrottle,
  logFields: commercialLogFields,
};

export function operatorRailRegistry(): ModelBrokerRailRegistry {
  return createModelBrokerRailRegistry({ rails: [operatorRail], defaultRailId: OPERATOR_RAIL_ID });
}

export function platformRailRegistry(): ModelBrokerRailRegistry {
  return createModelBrokerRailRegistry({
    rails: [operatorRail, spendWindowRail, prepaidBalanceRail, fundedBudgetRail],
    defaultRailId: OPERATOR_RAIL_ID,
    budgetInspection: fundedBudgetInspection,
    balanceLedger: platformBalanceLedger,
  });
}
