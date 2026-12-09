import { fundedBudgetStanding, } from "./budget.js";
import { estimateModelBrokerCost, windowOwnerKey, } from "./usage.js";
import { readPlatformSpendState } from "./usage-allowance.js";
const DEFAULT_RESERVED_OUTPUT_TOKENS = 1_024;
const MAX_RESERVED_OUTPUT_TOKENS = 65_536;
const CHARS_PER_TOKEN_ESTIMATE = 4;
const FALLBACK_RESERVATION_USD = 0.01;
export function estimateRequestReservationUsd(input) {
    const inputTokens = input.bodyBytes > 0
        ? Math.max(1, Math.ceil(input.bodyBytes / CHARS_PER_TOKEN_ESTIMATE))
        : 1;
    let outputTokens = 0;
    if (input.purpose !== "embeddings") {
        const hasMaxOutput = typeof input.maxOutputTokens === "number" &&
            Number.isFinite(input.maxOutputTokens) &&
            input.maxOutputTokens > 0;
        outputTokens = hasMaxOutput
            ? Math.min(Math.ceil(input.maxOutputTokens), MAX_RESERVED_OUTPUT_TOKENS)
            : DEFAULT_RESERVED_OUTPUT_TOKENS;
    }
    const model = input.model?.trim() || "unknown";
    try {
        const cost = estimateModelBrokerCost(input.provider, model, {
            inputTokens,
            outputTokens,
            cacheCreationInputTokens: 0,
            cacheReadInputTokens: 0,
        }, input.cacheWriteTtl ?? "5m");
        return Number.isFinite(cost.total) && cost.total > 0 ? cost.total : FALLBACK_RESERVATION_USD;
    }
    catch {
        return FALLBACK_RESERVATION_USD;
    }
}
function balanceHoldKey(ref) {
    return `${ref.collection}/${ref.ownerUid}`;
}
export class InFlightSpendReservationTracker {
    ownerHolds = new Map();
    fundedHolds = new Map();
    balanceHolds = new Map();
    ownerChains = new Map();
    async runSerialized(ownerKey, task) {
        const previous = this.ownerChains.get(ownerKey) ?? Promise.resolve();
        let releaseTurn;
        const current = new Promise((resolve) => {
            releaseTurn = resolve;
        });
        const tail = previous.then(() => current);
        this.ownerChains.set(ownerKey, tail);
        await previous;
        try {
            return await task();
        }
        finally {
            releaseTurn();
            if (this.ownerChains.get(ownerKey) === tail) {
                this.ownerChains.delete(ownerKey);
            }
        }
    }
    reservedSpendUsd(ownerKey) {
        return this.ownerHolds.get(ownerKey) ?? 0;
    }
    reservedFundedBudgetUsd(ledgerKey) {
        return this.fundedHolds.get(ledgerKey) ?? 0;
    }
    reservedBalanceUsd(ref) {
        return this.balanceHolds.get(balanceHoldKey(ref)) ?? 0;
    }
    reserve(input) {
        const amountUsd = Number.isFinite(input.amountUsd) && input.amountUsd > 0 ? input.amountUsd : 0;
        const fundedBudgetLedgerKey = input.fundedBudgetLedgerKey ?? null;
        const balanceKey = input.balanceDebit ? balanceHoldKey(input.balanceDebit) : null;
        if (amountUsd > 0) {
            if (balanceKey) {
                this.balanceHolds.set(balanceKey, (this.balanceHolds.get(balanceKey) ?? 0) + amountUsd);
            }
            else if (fundedBudgetLedgerKey) {
                this.fundedHolds.set(fundedBudgetLedgerKey, (this.fundedHolds.get(fundedBudgetLedgerKey) ?? 0) + amountUsd);
            }
            else {
                this.ownerHolds.set(input.ownerKey, (this.ownerHolds.get(input.ownerKey) ?? 0) + amountUsd);
            }
        }
        let released = false;
        return {
            ownerKey: input.ownerKey,
            amountUsd,
            fundedBudgetLedgerKey,
            balanceKey,
            release: () => {
                if (released || amountUsd <= 0)
                    return;
                released = true;
                if (balanceKey) {
                    this.decrement(this.balanceHolds, balanceKey, amountUsd);
                }
                else if (fundedBudgetLedgerKey) {
                    this.decrement(this.fundedHolds, fundedBudgetLedgerKey, amountUsd);
                }
                else {
                    this.decrement(this.ownerHolds, input.ownerKey, amountUsd);
                }
            },
        };
    }
    wrapUsageStore(usageStore, projectedChargeUsd = 0) {
        if (!usageStore)
            return undefined;
        const projected = Number.isFinite(projectedChargeUsd) && projectedChargeUsd > 0 ? projectedChargeUsd : 0;
        return {
            recordUsage: (input) => usageStore.recordUsage(input),
            ...(usageStore.reserveRateWindow
                ? { reserveRateWindow: (input) => usageStore.reserveRateWindow(input) }
                : {}),
            ...(usageStore.readBalance
                ? {
                    readBalance: async (ref) => {
                        const balance = await usageStore.readBalance(ref);
                        const held = this.reservedBalanceUsd(ref);
                        if (held <= 0)
                            return balance;
                        return Math.max(0, balance - (held + projected));
                    },
                }
                : {}),
            ...(usageStore.readWindowUsage
                ? {
                    readWindowUsage: async (input) => {
                        const snapshot = await usageStore.readWindowUsage(input);
                        const held = this.reservedSpendUsd(windowOwnerKey(input));
                        if (held <= 0)
                            return snapshot;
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
                        const snapshot = await usageStore.readWeekUsage(input);
                        const held = this.reservedSpendUsd(windowOwnerKey(input));
                        if (held <= 0)
                            return snapshot;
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
                        const ledger = await usageStore.readFundedBudgetLedger(ref);
                        if (!ledger)
                            return null;
                        const held = this.reservedFundedBudgetUsd(ref.ledgerKey);
                        if (held <= 0)
                            return ledger;
                        return {
                            ...ledger,
                            chargeUsd: ledger.chargeUsd + held + projected,
                        };
                    },
                }
                : {}),
        };
    }
    decrement(map, key, amountUsd) {
        const next = (map.get(key) ?? 0) - amountUsd;
        if (next <= 1e-12) {
            map.delete(key);
        }
        else {
            map.set(key, next);
        }
    }
}
export function fundedBudgetProjectedDenial(budget, ledger, projectedChargeUsd, nowMs) {
    const currentStanding = fundedBudgetStanding(budget, ledger, nowMs);
    if (currentStanding.state !== "funded") {
        return {
            allowed: false,
            status: 402,
            error: currentStanding.state === "awaiting_increase"
                ? "funded model budget cap reached until next scheduled increase"
                : "funded model budget exhausted",
            budgetInterruption: currentStanding.state,
            budgetChargeUsd: ledger.chargeUsd,
        };
    }
    const additional = Number.isFinite(projectedChargeUsd) && projectedChargeUsd > 0 ? projectedChargeUsd : 0;
    if (additional <= 0)
        return null;
    const projectedTotal = ledger.chargeUsd + additional;
    const effectiveCap = Math.min(budget.capUsd, budget.hardCapUsd);
    if (projectedTotal <= effectiveCap)
        return null;
    const interruption = budget.nextCapIncreaseAtMs !== null && projectedTotal <= budget.hardCapUsd
        ? "awaiting_increase"
        : "exhausted";
    return {
        allowed: false,
        status: 402,
        error: interruption === "awaiting_increase"
            ? "funded model budget cap reached until next scheduled increase"
            : "funded model budget exhausted",
        budgetInterruption: interruption,
        budgetChargeUsd: ledger.chargeUsd,
    };
}
function exceedsProjectedLimit(spentUsd, limitUsd, projectedChargeUsd) {
    if (spentUsd === null || limitUsd === null || projectedChargeUsd <= 0)
        return false;
    return spentUsd + projectedChargeUsd > limitUsd;
}
export async function spendWindowGate(ctx, spendWindowUsd, spendWeekUsd, projectedChargeUsd = 0) {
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
    const projectedExhausted = exceedsProjectedLimit(state.windowChargeUsd, spendWindowUsd, projectedChargeUsd) ||
        exceedsProjectedLimit(state.weekChargeUsd, spendWeekUsd, projectedChargeUsd);
    return {
        degrade: state.exhausted || projectedExhausted,
        windowCostUsd: state.windowChargeUsd,
        weekCostUsd: state.weekChargeUsd,
    };
}
