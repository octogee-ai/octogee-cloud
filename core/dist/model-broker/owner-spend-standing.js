import { MODEL_BROKER_USAGE_WINDOW_MS, MODEL_BROKER_WEEK_WINDOW_MS, spendWindowPercentUsed, usageWindowStartMs, weekWindowStartMs, } from "@octogee/shared/types/model-broker-usage";
import { resolveFundedBudgetCap } from "./budget.js";
import { PREPAID_BALANCE_RAIL_ID, SPEND_WINDOW_RAIL_ID } from "./rails.js";
export const SPEND_ATTENTION_PERCENT = 80;
const UNMETERED_USD = Number.MAX_SAFE_INTEGER;
function cents(value) {
    return Math.round(value * 100) / 100;
}
function reading(usedUsd, limitUsd, resetsAtMs) {
    return {
        usedUsd: cents(usedUsd),
        limitUsd: cents(limitUsd),
        percentUsed: spendWindowPercentUsed(usedUsd, limitUsd),
        resetsAt: new Date(resetsAtMs).toISOString(),
    };
}
function ownerSpendMeter(input) {
    const { profile } = input;
    if (input.onOwnerCredential)
        return { kind: "owner_credential" };
    const budget = profile?.fundedBudget ?? null;
    if (budget) {
        if (!input.fundedLedger)
            return { kind: "funded_budget_unavailable" };
        const availableUsd = Math.min(budget.capUsd, budget.hardCapUsd);
        return {
            kind: "funded_budget",
            usedUsd: cents(input.fundedLedger.chargeUsd),
            availableUsd: cents(availableUsd),
            hardCapUsd: cents(budget.hardCapUsd),
            percentUsed: spendWindowPercentUsed(input.fundedLedger.chargeUsd, availableUsd),
            nextIncreaseAt: budget.nextCapIncreaseAtMs === null ? null : new Date(budget.nextCapIncreaseAtMs).toISOString(),
            endsAt: new Date(budget.expiresAtMs).toISOString(),
        };
    }
    if (profile?.windowBudgets && profile.spendWeekUsd > 0) {
        return {
            kind: "spend_windows",
            week: reading(input.weekCostUsd, profile.spendWeekUsd, weekWindowStartMs(input.now) + MODEL_BROKER_WEEK_WINDOW_MS),
            window: reading(input.windowCostUsd, profile.spendWindowUsd, usageWindowStartMs(input.now) + MODEL_BROKER_USAGE_WINDOW_MS),
        };
    }
    if (profile?.freeTier && !profile.windowBudgets)
        return { kind: "unmetered" };
    if (input.balanceUsd !== null)
        return { kind: "balance", balanceUsd: cents(input.balanceUsd) };
    return { kind: "unmetered" };
}
function bindingPercent(meter) {
    if (meter.kind === "funded_budget")
        return meter.percentUsed;
    if (meter.kind === "spend_windows")
        return meter.week.percentUsed;
    return 0;
}
export function unavailableSpendStanding(rail, cause) {
    return {
        rail,
        meter: { kind: "unavailable", cause },
        balanceUsd: null,
        throttle: { degraded: false, blocked: false, reason: null },
        needsAttention: cause === "read_failed",
    };
}
function railThrottle(rails, rail, input) {
    const metered = input.profile?.windowBudgets ? input.profile : null;
    return rails.rail(rail).throttle({
        modelAccess: input.modelAccess,
        windowCostUsd: input.windowCostUsd,
        windowBudgetUsd: metered?.spendWindowUsd ?? UNMETERED_USD,
        weekCostUsd: input.weekCostUsd,
        weekBudgetUsd: metered?.spendWeekUsd ?? UNMETERED_USD,
        onOwnerCredential: input.onOwnerCredential,
        houseFallback: input.profile?.houseFallback ?? true,
        balanceUsd: input.balanceUsd ?? 0,
        fundedBudget: input.profile?.fundedBudget ?? null,
        fundedLedger: input.fundedLedger,
        now: input.now,
    });
}
export function ownerSpendStanding(rails, input) {
    const rail = input.profile?.rail ?? rails.defaultRailId;
    const meter = ownerSpendMeter(input);
    const { balanceVisible, ...throttle } = railThrottle(rails, rail, input);
    return {
        rail,
        meter,
        balanceUsd: balanceVisible || meter.kind === "balance" ? cents(input.balanceUsd ?? 0) : null,
        throttle,
        needsAttention: throttle.blocked || bindingPercent(meter) >= SPEND_ATTENTION_PERCENT,
    };
}
function profileFromGrant(grant, now, balanceUsd) {
    const usesPrepaidRail = grant.rail === PREPAID_BALANCE_RAIL_ID;
    const houseFallback = grant.policy.houseFallback || (usesPrepaidRail && grant.policy.freeTier);
    const houseOnly = grant.policy.freeTier || (usesPrepaidRail && houseFallback && (balanceUsd ?? 0) <= 0);
    const hasSpendLimit = grant.limits.spendWeekUsd !== null || grant.limits.spendWindowUsd !== null;
    const usesSpendWindows = grant.rail === SPEND_WINDOW_RAIL_ID || (usesPrepaidRail && houseOnly);
    const budget = grant.fundedBudget;
    return {
        rail: grant.rail,
        spendWindowUsd: grant.limits.spendWindowUsd ?? UNMETERED_USD,
        spendWeekUsd: grant.limits.spendWeekUsd ?? UNMETERED_USD,
        windowBudgets: hasSpendLimit && usesSpendWindows,
        freeTier: houseOnly,
        houseFallback,
        fundedBudget: budget ? { ...budget, ...resolveFundedBudgetCap(budget, now) } : null,
    };
}
function grantModelAccess(profile) {
    return profile?.freeTier ? "house_only" : "catalog";
}
export async function readOwnerSpendStanding(input) {
    const legacyProfile = input.grant
        ? null
        : input.rails.resolveOwnerProfile({ ...input.planInputs }, input.ownerUid, input.now);
    const owner = { gatewayId: input.gatewayId, ownerUid: input.ownerUid, now: input.now };
    const balanceLedger = input.rails.balanceLedger(input.ownerUid);
    const budget = input.grant?.fundedBudget ?? legacyProfile?.fundedBudget ?? null;
    const [window, week, balanceUsd, fundedLedger] = await Promise.all([
        input.usage.readWindowUsage(owner),
        input.usage.readWeekUsage(owner),
        balanceLedger ? input.usage.readBalance(balanceLedger) : Promise.resolve(null),
        budget ? input.usage.readFundedBudgetLedger(budget) : Promise.resolve(null),
    ]);
    const profile = input.grant ? profileFromGrant(input.grant, input.now, balanceUsd) : legacyProfile;
    const modelAccess = input.grant ? grantModelAccess(profile) : input.modelAccess;
    return ownerSpendStanding(input.rails, {
        profile,
        modelAccess,
        onOwnerCredential: input.onOwnerCredential,
        windowCostUsd: window.chargeUsd,
        weekCostUsd: week.chargeUsd,
        balanceUsd,
        fundedLedger,
        now: input.now,
    });
}
