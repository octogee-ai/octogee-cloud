import pg from "pg";
import { usageWindowStartMs, weekWindowStartMs } from "@octogee/shared/types/model-broker-usage";
import { DEFAULT_PLATFORM_STATE_SCHEMA } from "./platform-state/postgres/migrate.js";
import type { OwnerModelBrokerGrant } from "./model-broker/limits.js";

export type ModelBrokerSpendPeriod = "window" | "week";

const SPEND_PERIODS: readonly ModelBrokerSpendPeriod[] = ["window", "week"];
const DEFAULT_USAGE_EVENTS_LIMIT = 100;
const MAX_USAGE_EVENTS_LIMIT = 1000;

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
  readonly spendPeriods: readonly { readonly period: ModelBrokerSpendPeriod; readonly startMs: number }[];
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
  readonly window: ModelBrokerSpendTotals & { readonly startMs: number };
  readonly week: ModelBrokerSpendTotals & { readonly startMs: number };
  readonly lifetime: ModelBrokerSpendTotals;
  readonly balanceUsd: number;
  readonly activeFundedBudgets: readonly StoredFundedBudgetLedger[];
}

export class FundedBudgetConflictError extends Error {
  constructor(ledgerKey: string) {
    super(`funded budget ledger ${JSON.stringify(ledgerKey)} already exists with a different owner or binding`);
    this.name = "FundedBudgetConflictError";
  }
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

const NO_SPEND: ModelBrokerSpendTotals = Object.freeze({ requestCount: 0, totalTokens: 0, costUsd: 0, chargeUsd: 0 });
const FUNDED_BUDGET_LEDGER_MISMATCH = "funded budget ledger missing or does not match its binding";

function invalid(field: string): never {
  throw new Error(`model broker usage entry has an invalid ${field}`);
}

function requireKey(value: string, field: string): string {
  return typeof value === "string" && value.length > 0 ? value : invalid(field);
}

function requireTime(value: number, field: string): number {
  return Number.isSafeInteger(value) && value >= 0 ? value : invalid(field);
}

function requireAmount(value: number, field: string): number {
  return Number.isFinite(value) && value >= 0 ? value : invalid(field);
}

function requireDelta(value: number, field: string): number {
  return typeof value === "number" && Number.isFinite(value) ? value : invalid(field);
}

function requirePlainObject(value: unknown, field: string): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) invalid(field);
  return value as Record<string, unknown>;
}

function requireBinding(value: unknown, field: string): Readonly<Record<string, string | number>> {
  const raw = requirePlainObject(value, field);
  const out: Record<string, string | number> = {};
  for (const [key, item] of Object.entries(raw)) {
    if (typeof item === "string") {
      out[key] = item;
    } else if (typeof item === "number" && Number.isFinite(item)) {
      out[key] = item;
    } else {
      invalid(field);
    }
  }
  return out;
}

function bindingsEqual(
  a: Readonly<Record<string, string | number>>,
  b: Readonly<Record<string, string | number>>,
): boolean {
  const aKeys = Object.keys(a);
  const bKeys = Object.keys(b);
  if (aKeys.length !== bKeys.length) return false;
  return aKeys.every((key) => Object.prototype.hasOwnProperty.call(b, key) && a[key] === b[key]);
}

function validEntry(entry: ModelBrokerUsageLedgerEntry): ModelBrokerUsageLedgerEntry {
  requireKey(entry.eventId, "event id");
  requireKey(entry.ownerKey, "owner key");
  requireTime(entry.createdAt, "creation time");
  requireTime(entry.expiresAt, "expiry");
  requireTime(entry.totalTokens, "token count");
  requireAmount(entry.costUsd, "cost");
  requireAmount(entry.chargeUsd, "charge");
  requirePlainObject(entry.event, "event");
  for (const { period, startMs } of entry.spendPeriods) {
    if (!SPEND_PERIODS.includes(period)) invalid("spend period");
    requireTime(startMs, "spend period start");
  }
  if (entry.balanceDebitOwnerUid !== undefined && entry.balanceDebitOwnerUid !== null) {
    requireKey(entry.balanceDebitOwnerUid, "balance debit owner uid");
  }
  if (entry.fundedBudget !== undefined && entry.fundedBudget !== null) {
    requireKey(entry.fundedBudget.ledgerKey, "funded budget ledger key");
    requireKey(entry.fundedBudget.ownerUid, "funded budget owner uid");
    requireBinding(entry.fundedBudget.binding, "funded budget binding");
    requireTime(entry.fundedBudget.expiresAtMs, "funded budget expiry");
  }
  return entry;
}

function parseListInput(input?: ListUsageEventsInput): { afterSeq: number; limit: number } {
  const afterSeq = input?.afterSeq ?? 0;
  const limit = input?.limit ?? DEFAULT_USAGE_EVENTS_LIMIT;
  if (!Number.isSafeInteger(afterSeq) || afterSeq < 0) invalid("afterSeq");
  if (!Number.isSafeInteger(limit) || limit < 1 || limit > MAX_USAGE_EVENTS_LIMIT) invalid("limit");
  return { afterSeq, limit };
}

interface SpendRow {
  request_count: string;
  total_tokens: string;
  cost_usd: number;
  charge_usd: number;
}

interface RecordRow {
  recorded: number;
  existed: number;
  funded_matched: number;
}

interface BalanceRow {
  balance_usd: number;
}

interface AdjustBalanceRow {
  applied: number;
  balance_usd: number;
}

interface FundedBudgetRow {
  ledger_key: string;
  owner_uid: string;
  binding: Record<string, string | number>;
  charge_usd: number;
  request_count: string;
  total_tokens: string;
  updated_at: string;
  expires_at: string;
}

interface OwnerGrantRow {
  owner_uid: string;
  grant_json: OwnerModelBrokerGrant;
  updated_at: string;
}

interface UsageEventCursorRow {
  seq: string;
  event_id: string;
  owner_key: string;
  created_at: string;
  expires_at: string;
  event: Record<string, unknown>;
}

function toSpendTotals(row: SpendRow | undefined): ModelBrokerSpendTotals {
  if (!row) return NO_SPEND;
  return {
    requestCount: Number(row.request_count),
    totalTokens: Number(row.total_tokens),
    costUsd: Number(row.cost_usd),
    chargeUsd: Number(row.charge_usd),
  };
}

function toFundedBudget(row: FundedBudgetRow): StoredFundedBudgetLedger {
  return {
    ledgerKey: row.ledger_key,
    ownerUid: row.owner_uid,
    binding: row.binding,
    chargeUsd: Number(row.charge_usd),
    requestCount: Number(row.request_count),
    totalTokens: Number(row.total_tokens),
    updatedAt: Number(row.updated_at),
    expiresAtMs: Number(row.expires_at),
  };
}

type PgQueryPool = Pick<pg.Pool, "query">;

interface PostgresUsageTables {
  readonly events: string;
  readonly spend: string;
  readonly rate: string;
  readonly ownerGrants: string;
  readonly balances: string;
  readonly adjustments: string;
  readonly fundedBudgets: string;
}

async function readPostgresSpend(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  ownerKey: string,
  period: ModelBrokerSpendPeriod,
  startMs: number,
): Promise<ModelBrokerSpendTotals> {
  const result = await pool.query<SpendRow>(
    `SELECT request_count, total_tokens, cost_usd, charge_usd FROM ${tables.spend}
      WHERE owner_key = $1 AND period = $2 AND start_ms = $3`,
    [ownerKey, period, startMs],
  );
  return toSpendTotals(result.rows[0]);
}

async function readPostgresBalance(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  ownerUid: string,
): Promise<number> {
  const uid = requireKey(ownerUid, "owner uid");
  const result = await pool.query<BalanceRow>(
    `SELECT balance_usd FROM ${tables.balances} WHERE owner_uid = $1`,
    [uid],
  );
  return result.rows[0] ? Number(result.rows[0].balance_usd) : 0;
}

async function recordPostgresUsage(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  input: ModelBrokerUsageLedgerEntry,
): Promise<boolean> {
  const entry = validEntry(input);
  const balanceOwner = entry.balanceDebitOwnerUid ?? null;
  const funded = entry.fundedBudget ?? null;
  const extensions = {
    spendPeriods: entry.spendPeriods.map(({ period, startMs }) => ({ period, start_ms: startMs })),
    balanceOwner,
    funded: funded
      ? {
          ledgerKey: funded.ledgerKey,
          ownerUid: funded.ownerUid,
          binding: funded.binding,
          expiresAtMs: funded.expiresAtMs,
        }
      : null,
  };
  const result = await pool.query<RecordRow>(
    `WITH funded_check AS (
       SELECT ledger_key
         FROM ${tables.fundedBudgets}
        WHERE ($9::jsonb -> 'funded' ->> 'ledgerKey') IS NOT NULL
          AND ledger_key = ($9::jsonb -> 'funded' ->> 'ledgerKey')
          AND owner_uid = ($9::jsonb -> 'funded' ->> 'ownerUid')
          AND binding = ($9::jsonb -> 'funded' -> 'binding')
        FOR UPDATE
     ),
     existing_event AS (
       SELECT event_id FROM ${tables.events} WHERE event_id = $1
     ),
     recorded AS (
       INSERT INTO ${tables.events} (event_id, owner_key, created_at, expires_at, event)
       SELECT $1, $2, $3::bigint, $4::bigint, $5::jsonb
        WHERE ($9::jsonb -> 'funded' ->> 'ledgerKey') IS NULL OR EXISTS (SELECT 1 FROM funded_check)
       ON CONFLICT (event_id) DO NOTHING
       RETURNING event_id
     ),
     added AS (
       INSERT INTO ${tables.spend} AS current (owner_key, period, start_ms, request_count, total_tokens, cost_usd, charge_usd)
       SELECT $2, spend.period, spend.start_ms, 1, $6::bigint, $7::double precision, $8::double precision
         FROM recorded, jsonb_to_recordset($9::jsonb -> 'spendPeriods') AS spend(period text, start_ms bigint)
       ON CONFLICT (owner_key, period) DO UPDATE SET
         request_count = CASE WHEN EXCLUDED.start_ms = current.start_ms
           THEN current.request_count + 1 ELSE EXCLUDED.request_count END,
         total_tokens = CASE WHEN EXCLUDED.start_ms = current.start_ms
           THEN current.total_tokens + EXCLUDED.total_tokens ELSE EXCLUDED.total_tokens END,
         cost_usd = CASE WHEN EXCLUDED.start_ms = current.start_ms
           THEN current.cost_usd + EXCLUDED.cost_usd ELSE EXCLUDED.cost_usd END,
         charge_usd = CASE WHEN EXCLUDED.start_ms = current.start_ms
           THEN current.charge_usd + EXCLUDED.charge_usd ELSE EXCLUDED.charge_usd END,
         start_ms = EXCLUDED.start_ms
       WHERE EXCLUDED.start_ms >= current.start_ms
     ),
     debited AS (
       INSERT INTO ${tables.balances} AS current (owner_uid, balance_usd, updated_at)
       SELECT ($9::jsonb ->> 'balanceOwner'), -$8::double precision, $3::bigint
         FROM recorded
        WHERE ($9::jsonb ->> 'balanceOwner') IS NOT NULL
       ON CONFLICT (owner_uid) DO UPDATE SET
         balance_usd = current.balance_usd - $8::double precision,
         updated_at = GREATEST(current.updated_at, EXCLUDED.updated_at)
     ),
     funded_updated AS (
       UPDATE ${tables.fundedBudgets} AS current
          SET charge_usd = current.charge_usd + $8::double precision,
              request_count = current.request_count + 1,
              total_tokens = current.total_tokens + $6::bigint,
              updated_at = GREATEST(current.updated_at, $3::bigint),
              expires_at = GREATEST(current.expires_at, ($9::jsonb -> 'funded' ->> 'expiresAtMs')::bigint)
         FROM recorded
        WHERE ($9::jsonb -> 'funded' ->> 'ledgerKey') IS NOT NULL
          AND current.ledger_key = ($9::jsonb -> 'funded' ->> 'ledgerKey')
          AND current.owner_uid = ($9::jsonb -> 'funded' ->> 'ownerUid')
          AND current.binding = ($9::jsonb -> 'funded' -> 'binding')
     )
     SELECT
       (SELECT count(*)::int FROM recorded) AS recorded,
       (SELECT count(*)::int FROM existing_event) AS existed,
       (SELECT count(*)::int FROM funded_check) AS funded_matched`,
    [
      entry.eventId,
      entry.ownerKey,
      entry.createdAt,
      entry.expiresAt,
      JSON.stringify(entry.event),
      entry.totalTokens,
      entry.costUsd,
      entry.chargeUsd,
      JSON.stringify(extensions),
    ],
  );
  const row = result.rows[0];
  if (funded && row?.recorded === 0 && row.existed === 0 && row.funded_matched === 0) {
    throw new Error(FUNDED_BUDGET_LEDGER_MISMATCH);
  }
  return row?.recorded === 1;
}

async function adjustPostgresBalance(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  input: AdjustBalanceInput,
): Promise<AdjustBalanceResult> {
  const idempotencyKey = requireKey(input.idempotencyKey, "idempotency key");
  const ownerUid = requireKey(input.ownerUid, "owner uid");
  const deltaUsd = requireDelta(input.deltaUsd, "delta");
  const nowMs = requireTime(input.nowMs, "adjustment time");
  const result = await pool.query<AdjustBalanceRow>(
    `WITH inserted AS (
       INSERT INTO ${tables.adjustments} (idempotency_key, owner_uid, delta_usd, created_at)
       VALUES ($1, $2, $3::double precision, $4::bigint)
       ON CONFLICT (idempotency_key) DO NOTHING
       RETURNING idempotency_key
     ),
     updated AS (
       INSERT INTO ${tables.balances} AS current (owner_uid, balance_usd, updated_at)
       SELECT $2, $3::double precision, $4::bigint
         FROM inserted
       ON CONFLICT (owner_uid) DO UPDATE SET
         balance_usd = current.balance_usd + EXCLUDED.balance_usd,
         updated_at = GREATEST(current.updated_at, EXCLUDED.updated_at)
       RETURNING balance_usd
     )
     SELECT
       (SELECT count(*)::int FROM inserted) AS applied,
       COALESCE(
         (SELECT balance_usd FROM updated),
         (SELECT balance_usd FROM ${tables.balances} WHERE owner_uid = $2),
         0
       ) AS balance_usd`,
    [idempotencyKey, ownerUid, deltaUsd, nowMs],
  );
  const row = result.rows[0];
  return {
    ownerUid,
    balanceUsd: Number(row?.balance_usd ?? 0),
    applied: row?.applied === 1,
  };
}

async function upsertPostgresFundedBudget(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  input: UpsertFundedBudgetInput,
): Promise<StoredFundedBudgetLedger> {
  const ledgerKey = requireKey(input.ledgerKey, "ledger key");
  const ownerUid = requireKey(input.ownerUid, "owner uid");
  const binding = requireBinding(input.binding, "binding");
  const expiresAtMs = requireTime(input.expiresAtMs, "expiry");
  const nowMs = requireTime(input.nowMs, "update time");
  const result = await pool.query<FundedBudgetRow>(
    `INSERT INTO ${tables.fundedBudgets} AS current
       (ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at)
     VALUES ($1, $2, $3::jsonb, 0, 0, 0, $4::bigint, $5::bigint)
     ON CONFLICT (ledger_key) DO UPDATE SET
       updated_at = GREATEST(current.updated_at, EXCLUDED.updated_at),
       expires_at = GREATEST(current.expires_at, EXCLUDED.expires_at)
     WHERE current.owner_uid = EXCLUDED.owner_uid
       AND current.binding = EXCLUDED.binding
     RETURNING ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at`,
    [ledgerKey, ownerUid, JSON.stringify(binding), nowMs, expiresAtMs],
  );
  const row = result.rows[0];
  if (!row) throw new FundedBudgetConflictError(ledgerKey);
  return toFundedBudget(row);
}

async function putPostgresOwnerGrant(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  ownerUid: string,
  grant: OwnerModelBrokerGrant,
  nowMs: number,
): Promise<StoredOwnerGrant> {
  const uid = requireKey(ownerUid, "owner uid");
  requirePlainObject(grant, "grant");
  const updatedAt = requireTime(nowMs, "update time");
  const result = await pool.query<OwnerGrantRow>(
    `INSERT INTO ${tables.ownerGrants} (owner_uid, grant_json, updated_at)
     VALUES ($1, $2::jsonb, $3::bigint)
     ON CONFLICT (owner_uid) DO UPDATE SET
       grant_json = EXCLUDED.grant_json,
       updated_at = EXCLUDED.updated_at
     RETURNING owner_uid, grant_json, updated_at`,
    [uid, JSON.stringify(grant), updatedAt],
  );
  const row = result.rows[0];
  return {
    ownerUid: row.owner_uid,
    grant: row.grant_json,
    updatedAt: Number(row.updated_at),
  };
}

async function listPostgresUsageEvents(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  input?: ListUsageEventsInput,
): Promise<ListUsageEventsResult> {
  const { afterSeq, limit } = parseListInput(input);
  const result = await pool.query<UsageEventCursorRow>(
    `SELECT seq, event_id, owner_key, created_at, expires_at, event
       FROM ${tables.events}
      WHERE seq > $1::bigint
      ORDER BY seq ASC
      LIMIT $2`,
    [afterSeq, limit],
  );
  const items: ModelBrokerUsageEventCursorItem[] = result.rows.map((row) => ({
    seq: Number(row.seq),
    eventId: row.event_id,
    ownerKey: row.owner_key,
    createdAt: Number(row.created_at),
    expiresAt: Number(row.expires_at),
    event: row.event,
  }));
  return {
    events: items,
    nextSeq: items.length > 0 ? items[items.length - 1].seq : afterSeq,
  };
}

async function readPostgresUsageSummary(
  pool: PgQueryPool,
  tables: PostgresUsageTables,
  ownerUid: string,
  nowMs: number,
): Promise<OwnerUsageSummary> {
  const uid = requireKey(ownerUid, "owner uid");
  const now = requireTime(nowMs, "summary time");
  const windowStartMs = usageWindowStartMs(now);
  const weekStartMs = weekWindowStartMs(now);
  const [windowTotals, weekTotals, lifetimeResult, balanceUsd, fundedResult] = await Promise.all([
    readPostgresSpend(pool, tables, uid, "window", windowStartMs),
    readPostgresSpend(pool, tables, uid, "week", weekStartMs),
    pool.query<SpendRow>(
      `SELECT
         count(*)::bigint AS request_count,
         COALESCE(SUM(COALESCE((event ->> 'totalTokens')::bigint, 0)), 0)::bigint AS total_tokens,
         COALESCE(SUM(COALESCE((event ->> 'costUsd')::double precision, 0)), 0) AS cost_usd,
         COALESCE(SUM(COALESCE((event ->> 'chargeUsd')::double precision, 0)), 0) AS charge_usd
       FROM ${tables.events}
       WHERE owner_key = $1`,
      [uid],
    ),
    readPostgresBalance(pool, tables, uid),
    pool.query<FundedBudgetRow>(
      `SELECT ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at
         FROM ${tables.fundedBudgets}
        WHERE owner_uid = $1 AND expires_at > $2::bigint
        ORDER BY expires_at ASC, ledger_key ASC`,
      [uid, now],
    ),
  ]);
  return {
    ownerUid: uid,
    nowMs: now,
    window: { startMs: windowStartMs, ...windowTotals },
    week: { startMs: weekStartMs, ...weekTotals },
    lifetime: toSpendTotals(lifetimeResult.rows[0]),
    balanceUsd,
    activeFundedBudgets: fundedResult.rows.map(toFundedBudget),
  };
}

export function createPostgresModelBrokerUsageLedger(
  pool: PgQueryPool,
  schema = DEFAULT_PLATFORM_STATE_SCHEMA,
): ModelBrokerUsageLedger {
  const identifier = pg.escapeIdentifier(schema);
  const tables: PostgresUsageTables = {
    events: `${identifier}.model_broker_usage_events`,
    spend: `${identifier}.model_broker_spend_periods`,
    rate: `${identifier}.model_broker_rate_windows`,
    ownerGrants: `${identifier}.model_broker_owner_grants`,
    balances: `${identifier}.model_broker_balances`,
    adjustments: `${identifier}.model_broker_balance_adjustments`,
    fundedBudgets: `${identifier}.model_broker_funded_budgets`,
  };

  return {
    record: (input) => recordPostgresUsage(pool, tables, input),
    readSpend: (ownerKey, period, startMs) => readPostgresSpend(pool, tables, ownerKey, period, startMs),

    async reserveRequest(rateKey, startMs) {
      const result = await pool.query<{ request_count: number }>(
        `INSERT INTO ${tables.rate} AS current (owner_key, start_ms, request_count) VALUES ($1, $2, 1)
         ON CONFLICT (owner_key) DO UPDATE SET
           request_count = CASE WHEN EXCLUDED.start_ms > current.start_ms THEN 1 ELSE current.request_count + 1 END,
           start_ms = GREATEST(current.start_ms, EXCLUDED.start_ms)
         RETURNING request_count`,
        [requireKey(rateKey, "rate key"), requireTime(startMs, "rate window start")],
      );
      return result.rows[0].request_count;
    },

    readBalance: (ownerUid) => readPostgresBalance(pool, tables, ownerUid),
    adjustBalance: (input) => adjustPostgresBalance(pool, tables, input),

    async readFundedBudgetLedger(ledgerKey) {
      const key = requireKey(ledgerKey, "ledger key");
      const result = await pool.query<FundedBudgetRow>(
        `SELECT ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at
           FROM ${tables.fundedBudgets}
          WHERE ledger_key = $1`,
        [key],
      );
      const row = result.rows[0];
      return row ? toFundedBudget(row) : null;
    },

    upsertFundedBudget: (input) => upsertPostgresFundedBudget(pool, tables, input),
    putOwnerGrant: (ownerUid, grant, nowMs) => putPostgresOwnerGrant(pool, tables, ownerUid, grant, nowMs),

    async getOwnerGrant(ownerUid) {
      const uid = requireKey(ownerUid, "owner uid");
      const result = await pool.query<OwnerGrantRow>(
        `SELECT owner_uid, grant_json, updated_at FROM ${tables.ownerGrants} WHERE owner_uid = $1`,
        [uid],
      );
      const row = result.rows[0];
      if (!row) return null;
      return {
        ownerUid: row.owner_uid,
        grant: row.grant_json,
        updatedAt: Number(row.updated_at),
      };
    },

    async deleteOwnerGrant(ownerUid) {
      const uid = requireKey(ownerUid, "owner uid");
      const result = await pool.query<{ owner_uid: string }>(
        `DELETE FROM ${tables.ownerGrants} WHERE owner_uid = $1 RETURNING owner_uid`,
        [uid],
      );
      return result.rows.length > 0;
    },

    listUsageEvents: (input) => listPostgresUsageEvents(pool, tables, input),
    readOwnerUsageSummary: (ownerUid, nowMs) => readPostgresUsageSummary(pool, tables, ownerUid, nowMs),
  };
}

interface InMemoryUsageLedgerState {
  seqCounter: number;
  readonly eventIds: Set<string>;
  readonly events: ModelBrokerUsageEventCursorItem[];
  readonly spendPeriods: Map<string, { startMs: number; totals: ModelBrokerSpendTotals }>;
  readonly rateWindows: Map<string, { startMs: number; requestCount: number }>;
  readonly ownerGrants: Map<string, StoredOwnerGrant>;
  readonly balances: Map<string, { balanceUsd: number; updatedAt: number }>;
  readonly adjustmentKeys: Set<string>;
  readonly fundedBudgets: Map<string, StoredFundedBudgetLedger>;
}

function readInMemorySpend(
  state: InMemoryUsageLedgerState,
  ownerKey: string,
  period: ModelBrokerSpendPeriod,
  startMs: number,
): ModelBrokerSpendTotals {
  const existing = state.spendPeriods.get(`${ownerKey}|${period}`);
  return existing && existing.startMs === startMs ? existing.totals : NO_SPEND;
}

function resolveInMemoryFundedBudget(
  state: InMemoryUsageLedgerState,
  fundedBudget: ModelBrokerUsageLedgerFundedBudgetCharge | null | undefined,
): StoredFundedBudgetLedger | null {
  if (!fundedBudget) return null;
  const existing = state.fundedBudgets.get(fundedBudget.ledgerKey);
  if (
    !existing ||
    existing.ownerUid !== fundedBudget.ownerUid ||
    !bindingsEqual(existing.binding, fundedBudget.binding)
  ) {
    throw new Error(FUNDED_BUDGET_LEDGER_MISMATCH);
  }
  return existing;
}

function applyInMemorySpendPeriods(
  state: InMemoryUsageLedgerState,
  entry: ModelBrokerUsageLedgerEntry,
): void {
  for (const { period, startMs } of entry.spendPeriods) {
    const key = `${entry.ownerKey}|${period}`;
    const existing = state.spendPeriods.get(key);
    if (existing && startMs < existing.startMs) continue;
    const base = existing && existing.startMs === startMs ? existing.totals : NO_SPEND;
    state.spendPeriods.set(key, {
      startMs,
      totals: {
        requestCount: base.requestCount + 1,
        totalTokens: base.totalTokens + entry.totalTokens,
        costUsd: base.costUsd + entry.costUsd,
        chargeUsd: base.chargeUsd + entry.chargeUsd,
      },
    });
  }
}

function applyInMemoryBalanceAndBudget(
  state: InMemoryUsageLedgerState,
  entry: ModelBrokerUsageLedgerEntry,
  matchedFunded: StoredFundedBudgetLedger | null,
): void {
  if (entry.balanceDebitOwnerUid) {
    const current = state.balances.get(entry.balanceDebitOwnerUid);
    state.balances.set(entry.balanceDebitOwnerUid, {
      balanceUsd: (current?.balanceUsd ?? 0) - entry.chargeUsd,
      updatedAt: Math.max(current?.updatedAt ?? 0, entry.createdAt),
    });
  }
  if (entry.fundedBudget && matchedFunded) {
    state.fundedBudgets.set(entry.fundedBudget.ledgerKey, {
      ...matchedFunded,
      chargeUsd: matchedFunded.chargeUsd + entry.chargeUsd,
      requestCount: matchedFunded.requestCount + 1,
      totalTokens: matchedFunded.totalTokens + entry.totalTokens,
      updatedAt: Math.max(matchedFunded.updatedAt, entry.createdAt),
      expiresAtMs: Math.max(matchedFunded.expiresAtMs, entry.fundedBudget.expiresAtMs),
    });
  }
}

function recordInMemoryUsage(state: InMemoryUsageLedgerState, input: ModelBrokerUsageLedgerEntry): boolean {
  const entry = validEntry(input);
  if (state.eventIds.has(entry.eventId)) return false;
  const matchedFunded = resolveInMemoryFundedBudget(state, entry.fundedBudget);
  state.eventIds.add(entry.eventId);
  state.seqCounter += 1;
  state.events.push({
    seq: state.seqCounter,
    eventId: entry.eventId,
    ownerKey: entry.ownerKey,
    createdAt: entry.createdAt,
    expiresAt: entry.expiresAt,
    event: structuredClone(entry.event),
  });
  applyInMemorySpendPeriods(state, entry);
  applyInMemoryBalanceAndBudget(state, entry, matchedFunded);
  return true;
}

function adjustInMemoryBalance(state: InMemoryUsageLedgerState, input: AdjustBalanceInput): AdjustBalanceResult {
  const idempotencyKey = requireKey(input.idempotencyKey, "idempotency key");
  const ownerUid = requireKey(input.ownerUid, "owner uid");
  const deltaUsd = requireDelta(input.deltaUsd, "delta");
  const nowMs = requireTime(input.nowMs, "adjustment time");
  if (state.adjustmentKeys.has(idempotencyKey)) {
    return {
      ownerUid,
      balanceUsd: state.balances.get(ownerUid)?.balanceUsd ?? 0,
      applied: false,
    };
  }
  state.adjustmentKeys.add(idempotencyKey);
  const current = state.balances.get(ownerUid);
  const nextBalance = (current?.balanceUsd ?? 0) + deltaUsd;
  state.balances.set(ownerUid, {
    balanceUsd: nextBalance,
    updatedAt: Math.max(current?.updatedAt ?? 0, nowMs),
  });
  return { ownerUid, balanceUsd: nextBalance, applied: true };
}

function upsertInMemoryFundedBudget(
  state: InMemoryUsageLedgerState,
  input: UpsertFundedBudgetInput,
): StoredFundedBudgetLedger {
  const ledgerKey = requireKey(input.ledgerKey, "ledger key");
  const ownerUid = requireKey(input.ownerUid, "owner uid");
  const binding = requireBinding(input.binding, "binding");
  const expiresAtMs = requireTime(input.expiresAtMs, "expiry");
  const nowMs = requireTime(input.nowMs, "update time");
  const existing = state.fundedBudgets.get(ledgerKey);
  if (existing) {
    if (existing.ownerUid !== ownerUid || !bindingsEqual(existing.binding, binding)) {
      throw new FundedBudgetConflictError(ledgerKey);
    }
    const updated: StoredFundedBudgetLedger = {
      ...existing,
      updatedAt: Math.max(existing.updatedAt, nowMs),
      expiresAtMs: Math.max(existing.expiresAtMs, expiresAtMs),
    };
    state.fundedBudgets.set(ledgerKey, updated);
    return { ...updated, binding: { ...updated.binding } };
  }
  const created: StoredFundedBudgetLedger = {
    ledgerKey,
    ownerUid,
    binding: { ...binding },
    chargeUsd: 0,
    requestCount: 0,
    totalTokens: 0,
    updatedAt: nowMs,
    expiresAtMs,
  };
  state.fundedBudgets.set(ledgerKey, created);
  return { ...created, binding: { ...created.binding } };
}

function readInMemoryOwnerUsageSummary(
  state: InMemoryUsageLedgerState,
  ownerUid: string,
  nowMs: number,
): OwnerUsageSummary {
  const uid = requireKey(ownerUid, "owner uid");
  const now = requireTime(nowMs, "summary time");
  const windowStartMs = usageWindowStartMs(now);
  const weekStartMs = weekWindowStartMs(now);
  const windowTotals = readInMemorySpend(state, uid, "window", windowStartMs);
  const weekTotals = readInMemorySpend(state, uid, "week", weekStartMs);
  const balanceUsd = state.balances.get(uid)?.balanceUsd ?? 0;
  let requestCount = 0;
  let totalTokens = 0;
  let costUsd = 0;
  let chargeUsd = 0;
  for (const item of state.events) {
    if (item.ownerKey !== uid) continue;
    requestCount += 1;
    totalTokens += typeof item.event.totalTokens === "number" ? item.event.totalTokens : 0;
    costUsd += typeof item.event.costUsd === "number" ? item.event.costUsd : 0;
    chargeUsd += typeof item.event.chargeUsd === "number" ? item.event.chargeUsd : 0;
  }
  const activeFundedBudgets = [...state.fundedBudgets.values()]
    .filter((budget) => budget.ownerUid === uid && budget.expiresAtMs > now)
    .sort((a, b) => a.expiresAtMs - b.expiresAtMs || a.ledgerKey.localeCompare(b.ledgerKey))
    .map((budget) => ({ ...budget, binding: { ...budget.binding } }));
  return {
    ownerUid: uid,
    nowMs: now,
    window: { startMs: windowStartMs, ...windowTotals },
    week: { startMs: weekStartMs, ...weekTotals },
    lifetime: { requestCount, totalTokens, costUsd, chargeUsd },
    balanceUsd,
    activeFundedBudgets,
  };
}

export function createInMemoryModelBrokerUsageLedger(): ModelBrokerUsageLedger {
  const state: InMemoryUsageLedgerState = {
    seqCounter: 0,
    eventIds: new Set<string>(),
    events: [],
    spendPeriods: new Map(),
    rateWindows: new Map(),
    ownerGrants: new Map(),
    balances: new Map(),
    adjustmentKeys: new Set(),
    fundedBudgets: new Map(),
  };

  return {
    async record(input) {
      return recordInMemoryUsage(state, input);
    },

    async readSpend(ownerKey, period, startMs) {
      return readInMemorySpend(state, ownerKey, period, startMs);
    },

    async reserveRequest(rateKey, startMs) {
      const key = requireKey(rateKey, "rate key");
      const start = requireTime(startMs, "rate window start");
      const existing = state.rateWindows.get(key);
      if (!existing || start > existing.startMs) {
        state.rateWindows.set(key, { startMs: start, requestCount: 1 });
        return 1;
      }
      const nextCount = existing.requestCount + 1;
      state.rateWindows.set(key, { startMs: existing.startMs, requestCount: nextCount });
      return nextCount;
    },

    async readBalance(ownerUid) {
      const uid = requireKey(ownerUid, "owner uid");
      return state.balances.get(uid)?.balanceUsd ?? 0;
    },

    async adjustBalance(input) {
      return adjustInMemoryBalance(state, input);
    },

    async readFundedBudgetLedger(ledgerKey) {
      const key = requireKey(ledgerKey, "ledger key");
      const stored = state.fundedBudgets.get(key);
      return stored ? { ...stored, binding: { ...stored.binding } } : null;
    },

    async upsertFundedBudget(input) {
      return upsertInMemoryFundedBudget(state, input);
    },

    async putOwnerGrant(ownerUid, grant, nowMs) {
      const uid = requireKey(ownerUid, "owner uid");
      requirePlainObject(grant, "grant");
      const updatedAt = requireTime(nowMs, "update time");
      const stored: StoredOwnerGrant = {
        ownerUid: uid,
        grant: structuredClone(grant),
        updatedAt,
      };
      state.ownerGrants.set(uid, stored);
      return { ...stored, grant: structuredClone(stored.grant) };
    },

    async getOwnerGrant(ownerUid) {
      const uid = requireKey(ownerUid, "owner uid");
      const stored = state.ownerGrants.get(uid);
      return stored ? { ...stored, grant: structuredClone(stored.grant) } : null;
    },

    async deleteOwnerGrant(ownerUid) {
      const uid = requireKey(ownerUid, "owner uid");
      return state.ownerGrants.delete(uid);
    },

    async listUsageEvents(input) {
      const { afterSeq, limit } = parseListInput(input);
      const slice = state.events
        .filter((item) => item.seq > afterSeq)
        .slice(0, limit)
        .map((item) => ({ ...item, event: structuredClone(item.event) }));
      return {
        events: slice,
        nextSeq: slice.length > 0 ? slice[slice.length - 1].seq : afterSeq,
      };
    },

    async readOwnerUsageSummary(ownerUid, nowMs) {
      return readInMemoryOwnerUsageSummary(state, ownerUid, nowMs);
    },
  };
}
