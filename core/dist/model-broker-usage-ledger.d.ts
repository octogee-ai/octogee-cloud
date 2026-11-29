import pg from "pg";
import type { OwnerModelBrokerGrant } from "./model-broker/limits.js";
export type ModelBrokerSpendPeriod = "window" | "week";
export interface ModelBrokerSpendTotals {
    readonly requestCount: number;
    readonly totalTokens: number;
    readonly costUsd: number;
    readonly chargeUsd: number;
}
export interface ModelBrokerUsageLedgerFundedBudgetCharge {
    readonly ledgerKey: string;
    readonly ownerUid: string;
    readonly binding: Readonly<Record<string, string | number>>;
    readonly expiresAtMs: number;
}
export interface ModelBrokerUsageLedgerEntry {
    readonly eventId: string;
    readonly ownerKey: string;
    readonly createdAt: number;
    readonly expiresAt: number;
    readonly event: Readonly<Record<string, unknown>>;
    readonly totalTokens: number;
    readonly costUsd: number;
    readonly chargeUsd: number;
    readonly spendPeriods: readonly {
        readonly period: ModelBrokerSpendPeriod;
        readonly startMs: number;
    }[];
    readonly balanceDebitOwnerUid?: string | null;
    readonly fundedBudget?: ModelBrokerUsageLedgerFundedBudgetCharge | null;
}
export interface AdjustBalanceInput {
    readonly idempotencyKey: string;
    readonly ownerUid: string;
    readonly deltaUsd: number;
    readonly nowMs: number;
}
export interface AdjustBalanceResult {
    readonly ownerUid: string;
    readonly balanceUsd: number;
    readonly applied: boolean;
}
export interface StoredFundedBudgetLedger {
    readonly ledgerKey: string;
    readonly ownerUid: string;
    readonly binding: Readonly<Record<string, string | number>>;
    readonly chargeUsd: number;
    readonly requestCount: number;
    readonly totalTokens: number;
    readonly updatedAt: number;
    readonly expiresAtMs: number;
}
export interface UpsertFundedBudgetInput {
    readonly ledgerKey: string;
    readonly ownerUid: string;
    readonly binding: Readonly<Record<string, string | number>>;
    readonly expiresAtMs: number;
    readonly nowMs: number;
}
export interface StoredOwnerGrant {
    readonly ownerUid: string;
    readonly grant: OwnerModelBrokerGrant;
    readonly updatedAt: number;
}
export interface ModelBrokerUsageEventCursorItem {
    readonly seq: number;
    readonly eventId: string;
    readonly ownerKey: string;
    readonly createdAt: number;
    readonly expiresAt: number;
    readonly event: Readonly<Record<string, unknown>>;
}
export interface ListUsageEventsInput {
    readonly afterSeq?: number;
    readonly limit?: number;
}
export interface ListUsageEventsResult {
    readonly events: readonly ModelBrokerUsageEventCursorItem[];
    readonly nextSeq: number;
}
export interface OwnerUsageSummary {
    readonly ownerUid: string;
    readonly nowMs: number;
    readonly window: ModelBrokerSpendTotals & {
        readonly startMs: number;
    };
    readonly week: ModelBrokerSpendTotals & {
        readonly startMs: number;
    };
    readonly lifetime: ModelBrokerSpendTotals;
    readonly balanceUsd: number;
    readonly activeFundedBudgets: readonly StoredFundedBudgetLedger[];
}
export declare class FundedBudgetConflictError extends Error {
    constructor(ledgerKey: string);
}
export interface ModelBrokerUsageLedger {
    record(entry: ModelBrokerUsageLedgerEntry): Promise<boolean>;
    readSpend(ownerKey: string, period: ModelBrokerSpendPeriod, startMs: number): Promise<ModelBrokerSpendTotals>;
    reserveRequest(rateKey: string, startMs: number): Promise<number>;
    readBalance(ownerUid: string): Promise<number>;
    adjustBalance(input: AdjustBalanceInput): Promise<AdjustBalanceResult>;
    readFundedBudgetLedger(ledgerKey: string): Promise<StoredFundedBudgetLedger | null>;
    upsertFundedBudget(input: UpsertFundedBudgetInput): Promise<StoredFundedBudgetLedger>;
    putOwnerGrant(ownerUid: string, grant: OwnerModelBrokerGrant, nowMs: number): Promise<StoredOwnerGrant>;
    getOwnerGrant(ownerUid: string): Promise<StoredOwnerGrant | null>;
    deleteOwnerGrant(ownerUid: string): Promise<boolean>;
    listUsageEvents(input?: ListUsageEventsInput): Promise<ListUsageEventsResult>;
    readOwnerUsageSummary(ownerUid: string, nowMs: number): Promise<OwnerUsageSummary>;
}
type PgQueryPool = Pick<pg.Pool, "query">;
export declare function createPostgresModelBrokerUsageLedger(pool: PgQueryPool, schema?: string): ModelBrokerUsageLedger;
export declare function createInMemoryModelBrokerUsageLedger(): ModelBrokerUsageLedger;
export {};
