function nonNegativeFiniteNumber(value) {
    return typeof value === "number" && Number.isFinite(value) && value >= 0;
}
function nonNegativeSafeInteger(value) {
    return Number.isSafeInteger(value) && value >= 0;
}
export function parseFundedBudgetLedger(value, ref) {
    if (!value || typeof value !== "object" || Array.isArray(value))
        return null;
    const raw = value;
    const bound = raw.ownerUid === ref.ownerUid &&
        Object.entries(ref.ledgerBinding).every(([field, expected]) => raw[field] === expected);
    if (!bound ||
        !nonNegativeFiniteNumber(raw.chargeUsd) ||
        !nonNegativeSafeInteger(raw.requestCount) ||
        !nonNegativeSafeInteger(raw.totalTokens) ||
        !nonNegativeFiniteNumber(raw.updatedAt)) {
        return null;
    }
    return {
        chargeUsd: raw.chargeUsd,
        requestCount: raw.requestCount,
        totalTokens: raw.totalTokens,
        updatedAt: raw.updatedAt,
    };
}
export function resolveFundedBudgetCap(budget, nowMs) {
    const schedule = budget.unlockSchedule;
    if (!schedule || schedule.length === 0) {
        return {
            capUsd: Math.min(budget.capUsd, budget.hardCapUsd),
            nextCapIncreaseAtMs: budget.nextCapIncreaseAtMs,
        };
    }
    const ordered = [...schedule]
        .filter((step) => Number.isFinite(step.atMs) && Number.isFinite(step.capUsd) && step.capUsd >= 0)
        .sort((a, b) => a.atMs - b.atMs || a.capUsd - b.capUsd);
    let currentCap = budget.capUsd;
    let matchedActive = false;
    for (const step of ordered) {
        if (step.atMs <= nowMs) {
            currentCap = matchedActive ? Math.max(currentCap, step.capUsd) : step.capUsd;
            matchedActive = true;
        }
    }
    const effectiveCap = Math.min(currentCap, budget.hardCapUsd);
    if (effectiveCap >= budget.hardCapUsd) {
        return { capUsd: effectiveCap, nextCapIncreaseAtMs: null };
    }
    const nextStep = ordered.find((step) => step.atMs > nowMs && step.atMs < budget.expiresAtMs && step.capUsd > effectiveCap);
    return {
        capUsd: effectiveCap,
        nextCapIncreaseAtMs: nextStep ? nextStep.atMs : null,
    };
}
export function fundedBudgetStanding(budget, ledger, nowMs) {
    if (nowMs >= budget.expiresAtMs)
        return { state: "exhausted" };
    const { capUsd, nextCapIncreaseAtMs } = resolveFundedBudgetCap(budget, nowMs);
    if (ledger.chargeUsd < capUsd)
        return { state: "funded" };
    return nextCapIncreaseAtMs !== null && ledger.chargeUsd < budget.hardCapUsd
        ? { state: "awaiting_increase", increaseAtMs: nextCapIncreaseAtMs }
        : { state: "exhausted" };
}
