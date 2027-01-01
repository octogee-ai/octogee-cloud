package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

const (
	defaultUsageEventsLimit = 100
	maxUsageEventsLimit     = 1000
)

var (
	ErrFundedLedgerMismatch      = errors.New("funded budget ledger missing or does not match its binding")
	ErrBalanceAdjustmentConflict = errors.New("balance adjustment idempotency key conflicts with existing adjustment")
)

type UsageLedger interface {
	ReadAllowanceReset(context.Context, string, ResetTerms) (Receipt, error)
	ResolveAllowanceReset(context.Context, string, ResetTerms) (Receipt, error)
	ResetAllowance(context.Context, string, ResetTerms, func() int64) (Receipt, error)
	Record(ctx context.Context, entry model.ModelBrokerUsageLedgerEntry) (bool, error)
	ReadSpend(ctx context.Context, ownerKey string, period model.ModelBrokerSpendPeriod, startMs int64) (model.ModelBrokerSpendTotals, error)
	ReserveRequest(ctx context.Context, rateKey string, startMs int64) (int64, error)
	ReadBalance(ctx context.Context, ownerUID string) (float64, error)
	AdjustBalance(ctx context.Context, input model.AdjustBalanceInput) (model.AdjustBalanceResult, error)
	ReadFundedBudgetLedger(ctx context.Context, ledgerKey string) (*model.StoredFundedBudgetLedger, error)
	UpsertFundedBudget(ctx context.Context, input model.UpsertFundedBudgetInput) (model.StoredFundedBudgetLedger, error)
	PutOwnerGrant(ctx context.Context, ownerUID string, grant model.OwnerModelBrokerGrant, nowMs int64) (model.StoredOwnerGrant, error)
	GetOwnerGrant(ctx context.Context, ownerUID string) (*model.StoredOwnerGrant, error)
	DeleteOwnerGrant(ctx context.Context, ownerUID string) (bool, error)
	ListUsageEvents(ctx context.Context, input model.ListUsageEventsInput) (model.ListUsageEventsResult, error)
	ReadOwnerUsageSummary(ctx context.Context, ownerUID string, nowMs int64) (model.OwnerUsageSummary, error)
}

func invalidEntryField(field string) error {
	return fmt.Errorf("model broker usage entry has an invalid %s", field)
}

func requireNonEmpty(value string, field string) (string, error) {
	if value == "" {
		return "", invalidEntryField(field)
	}
	return value, nil
}

func requireTime(value int64, field string) (int64, error) {
	if value < 0 {
		return 0, invalidEntryField(field)
	}
	return value, nil
}

func requireAmount(value float64, field string) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, invalidEntryField(field)
	}
	return value, nil
}

func requireDelta(value float64, field string) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, invalidEntryField(field)
	}
	return value, nil
}

func validateLedgerEntry(entry model.ModelBrokerUsageLedgerEntry) error {
	if _, err := requireNonEmpty(entry.EventID, "event id"); err != nil {
		return err
	}
	if _, err := requireNonEmpty(entry.OwnerKey, "owner key"); err != nil {
		return err
	}
	if _, err := requireTime(entry.CreatedAt, "creation time"); err != nil {
		return err
	}
	if _, err := requireTime(entry.ExpiresAt, "expiry"); err != nil {
		return err
	}
	if _, err := requireTime(entry.TotalTokens, "token count"); err != nil {
		return err
	}
	if _, err := requireAmount(entry.CostUsd, "cost"); err != nil {
		return err
	}
	if _, err := requireAmount(entry.ChargeUsd, "charge"); err != nil {
		return err
	}
	if entry.Event == nil {
		return invalidEntryField("event")
	}
	seenPeriods := make(map[model.ModelBrokerSpendPeriod]struct{}, len(entry.SpendPeriods))
	for _, sp := range entry.SpendPeriods {
		if sp.Period != model.PeriodWindow && sp.Period != model.PeriodWeek {
			return invalidEntryField("spend period")
		}
		if _, dup := seenPeriods[sp.Period]; dup {
			return invalidEntryField("spend period")
		}
		seenPeriods[sp.Period] = struct{}{}
		if _, err := requireTime(sp.StartMs, "spend period start"); err != nil {
			return err
		}
	}
	if entry.BalanceDebitOwner != nil {
		if _, err := requireNonEmpty(*entry.BalanceDebitOwner, "balance debit owner uid"); err != nil {
			return err
		}
	}
	if entry.FundedBudget != nil {
		if _, err := requireNonEmpty(entry.FundedBudget.LedgerKey, "funded budget ledger key"); err != nil {
			return err
		}
		if _, err := requireNonEmpty(entry.FundedBudget.OwnerUID, "funded budget owner uid"); err != nil {
			return err
		}
		if _, err := model.ValidateBindingRecord(entry.FundedBudget.Binding, "funded budget binding"); err != nil {
			return invalidEntryField("funded budget binding")
		}
		if _, err := requireTime(entry.FundedBudget.ExpiresAtMs, "funded budget expiry"); err != nil {
			return err
		}
	}
	return nil
}

func parseListInput(input model.ListUsageEventsInput) (int64, int, error) {
	afterSeq := input.AfterSeq
	if afterSeq < 0 {
		return 0, 0, invalidEntryField("afterSeq")
	}
	limit := input.Limit
	if limit == 0 {
		limit = defaultUsageEventsLimit
	}
	if limit < 1 || limit > maxUsageEventsLimit {
		return 0, 0, invalidEntryField("limit")
	}
	return afterSeq, limit, nil
}

type usageTables struct {
	resets        string
	events        string
	spend         string
	rate          string
	ownerGrants   string
	balances      string
	adjustments   string
	fundedBudgets string
}

type PostgresUsageLedger struct {
	pool      DBQuerier
	tables    usageTables
	forUpdate bool
}

func NewPostgresUsageLedger(pool DBQuerier, schema string) *PostgresUsageLedger {
	if schema == "" {
		schema = DefaultPlatformStateSchema
	}
	id := pgx.Identifier{schema}.Sanitize()
	return &PostgresUsageLedger{
		pool: pool,
		tables: usageTables{
			resets:        id + ".model_broker_allowance_resets",
			events:        id + ".model_broker_usage_events",
			spend:         id + ".model_broker_spend_periods",
			rate:          id + ".model_broker_rate_windows",
			ownerGrants:   id + ".model_broker_owner_grants",
			balances:      id + ".model_broker_balances",
			adjustments:   id + ".model_broker_balance_adjustments",
			fundedBudgets: id + ".model_broker_funded_budgets",
		},
	}
}

func NewRowLockedPostgresUsageLedger(pool DBQuerier, schema string) *PostgresUsageLedger {
	l := NewPostgresUsageLedger(pool, schema)
	l.forUpdate = true
	return l
}

func (l *PostgresUsageLedger) rowLockClause() string {
	if l.forUpdate {
		return " FOR UPDATE"
	}
	return ""
}

func (l *PostgresUsageLedger) Record(ctx context.Context, entry model.ModelBrokerUsageLedgerEntry) (bool, error) {
	if err := validateLedgerEntry(entry); err != nil {
		return false, err
	}
	type extPeriod struct {
		Period  model.ModelBrokerSpendPeriod `json:"period"`
		StartMs int64                        `json:"start_ms"`
	}
	type extFunded struct {
		LedgerKey   string         `json:"ledgerKey"`
		OwnerUID    string         `json:"ownerUid"`
		Binding     map[string]any `json:"binding"`
		ExpiresAtMs int64          `json:"expiresAtMs"`
	}
	periods := make([]extPeriod, len(entry.SpendPeriods))
	for i, sp := range entry.SpendPeriods {
		periods[i] = extPeriod{Period: sp.Period, StartMs: sp.StartMs}
	}
	var fundedExt *extFunded
	if entry.FundedBudget != nil {
		fundedExt = &extFunded{
			LedgerKey:   entry.FundedBudget.LedgerKey,
			OwnerUID:    entry.FundedBudget.OwnerUID,
			Binding:     entry.FundedBudget.Binding,
			ExpiresAtMs: entry.FundedBudget.ExpiresAtMs,
		}
	}
	extensions := struct {
		SpendPeriods []extPeriod `json:"spendPeriods"`
		BalanceOwner *string     `json:"balanceOwner"`
		Funded       *extFunded  `json:"funded"`
	}{
		SpendPeriods: periods,
		BalanceOwner: entry.BalanceDebitOwner,
		Funded:       fundedExt,
	}
	eventBytes, err := json.Marshal(entry.Event)
	if err != nil {
		return false, err
	}
	extBytes, err := json.Marshal(extensions)
	if err != nil {
		return false, err
	}

	sql := fmt.Sprintf(
		`WITH lock_keys AS (
		   SELECT pg_advisory_xact_lock(hashtextextended(lock_key, 0))
		     FROM (
		       SELECT 'spend:' || $2 AS lock_key
		        WHERE jsonb_array_length($9::jsonb -> 'spendPeriods') > 0
		       UNION ALL
		       SELECT 'balance:platform_balances/' || ($9::jsonb ->> 'balanceOwner') AS lock_key
		        WHERE ($9::jsonb ->> 'balanceOwner') IS NOT NULL
		       UNION ALL
		       SELECT 'funded:' || ($9::jsonb -> 'funded' ->> 'ledgerKey') AS lock_key
		        WHERE ($9::jsonb -> 'funded' ->> 'ledgerKey') IS NOT NULL
		       ORDER BY lock_key
		     ) AS keys_to_lock
		 ),
		 funded_check AS (
		   SELECT ledger_key
		     FROM %s
		    WHERE ($9::jsonb -> 'funded' ->> 'ledgerKey') IS NOT NULL
		      AND ledger_key = ($9::jsonb -> 'funded' ->> 'ledgerKey')
		      AND owner_uid = ($9::jsonb -> 'funded' ->> 'ownerUid')
		      AND binding = ($9::jsonb -> 'funded' -> 'binding')
		    FOR UPDATE
		 ),
		 existing_event AS (
		   SELECT event_id FROM %s WHERE event_id = $1
		 ),
		 recorded AS (
		   INSERT INTO %s (event_id, owner_key, created_at, expires_at, event)
		   SELECT $1, $2, $3::bigint, $4::bigint, $5::jsonb
		    WHERE (SELECT count(*) FROM lock_keys) >= 0
		      AND (($9::jsonb -> 'funded' ->> 'ledgerKey') IS NULL OR EXISTS (SELECT 1 FROM funded_check))
		   ON CONFLICT (event_id) DO NOTHING
		   RETURNING event_id
		 ),
		 added AS (
		   INSERT INTO %s AS current (owner_key, period, start_ms, request_count, total_tokens, cost_usd, charge_usd)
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
		   INSERT INTO %s AS current (owner_uid, balance_usd, updated_at)
		   SELECT ($9::jsonb ->> 'balanceOwner'), -$8::double precision, $3::bigint
		     FROM recorded
		    WHERE ($9::jsonb ->> 'balanceOwner') IS NOT NULL
		   ON CONFLICT (owner_uid) DO UPDATE SET
		     balance_usd = current.balance_usd - $8::double precision,
		     updated_at = GREATEST(current.updated_at, EXCLUDED.updated_at)
		 ),
		 funded_updated AS (
		   UPDATE %s AS current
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
		l.tables.fundedBudgets,
		l.tables.events,
		l.tables.events,
		l.tables.spend,
		l.tables.balances,
		l.tables.fundedBudgets,
	)

	var recorded, existed, fundedMatched int
	err = l.pool.QueryRow(ctx, sql,
		entry.EventID,
		entry.OwnerKey,
		entry.CreatedAt,
		entry.ExpiresAt,
		string(eventBytes),
		entry.TotalTokens,
		entry.CostUsd,
		entry.ChargeUsd,
		string(extBytes),
	).Scan(&recorded, &existed, &fundedMatched)
	if err != nil {
		return false, err
	}
	if entry.FundedBudget != nil && fundedMatched == 0 {
		return false, ErrFundedLedgerMismatch
	}
	return recorded == 1, nil
}

func (l *PostgresUsageLedger) ReadSpend(ctx context.Context, ownerKey string, period model.ModelBrokerSpendPeriod, startMs int64) (model.ModelBrokerSpendTotals, error) {
	sql := fmt.Sprintf(
		`SELECT request_count, total_tokens, cost_usd, charge_usd FROM %s
		  WHERE owner_key = $1 AND period = $2 AND start_ms = $3%s`,
		l.tables.spend,
		l.rowLockClause(),
	)
	var out model.ModelBrokerSpendTotals
	err := l.pool.QueryRow(ctx, sql, ownerKey, string(period), startMs).
		Scan(&out.RequestCount, &out.TotalTokens, &out.CostUsd, &out.ChargeUsd)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.ModelBrokerSpendTotals{}, nil
	}
	if err != nil {
		return model.ModelBrokerSpendTotals{}, err
	}
	return out, nil
}

func (l *PostgresUsageLedger) ReserveRequest(ctx context.Context, rateKey string, startMs int64) (int64, error) {
	if _, err := requireNonEmpty(rateKey, "rate key"); err != nil {
		return 0, err
	}
	if _, err := requireTime(startMs, "rate window start"); err != nil {
		return 0, err
	}
	sql := fmt.Sprintf(
		`INSERT INTO %s AS current (owner_key, start_ms, request_count) VALUES ($1, $2, 1)
		 ON CONFLICT (owner_key) DO UPDATE SET
		   request_count = CASE WHEN EXCLUDED.start_ms > current.start_ms THEN 1 ELSE current.request_count + 1 END,
		   start_ms = GREATEST(current.start_ms, EXCLUDED.start_ms)
		 RETURNING request_count`,
		l.tables.rate,
	)
	var count int64
	err := l.pool.QueryRow(ctx, sql, rateKey, startMs).Scan(&count)
	return count, err
}

func (l *PostgresUsageLedger) ReadBalance(ctx context.Context, ownerUID string) (float64, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return 0, err
	}
	sql := fmt.Sprintf(`SELECT balance_usd FROM %s WHERE owner_uid = $1%s`, l.tables.balances, l.rowLockClause())
	var balance float64
	err := l.pool.QueryRow(ctx, sql, ownerUID).Scan(&balance)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return balance, err
}

func (l *PostgresUsageLedger) AdjustBalance(ctx context.Context, input model.AdjustBalanceInput) (model.AdjustBalanceResult, error) {
	if _, err := requireNonEmpty(input.IdempotencyKey, "idempotency key"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if _, err := requireNonEmpty(input.OwnerUID, "owner uid"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if _, err := requireDelta(input.DeltaUsd, "delta"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if _, err := requireTime(input.NowMs, "adjustment time"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	sql := fmt.Sprintf(
		`WITH lock_balance AS (
		   SELECT pg_advisory_xact_lock(hashtextextended('balance:platform_balances/' || $2, 0))
		 ),
		 inserted AS (
		   INSERT INTO %s (idempotency_key, owner_uid, delta_usd, created_at)
		   SELECT $1, $2, $3::double precision, $4::bigint
		    WHERE (SELECT count(*) FROM lock_balance) >= 0
		   ON CONFLICT (idempotency_key) DO NOTHING
		   RETURNING idempotency_key
		 ),
		 updated AS (
		   INSERT INTO %s AS current (owner_uid, balance_usd, updated_at)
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
		     (SELECT balance_usd FROM %s WHERE owner_uid = $2),
		     0
		   ) AS balance_usd`,
		l.tables.adjustments,
		l.tables.balances,
		l.tables.balances,
	)
	var applied int
	var balance float64
	err := l.pool.QueryRow(ctx, sql, input.IdempotencyKey, input.OwnerUID, input.DeltaUsd, input.NowMs).
		Scan(&applied, &balance)
	if err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if applied == 0 {
		var existingOwner string
		var existingDelta float64
		checkSQL := fmt.Sprintf(
			`SELECT owner_uid, delta_usd, COALESCE((SELECT balance_usd FROM %s WHERE owner_uid = $2), 0) FROM %s WHERE idempotency_key = $1`,
			l.tables.balances,
			l.tables.adjustments,
		)
		if err := l.pool.QueryRow(ctx, checkSQL, input.IdempotencyKey, input.OwnerUID).Scan(&existingOwner, &existingDelta, &balance); err != nil {
			return model.AdjustBalanceResult{}, err
		}
		if existingOwner != input.OwnerUID || math.Abs(existingDelta-input.DeltaUsd) > 1e-12 {
			return model.AdjustBalanceResult{}, ErrBalanceAdjustmentConflict
		}
	}
	return model.AdjustBalanceResult{
		OwnerUID:   input.OwnerUID,
		BalanceUsd: balance,
		Applied:    applied == 1,
	}, nil
}

func scanFundedBudgetRow(row pgx.Row) (model.StoredFundedBudgetLedger, error) {
	var out model.StoredFundedBudgetLedger
	var bindingBytes []byte
	err := row.Scan(
		&out.LedgerKey,
		&out.OwnerUID,
		&bindingBytes,
		&out.ChargeUsd,
		&out.RequestCount,
		&out.TotalTokens,
		&out.UpdatedAt,
		&out.ExpiresAtMs, &out.ResetFloorUsd,
	)
	if err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	out.Binding = make(map[string]any)
	if len(bindingBytes) > 0 {
		if err := json.Unmarshal(bindingBytes, &out.Binding); err != nil {
			return model.StoredFundedBudgetLedger{}, err
		}
	}
	return out, nil
}

func (l *PostgresUsageLedger) ReadFundedBudgetLedger(ctx context.Context, ledgerKey string) (*model.StoredFundedBudgetLedger, error) {
	if _, err := requireNonEmpty(ledgerKey, "ledger key"); err != nil {
		return nil, err
	}
	sql := fmt.Sprintf(
		`SELECT ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at, reset_floor_usd
		   FROM %s WHERE ledger_key = $1%s`,
		l.tables.fundedBudgets,
		l.rowLockClause(),
	)
	out, err := scanFundedBudgetRow(l.pool.QueryRow(ctx, sql, ledgerKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (l *PostgresUsageLedger) UpsertFundedBudget(ctx context.Context, input model.UpsertFundedBudgetInput) (model.StoredFundedBudgetLedger, error) {
	if _, err := requireNonEmpty(input.LedgerKey, "ledger key"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	if _, err := requireNonEmpty(input.OwnerUID, "owner uid"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	binding, err := model.ValidateBindingRecord(input.Binding, "binding")
	if err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	if _, err := requireTime(input.ExpiresAtMs, "expiry"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	if _, err := requireTime(input.NowMs, "update time"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	bindingBytes, err := json.Marshal(binding)
	if err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	sql := fmt.Sprintf(
		`INSERT INTO %s AS current
		   (ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at)
		 VALUES ($1, $2, $3::jsonb, 0, 0, 0, $4::bigint, $5::bigint)
		 ON CONFLICT (ledger_key) DO UPDATE SET
		   updated_at = GREATEST(current.updated_at, EXCLUDED.updated_at),
		   expires_at = GREATEST(current.expires_at, EXCLUDED.expires_at)
		 WHERE current.owner_uid = EXCLUDED.owner_uid
		   AND current.binding = EXCLUDED.binding
		 RETURNING ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at, reset_floor_usd`,
		l.tables.fundedBudgets,
	)
	out, err := scanFundedBudgetRow(l.pool.QueryRow(ctx, sql, input.LedgerKey, input.OwnerUID, string(bindingBytes), input.NowMs, input.ExpiresAtMs))
	if errors.Is(err, pgx.ErrNoRows) {
		return model.StoredFundedBudgetLedger{}, &model.FundedBudgetConflictError{LedgerKey: input.LedgerKey}
	}
	return out, err
}

func (l *PostgresUsageLedger) PutOwnerGrant(ctx context.Context, ownerUID string, grant model.OwnerModelBrokerGrant, nowMs int64) (model.StoredOwnerGrant, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return model.StoredOwnerGrant{}, err
	}
	if _, err := requireTime(nowMs, "update time"); err != nil {
		return model.StoredOwnerGrant{}, err
	}
	grantBytes, err := json.Marshal(grant)
	if err != nil {
		return model.StoredOwnerGrant{}, err
	}
	sql := fmt.Sprintf(
		`INSERT INTO %s (owner_uid, grant_json, updated_at)
		 VALUES ($1, $2::jsonb, $3::bigint)
		 ON CONFLICT (owner_uid) DO UPDATE SET
		   grant_json = EXCLUDED.grant_json,
		   updated_at = EXCLUDED.updated_at
		 RETURNING owner_uid, grant_json, updated_at`,
		l.tables.ownerGrants,
	)
	var out model.StoredOwnerGrant
	var rawGrant []byte
	err = l.pool.QueryRow(ctx, sql, ownerUID, string(grantBytes), nowMs).Scan(&out.OwnerUID, &rawGrant, &out.UpdatedAt)
	if err != nil {
		return model.StoredOwnerGrant{}, err
	}
	if err := json.Unmarshal(rawGrant, &out.Grant); err != nil {
		return model.StoredOwnerGrant{}, err
	}
	return out, nil
}

func (l *PostgresUsageLedger) GetOwnerGrant(ctx context.Context, ownerUID string) (*model.StoredOwnerGrant, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return nil, err
	}
	sql := fmt.Sprintf(
		`SELECT owner_uid, grant_json, updated_at FROM %s WHERE owner_uid = $1`,
		l.tables.ownerGrants,
	)
	var out model.StoredOwnerGrant
	var rawGrant []byte
	err := l.pool.QueryRow(ctx, sql, ownerUID).Scan(&out.OwnerUID, &rawGrant, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rawGrant, &out.Grant); err != nil {
		return nil, err
	}
	return &out, nil
}

func (l *PostgresUsageLedger) DeleteOwnerGrant(ctx context.Context, ownerUID string) (bool, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return false, err
	}
	sql := fmt.Sprintf(`DELETE FROM %s WHERE owner_uid = $1 RETURNING owner_uid`, l.tables.ownerGrants)
	var deletedUID string
	err := l.pool.QueryRow(ctx, sql, ownerUID).Scan(&deletedUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (l *PostgresUsageLedger) ListUsageEvents(ctx context.Context, input model.ListUsageEventsInput) (model.ListUsageEventsResult, error) {
	afterSeq, limit, err := parseListInput(input)
	if err != nil {
		return model.ListUsageEventsResult{}, err
	}
	sql := fmt.Sprintf(
		`SELECT seq, event_id, owner_key, created_at, expires_at, event
		   FROM %s
		  WHERE seq > $1::bigint
		  ORDER BY seq ASC
		  LIMIT $2`,
		l.tables.events,
	)
	rows, err := l.pool.Query(ctx, sql, afterSeq, limit)
	if err != nil {
		return model.ListUsageEventsResult{}, err
	}
	defer rows.Close()

	items := make([]model.ModelBrokerUsageEventCursorItem, 0)
	for rows.Next() {
		var item model.ModelBrokerUsageEventCursorItem
		var eventBytes []byte
		if err := rows.Scan(&item.Seq, &item.EventID, &item.OwnerKey, &item.CreatedAt, &item.ExpiresAt, &eventBytes); err != nil {
			return model.ListUsageEventsResult{}, err
		}
		item.Event = make(map[string]any)
		if len(eventBytes) > 0 {
			if err := json.Unmarshal(eventBytes, &item.Event); err != nil {
				return model.ListUsageEventsResult{}, err
			}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return model.ListUsageEventsResult{}, err
	}
	nextSeq := afterSeq
	if len(items) > 0 {
		nextSeq = items[len(items)-1].Seq
	}
	return model.ListUsageEventsResult{
		Events:  items,
		NextSeq: nextSeq,
	}, nil
}

func (l *PostgresUsageLedger) ReadOwnerUsageSummary(ctx context.Context, ownerUID string, nowMs int64) (model.OwnerUsageSummary, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return model.OwnerUsageSummary{}, err
	}
	if _, err := requireTime(nowMs, "summary time"); err != nil {
		return model.OwnerUsageSummary{}, err
	}
	windowStartMs := model.UsageWindowStartMs(nowMs)
	weekStartMs := model.WeekWindowStartMs(nowMs)

	windowTotals, err := l.ReadSpend(ctx, ownerUID, model.PeriodWindow, windowStartMs)
	if err != nil {
		return model.OwnerUsageSummary{}, err
	}
	weekTotals, err := l.ReadSpend(ctx, ownerUID, model.PeriodWeek, weekStartMs)
	if err != nil {
		return model.OwnerUsageSummary{}, err
	}
	lifetimeSQL := fmt.Sprintf(
		`SELECT
		   count(*)::bigint AS request_count,
		   COALESCE(SUM(COALESCE((event ->> 'totalTokens')::bigint, 0)), 0)::bigint AS total_tokens,
		   COALESCE(SUM(COALESCE((event ->> 'costUsd')::double precision, 0)), 0) AS cost_usd,
		   COALESCE(SUM(COALESCE((event ->> 'chargeUsd')::double precision, 0)), 0) AS charge_usd
		 FROM %s
		 WHERE owner_key = $1`,
		l.tables.events,
	)
	var lifetime model.ModelBrokerSpendTotals
	err = l.pool.QueryRow(ctx, lifetimeSQL, ownerUID).
		Scan(&lifetime.RequestCount, &lifetime.TotalTokens, &lifetime.CostUsd, &lifetime.ChargeUsd)
	if err != nil {
		return model.OwnerUsageSummary{}, err
	}
	balanceUsd, err := l.ReadBalance(ctx, ownerUID)
	if err != nil {
		return model.OwnerUsageSummary{}, err
	}
	fundedSQL := fmt.Sprintf(
		`SELECT ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at, reset_floor_usd
		   FROM %s
		  WHERE owner_uid = $1 AND expires_at > $2::bigint
		  ORDER BY expires_at ASC, ledger_key ASC`,
		l.tables.fundedBudgets,
	)
	rows, err := l.pool.Query(ctx, fundedSQL, ownerUID, nowMs)
	if err != nil {
		return model.OwnerUsageSummary{}, err
	}
	defer rows.Close()
	activeFunded := make([]model.StoredFundedBudgetLedger, 0)
	for rows.Next() {
		item, err := scanFundedBudgetRow(rows)
		if err != nil {
			return model.OwnerUsageSummary{}, err
		}
		activeFunded = append(activeFunded, item)
	}
	if err := rows.Err(); err != nil {
		return model.OwnerUsageSummary{}, err
	}

	return model.OwnerUsageSummary{
		OwnerUID: ownerUID,
		NowMs:    nowMs,
		Window: model.WindowSpendSummary{
			StartMs:      windowStartMs,
			RequestCount: windowTotals.RequestCount,
			TotalTokens:  windowTotals.TotalTokens,
			CostUsd:      windowTotals.CostUsd,
			ChargeUsd:    windowTotals.ChargeUsd,
		},
		Week: model.WindowSpendSummary{
			StartMs:      weekStartMs,
			RequestCount: weekTotals.RequestCount,
			TotalTokens:  weekTotals.TotalTokens,
			CostUsd:      weekTotals.CostUsd,
			ChargeUsd:    weekTotals.ChargeUsd,
		},
		Lifetime:            lifetime,
		BalanceUsd:          balanceUsd,
		ActiveFundedBudgets: activeFunded,
	}, nil
}

type inMemoryAdjustment struct {
	ownerUID string
	deltaUsd float64
}

type InMemoryUsageLedger struct {
	resets         map[[2]string]resetRecord
	mu             sync.Mutex
	seqCounter     int64
	eventIDs       map[string]struct{}
	events         []model.ModelBrokerUsageEventCursorItem
	spendPeriods   map[string]inMemorySpendPeriod
	rateWindows    map[string]inMemoryRateWindow
	ownerGrants    map[string]model.StoredOwnerGrant
	balances       map[string]inMemoryBalance
	adjustmentKeys map[string]inMemoryAdjustment
	fundedBudgets  map[string]model.StoredFundedBudgetLedger
}

type inMemorySpendPeriod struct {
	startMs int64
	totals  model.ModelBrokerSpendTotals
}

type inMemoryRateWindow struct {
	startMs      int64
	requestCount int64
}

type inMemoryBalance struct {
	balanceUsd float64
	updatedAt  int64
}

func NewInMemoryUsageLedger() *InMemoryUsageLedger {
	return &InMemoryUsageLedger{
		resets:         make(map[[2]string]resetRecord),
		eventIDs:       make(map[string]struct{}),
		events:         make([]model.ModelBrokerUsageEventCursorItem, 0),
		spendPeriods:   make(map[string]inMemorySpendPeriod),
		rateWindows:    make(map[string]inMemoryRateWindow),
		ownerGrants:    make(map[string]model.StoredOwnerGrant),
		balances:       make(map[string]inMemoryBalance),
		adjustmentKeys: make(map[string]inMemoryAdjustment),
		fundedBudgets:  make(map[string]model.StoredFundedBudgetLedger),
	}
}

func (m *InMemoryUsageLedger) Record(_ context.Context, entry model.ModelBrokerUsageLedgerEntry) (bool, error) {
	if err := validateLedgerEntry(entry); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var matchedFunded *model.StoredFundedBudgetLedger
	if entry.FundedBudget != nil {
		existing, ok := m.fundedBudgets[entry.FundedBudget.LedgerKey]
		if !ok || existing.OwnerUID != entry.FundedBudget.OwnerUID || !model.BindingsEqual(existing.Binding, entry.FundedBudget.Binding) {
			return false, ErrFundedLedgerMismatch
		}
		matchedFunded = &existing
	}
	if _, exists := m.eventIDs[entry.EventID]; exists {
		return false, nil
	}
	m.eventIDs[entry.EventID] = struct{}{}
	m.seqCounter++
	clonedEvent := make(map[string]any, len(entry.Event))
	rawEv, err := json.Marshal(entry.Event)
	if err == nil {
		_ = json.Unmarshal(rawEv, &clonedEvent)
	}
	m.events = append(m.events, model.ModelBrokerUsageEventCursorItem{
		Seq:       m.seqCounter,
		EventID:   entry.EventID,
		OwnerKey:  entry.OwnerKey,
		CreatedAt: entry.CreatedAt,
		ExpiresAt: entry.ExpiresAt,
		Event:     clonedEvent,
	})
	for _, sp := range entry.SpendPeriods {
		key := entry.OwnerKey + "|" + string(sp.Period)
		existing, ok := m.spendPeriods[key]
		if ok && sp.StartMs < existing.startMs {
			continue
		}
		var base model.ModelBrokerSpendTotals
		if ok && existing.startMs == sp.StartMs {
			base = existing.totals
		}
		m.spendPeriods[key] = inMemorySpendPeriod{
			startMs: sp.StartMs,
			totals: model.ModelBrokerSpendTotals{
				RequestCount: base.RequestCount + 1,
				TotalTokens:  base.TotalTokens + entry.TotalTokens,
				CostUsd:      base.CostUsd + entry.CostUsd,
				ChargeUsd:    base.ChargeUsd + entry.ChargeUsd,
			},
		}
	}
	if entry.BalanceDebitOwner != nil {
		cur := m.balances[*entry.BalanceDebitOwner]
		updatedAt := cur.updatedAt
		if entry.CreatedAt > updatedAt {
			updatedAt = entry.CreatedAt
		}
		m.balances[*entry.BalanceDebitOwner] = inMemoryBalance{
			balanceUsd: cur.balanceUsd - entry.ChargeUsd,
			updatedAt:  updatedAt,
		}
	}
	if entry.FundedBudget != nil && matchedFunded != nil {
		updatedAt := matchedFunded.UpdatedAt
		if entry.CreatedAt > updatedAt {
			updatedAt = entry.CreatedAt
		}
		expiresAt := matchedFunded.ExpiresAtMs
		if entry.FundedBudget.ExpiresAtMs > expiresAt {
			expiresAt = entry.FundedBudget.ExpiresAtMs
		}
		m.fundedBudgets[entry.FundedBudget.LedgerKey] = model.StoredFundedBudgetLedger{
			LedgerKey:     matchedFunded.LedgerKey,
			ResetFloorUsd: matchedFunded.ResetFloorUsd,
			OwnerUID:      matchedFunded.OwnerUID,
			Binding:       matchedFunded.Binding,
			ChargeUsd:     matchedFunded.ChargeUsd + entry.ChargeUsd,
			RequestCount:  matchedFunded.RequestCount + 1,
			TotalTokens:   matchedFunded.TotalTokens + entry.TotalTokens,
			UpdatedAt:     updatedAt,
			ExpiresAtMs:   expiresAt,
		}
	}
	return true, nil
}

func (m *InMemoryUsageLedger) ReadSpend(_ context.Context, ownerKey string, period model.ModelBrokerSpendPeriod, startMs int64) (model.ModelBrokerSpendTotals, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.spendPeriods[ownerKey+"|"+string(period)]
	if ok && existing.startMs == startMs {
		return existing.totals, nil
	}
	return model.ModelBrokerSpendTotals{}, nil
}

func (m *InMemoryUsageLedger) ReserveRequest(_ context.Context, rateKey string, startMs int64) (int64, error) {
	if _, err := requireNonEmpty(rateKey, "rate key"); err != nil {
		return 0, err
	}
	if _, err := requireTime(startMs, "rate window start"); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rateWindows[rateKey]
	if !ok || startMs > cur.startMs {
		m.rateWindows[rateKey] = inMemoryRateWindow{startMs: startMs, requestCount: 1}
		return 1, nil
	}
	next := cur.requestCount + 1
	m.rateWindows[rateKey] = inMemoryRateWindow{startMs: cur.startMs, requestCount: next}
	return next, nil
}

func (m *InMemoryUsageLedger) ReadBalance(_ context.Context, ownerUID string) (float64, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.balances[ownerUID].balanceUsd, nil
}

func (m *InMemoryUsageLedger) AdjustBalance(_ context.Context, input model.AdjustBalanceInput) (model.AdjustBalanceResult, error) {
	if _, err := requireNonEmpty(input.IdempotencyKey, "idempotency key"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if _, err := requireNonEmpty(input.OwnerUID, "owner uid"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if _, err := requireDelta(input.DeltaUsd, "delta"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	if _, err := requireTime(input.NowMs, "adjustment time"); err != nil {
		return model.AdjustBalanceResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, exists := m.adjustmentKeys[input.IdempotencyKey]; exists {
		if existing.ownerUID != input.OwnerUID || math.Abs(existing.deltaUsd-input.DeltaUsd) > 1e-12 {
			return model.AdjustBalanceResult{}, ErrBalanceAdjustmentConflict
		}
		return model.AdjustBalanceResult{
			OwnerUID:   input.OwnerUID,
			BalanceUsd: m.balances[input.OwnerUID].balanceUsd,
			Applied:    false,
		}, nil
	}
	m.adjustmentKeys[input.IdempotencyKey] = inMemoryAdjustment{
		ownerUID: input.OwnerUID,
		deltaUsd: input.DeltaUsd,
	}
	cur := m.balances[input.OwnerUID]
	next := cur.balanceUsd + input.DeltaUsd
	updatedAt := cur.updatedAt
	if input.NowMs > updatedAt {
		updatedAt = input.NowMs
	}
	m.balances[input.OwnerUID] = inMemoryBalance{balanceUsd: next, updatedAt: updatedAt}
	return model.AdjustBalanceResult{
		OwnerUID:   input.OwnerUID,
		BalanceUsd: next,
		Applied:    true,
	}, nil
}

func (m *InMemoryUsageLedger) ReadFundedBudgetLedger(_ context.Context, ledgerKey string) (*model.StoredFundedBudgetLedger, error) {
	if _, err := requireNonEmpty(ledgerKey, "ledger key"); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.fundedBudgets[ledgerKey]
	if !ok {
		return nil, nil
	}
	copyItem := existing
	return &copyItem, nil
}

func (m *InMemoryUsageLedger) UpsertFundedBudget(_ context.Context, input model.UpsertFundedBudgetInput) (model.StoredFundedBudgetLedger, error) {
	if _, err := requireNonEmpty(input.LedgerKey, "ledger key"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	if _, err := requireNonEmpty(input.OwnerUID, "owner uid"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	binding, err := model.ValidateBindingRecord(input.Binding, "binding")
	if err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	if _, err := requireTime(input.ExpiresAtMs, "expiry"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	if _, err := requireTime(input.NowMs, "update time"); err != nil {
		return model.StoredFundedBudgetLedger{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.fundedBudgets[input.LedgerKey]
	if ok {
		if existing.OwnerUID != input.OwnerUID || !model.BindingsEqual(existing.Binding, binding) {
			return model.StoredFundedBudgetLedger{}, &model.FundedBudgetConflictError{LedgerKey: input.LedgerKey}
		}
		if input.NowMs > existing.UpdatedAt {
			existing.UpdatedAt = input.NowMs
		}
		if input.ExpiresAtMs > existing.ExpiresAtMs {
			existing.ExpiresAtMs = input.ExpiresAtMs
		}
		m.fundedBudgets[input.LedgerKey] = existing
		return existing, nil
	}
	created := model.StoredFundedBudgetLedger{
		LedgerKey:   input.LedgerKey,
		OwnerUID:    input.OwnerUID,
		Binding:     binding,
		UpdatedAt:   input.NowMs,
		ExpiresAtMs: input.ExpiresAtMs,
	}
	m.fundedBudgets[input.LedgerKey] = created
	return created, nil
}

func (m *InMemoryUsageLedger) PutOwnerGrant(_ context.Context, ownerUID string, grant model.OwnerModelBrokerGrant, nowMs int64) (model.StoredOwnerGrant, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return model.StoredOwnerGrant{}, err
	}
	if _, err := requireTime(nowMs, "update time"); err != nil {
		return model.StoredOwnerGrant{}, err
	}
	stored := model.StoredOwnerGrant{OwnerUID: ownerUID, Grant: grant, UpdatedAt: nowMs}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ownerGrants[ownerUID] = stored
	return stored, nil
}

func (m *InMemoryUsageLedger) GetOwnerGrant(_ context.Context, ownerUID string) (*model.StoredOwnerGrant, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.ownerGrants[ownerUID]
	if !ok {
		return nil, nil
	}
	copyVal := stored
	return &copyVal, nil
}

func (m *InMemoryUsageLedger) DeleteOwnerGrant(_ context.Context, ownerUID string) (bool, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.ownerGrants[ownerUID]
	delete(m.ownerGrants, ownerUID)
	return ok, nil
}

func (m *InMemoryUsageLedger) ListUsageEvents(_ context.Context, input model.ListUsageEventsInput) (model.ListUsageEventsResult, error) {
	afterSeq, limit, err := parseListInput(input)
	if err != nil {
		return model.ListUsageEventsResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]model.ModelBrokerUsageEventCursorItem, 0)
	for _, item := range m.events {
		if item.Seq > afterSeq {
			out = append(out, item)
			if len(out) >= limit {
				break
			}
		}
	}
	nextSeq := afterSeq
	if len(out) > 0 {
		nextSeq = out[len(out)-1].Seq
	}
	return model.ListUsageEventsResult{Events: out, NextSeq: nextSeq}, nil
}

func (m *InMemoryUsageLedger) ReadOwnerUsageSummary(_ context.Context, ownerUID string, nowMs int64) (model.OwnerUsageSummary, error) {
	if _, err := requireNonEmpty(ownerUID, "owner uid"); err != nil {
		return model.OwnerUsageSummary{}, err
	}
	if _, err := requireTime(nowMs, "summary time"); err != nil {
		return model.OwnerUsageSummary{}, err
	}
	windowStartMs := model.UsageWindowStartMs(nowMs)
	weekStartMs := model.WeekWindowStartMs(nowMs)
	m.mu.Lock()
	defer m.mu.Unlock()
	var winTotals, wkTotals model.ModelBrokerSpendTotals
	if w, ok := m.spendPeriods[ownerUID+"|window"]; ok && w.startMs == windowStartMs {
		winTotals = w.totals
	}
	if w, ok := m.spendPeriods[ownerUID+"|week"]; ok && w.startMs == weekStartMs {
		wkTotals = w.totals
	}
	var lifetime model.ModelBrokerSpendTotals
	for _, item := range m.events {
		if item.OwnerKey != ownerUID {
			continue
		}
		lifetime.RequestCount++
		if v, ok := model.AsFiniteFloat64(item.Event["totalTokens"]); ok {
			lifetime.TotalTokens += int64(v)
		}
		if v, ok := model.AsFiniteFloat64(item.Event["costUsd"]); ok {
			lifetime.CostUsd += v
		}
		if v, ok := model.AsFiniteFloat64(item.Event["chargeUsd"]); ok {
			lifetime.ChargeUsd += v
		}
	}
	activeFunded := make([]model.StoredFundedBudgetLedger, 0)
	for _, fb := range m.fundedBudgets {
		if fb.OwnerUID == ownerUID && fb.ExpiresAtMs > nowMs {
			activeFunded = append(activeFunded, fb)
		}
	}
	sort.Slice(activeFunded, func(i, j int) bool {
		if activeFunded[i].ExpiresAtMs != activeFunded[j].ExpiresAtMs {
			return activeFunded[i].ExpiresAtMs < activeFunded[j].ExpiresAtMs
		}
		return activeFunded[i].LedgerKey < activeFunded[j].LedgerKey
	})
	return model.OwnerUsageSummary{
		OwnerUID: ownerUID,
		NowMs:    nowMs,
		Window: model.WindowSpendSummary{
			StartMs:      windowStartMs,
			RequestCount: winTotals.RequestCount,
			TotalTokens:  winTotals.TotalTokens,
			CostUsd:      winTotals.CostUsd,
			ChargeUsd:    winTotals.ChargeUsd,
		},
		Week: model.WindowSpendSummary{
			StartMs:      weekStartMs,
			RequestCount: wkTotals.RequestCount,
			TotalTokens:  wkTotals.TotalTokens,
			CostUsd:      wkTotals.CostUsd,
			ChargeUsd:    wkTotals.ChargeUsd,
		},
		Lifetime:            lifetime,
		BalanceUsd:          m.balances[ownerUID].balanceUsd,
		ActiveFundedBudgets: activeFunded,
	}, nil
}
