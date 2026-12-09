import { type FundedBudget, type FundedBudgetInterruption, type FundedBudgetLedger } from "./budget.js";
import type { OwnerModelBrokerGrant } from "./limits.js";
import type { ModelBrokerProvider, ModelBrokerTokenPurpose } from "./tokens.js";
import { type AnthropicCacheWriteTtl, type BalanceLedgerRef, type ModelBrokerUsageStore } from "./usage.js";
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
export type DegradeOutcome = {
    kind: "denied";
    decision: GateDecision;
} | {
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
export interface EstimateRequestReservationInput {
    provider: ModelBrokerProvider;
    model: string | null;
    bodyBytes: number;
    maxOutputTokens?: number | null;
    cacheWriteTtl?: AnthropicCacheWriteTtl;
    purpose?: ModelBrokerTokenPurpose;
}
export declare function estimateRequestReservationUsd(input: EstimateRequestReservationInput): number;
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
export declare class InFlightSpendReservationTracker {
    private readonly ownerHolds;
    private readonly fundedHolds;
    private readonly balanceHolds;
    private readonly ownerChains;
    runSerialized<T>(ownerKey: string, task: () => Promise<T>): Promise<T>;
    reservedSpendUsd(ownerKey: string): number;
    reservedFundedBudgetUsd(ledgerKey: string): number;
    reservedBalanceUsd(ref: BalanceLedgerRef): number;
    reserve(input: ReserveInFlightSpendInput): InFlightSpendReservation;
    wrapUsageStore(usageStore: ModelBrokerUsageStore | undefined, projectedChargeUsd?: number): ModelBrokerUsageStore | undefined;
    private decrement;
}
export declare function fundedBudgetProjectedDenial(budget: FundedBudget, ledger: FundedBudgetLedger, projectedChargeUsd: number, nowMs: number): GateDecisionDenied | null;
export declare function spendWindowGate(ctx: RailGateContext, spendWindowUsd: number | null, spendWeekUsd: number | null, projectedChargeUsd?: number): Promise<{
    degrade: boolean;
    windowCostUsd: number | null;
    weekCostUsd: number | null;
} | GateDecisionDenied>;
