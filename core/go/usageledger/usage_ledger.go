package usageledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultSchema              = "platform"
	WindowLengthHours          = 4
	ModelBrokerUsageWindowMs   = int64(WindowLengthHours) * 60 * 60 * 1000
	ModelBrokerWeekWindowMs    = 7 * 24 * 60 * 60 * 1000
	ModelBrokerRateWindowMs    = 60 * 1000
	DefaultUsageEventsLimit    = 100
	MaxUsageEventsLimit        = 1000
	fundedBudgetLedgerMismatch = "funded budget ledger missing or does not match its binding"
)

func UsageWindowStartMs(nowMs int64) int64 {
	return (nowMs / ModelBrokerUsageWindowMs) * ModelBrokerUsageWindowMs
}

func WeekWindowStartMs(nowMs int64) int64 {
	return (nowMs / ModelBrokerWeekWindowMs) * ModelBrokerWeekWindowMs
}

func RateWindowStartMs(nowMs int64) int64 {
	return (nowMs / ModelBrokerRateWindowMs) * ModelBrokerRateWindowMs
}

// SpendPercentUsed rounds down so that 100 always means the limit is reached.
func SpendPercentUsed(usedUSD, limitUSD float64) int {
	if usedUSD >= limitUSD || limitUSD <= 0 {
		return 100
	}
	// Float division can land just below a whole percent, such as 57.999... for 58.
	const tolerance = 1e-9
	return min(99, int(math.Floor(usedUSD/limitUSD*100+tolerance)))
}

type SpendPeriod string

const (
	SpendPeriodWindow SpendPeriod = "window"
	SpendPeriodWeek   SpendPeriod = "week"
)

type SpendTotals struct {
	RequestCount int64   `json:"requestCount"`
	TotalTokens  int64   `json:"totalTokens"`
	CostUsd      float64 `json:"costUsd"`
	ChargeUsd    float64 `json:"chargeUsd"`
}

type FundedBudgetCharge struct {
	LedgerKey   string         `json:"ledgerKey"`
	OwnerUID    string         `json:"ownerUid"`
	Binding     map[string]any `json:"binding"`
	ExpiresAtMs int64          `json:"expiresAtMs"`
}

type SpendPeriodEntry struct {
	Period  SpendPeriod `json:"period"`
	StartMs int64       `json:"startMs"`
}

type UsageLedgerEntry struct {
	EventID              string              `json:"eventId"`
	OwnerKey             string              `json:"ownerKey"`
	CreatedAt            int64               `json:"createdAt"`
	ExpiresAt            int64               `json:"expiresAt"`
	Event                map[string]any      `json:"event"`
	TotalTokens          int64               `json:"totalTokens"`
	CostUsd              float64             `json:"costUsd"`
	ChargeUsd            float64             `json:"chargeUsd"`
	SpendPeriods         []SpendPeriodEntry  `json:"spendPeriods"`
	BalanceDebitOwnerUID *string             `json:"balanceDebitOwnerUid,omitempty"`
	FundedBudget         *FundedBudgetCharge `json:"fundedBudget,omitempty"`
}

type AdjustBalanceInput struct {
	IdempotencyKey string
	OwnerUID       string
	DeltaUsd       float64
	NowMs          int64
}

type AdjustBalanceResult struct {
	OwnerUID   string  `json:"ownerUid"`
	BalanceUsd float64 `json:"balanceUsd"`
	Applied    bool    `json:"applied"`
}

type StoredFundedBudgetLedger struct {
	ResetFloorUsd float64        `json:"resetFloorUsd,omitempty"`
	LedgerKey     string         `json:"ledgerKey"`
	OwnerUID      string         `json:"ownerUid"`
	Binding       map[string]any `json:"binding"`
	ChargeUsd     float64        `json:"chargeUsd"`
	RequestCount  int64          `json:"requestCount"`
	TotalTokens   int64          `json:"totalTokens"`
	UpdatedAt     int64          `json:"updatedAt"`
	ExpiresAtMs   int64          `json:"expiresAtMs"`
}

type UpsertFundedBudgetInput struct {
	LedgerKey   string
	OwnerUID    string
	Binding     map[string]any
	ExpiresAtMs int64
	NowMs       int64
}

type StoredOwnerGrant struct {
	OwnerUID  string         `json:"ownerUid"`
	Grant     map[string]any `json:"grant"`
	UpdatedAt int64          `json:"updatedAt"`
}

type UsageEventCursorItem struct {
	Seq       int64          `json:"seq"`
	EventID   string         `json:"eventId"`
	OwnerKey  string         `json:"ownerKey"`
	CreatedAt int64          `json:"createdAt"`
	ExpiresAt int64          `json:"expiresAt"`
	Event     map[string]any `json:"event"`
}

type ListUsageEventsInput struct {
	AfterSeq int64
	Limit    int
}

type ListUsageEventsResult struct {
	Events  []UsageEventCursorItem `json:"events"`
	NextSeq int64                  `json:"nextSeq"`
}

type WindowedSpendSummary struct {
	StartMs      int64   `json:"startMs"`
	RequestCount int64   `json:"requestCount"`
	TotalTokens  int64   `json:"totalTokens"`
	CostUsd      float64 `json:"costUsd"`
	ChargeUsd    float64 `json:"chargeUsd"`
}

type OwnerUsageSummary struct {
	OwnerUID            string                     `json:"ownerUid"`
	NowMs               int64                      `json:"nowMs"`
	Window              WindowedSpendSummary       `json:"window"`
	Week                WindowedSpendSummary       `json:"week"`
	Lifetime            SpendTotals                `json:"lifetime"`
	BalanceUsd          float64                    `json:"balanceUsd"`
	ActiveFundedBudgets []StoredFundedBudgetLedger `json:"activeFundedBudgets"`
}

type FundedBudgetConflictError struct {
	LedgerKey string
}

func (e *FundedBudgetConflictError) Error() string {
	b, _ := json.Marshal(e.LedgerKey)
	return fmt.Sprintf("funded budget ledger %s already exists with a different owner or binding", string(b))
}

type usageTables struct {
	events        string
	spend         string
	rate          string
	ownerGrants   string
	balances      string
	adjustments   string
	fundedBudgets string
}

type PostgresUsageLedger struct {
	pool        *pgxpool.Pool
	schemaIdent string
	tables      usageTables
}

func NewPostgresUsageLedger(pool *pgxpool.Pool, schema ...string) *PostgresUsageLedger {
	s := DefaultSchema
	if len(schema) > 0 && schema[0] != "" {
		s = schema[0]
	}
	ident := pgx.Identifier{s}.Sanitize()
	return &PostgresUsageLedger{
		pool:        pool,
		schemaIdent: ident,
		tables: usageTables{
			events:        ident + ".model_broker_usage_events",
			spend:         ident + ".model_broker_spend_periods",
			rate:          ident + ".model_broker_rate_windows",
			ownerGrants:   ident + ".model_broker_owner_grants",
			balances:      ident + ".model_broker_balances",
			adjustments:   ident + ".model_broker_balance_adjustments",
			fundedBudgets: ident + ".model_broker_funded_budgets",
		},
	}
}

func (l *PostgresUsageLedger) EnsureSchema(ctx context.Context) error {
	stmts := []string{
		fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", l.schemaIdent),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			event_id text PRIMARY KEY CHECK (event_id <> ''),
			owner_key text NOT NULL CHECK (owner_key <> ''),
			created_at bigint NOT NULL,
			expires_at bigint NOT NULL,
			event jsonb NOT NULL CHECK (jsonb_typeof(event) = 'object'),
			seq BIGSERIAL NOT NULL
		)`, l.tables.events),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS model_broker_usage_events_expiry_idx ON %s (expires_at)", l.tables.events),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS model_broker_usage_events_seq_idx ON %s (seq)", l.tables.events),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS model_broker_usage_events_owner_idx ON %s (owner_key)", l.tables.events),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			owner_key text NOT NULL CHECK (owner_key <> ''),
			period text NOT NULL CHECK (period IN ('window', 'week')),
			start_ms bigint NOT NULL,
			request_count bigint NOT NULL CHECK (request_count > 0),
			total_tokens bigint NOT NULL CHECK (total_tokens >= 0),
			cost_usd double precision NOT NULL CHECK (cost_usd >= 0),
			charge_usd double precision NOT NULL CHECK (charge_usd >= 0),
			PRIMARY KEY (owner_key, period)
		)`, l.tables.spend),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			owner_key text PRIMARY KEY CHECK (owner_key <> ''),
			start_ms bigint NOT NULL,
			request_count integer NOT NULL CHECK (request_count > 0)
		)`, l.tables.rate),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			owner_uid text PRIMARY KEY CHECK (owner_uid <> ''),
			grant_json jsonb NOT NULL CHECK (jsonb_typeof(grant_json) = 'object'),
			updated_at bigint NOT NULL
		)`, l.tables.ownerGrants),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			owner_uid text PRIMARY KEY CHECK (owner_uid <> ''),
			balance_usd double precision NOT NULL,
			updated_at bigint NOT NULL
		)`, l.tables.balances),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			idempotency_key text PRIMARY KEY CHECK (idempotency_key <> ''),
			owner_uid text NOT NULL CHECK (owner_uid <> ''),
			delta_usd double precision NOT NULL,
			created_at bigint NOT NULL
		)`, l.tables.adjustments),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS model_broker_balance_adjustments_owner_idx ON %s (owner_uid)", l.tables.adjustments),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			ledger_key text PRIMARY KEY CHECK (ledger_key <> ''),
			owner_uid text NOT NULL CHECK (owner_uid <> ''),
			binding jsonb NOT NULL CHECK (jsonb_typeof(binding) = 'object'),
			charge_usd double precision NOT NULL DEFAULT 0 CHECK (charge_usd >= 0),
			request_count bigint NOT NULL DEFAULT 0 CHECK (request_count >= 0),
			total_tokens bigint NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),
			updated_at bigint NOT NULL,
			expires_at bigint NOT NULL
		)`, l.tables.fundedBudgets),
		fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS reset_floor_usd double precision NOT NULL DEFAULT 0 CHECK (reset_floor_usd >= 0)", l.tables.fundedBudgets),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS model_broker_funded_budgets_owner_idx ON %s (owner_uid)", l.tables.fundedBudgets),
	}
	for _, stmt := range stmts {
		if _, err := l.pool.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func requireKey(val, field string) (string, error) {
	if val == "" {
		return "", fmt.Errorf("model broker usage entry has an invalid %s", field)
	}
	return val, nil
}

func requireTime(val int64, field string) (int64, error) {
	if val < 0 {
		return 0, fmt.Errorf("model broker usage entry has an invalid %s", field)
	}
	return val, nil
}

func requireAmount(val float64, field string) (float64, error) {
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, fmt.Errorf("model broker usage entry has an invalid %s", field)
	}
	return val, nil
}

func requireDelta(val float64, field string) (float64, error) {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("model broker usage entry has an invalid %s", field)
	}
	return val, nil
}

func validateBinding(binding map[string]any) (map[string]any, error) {
	if binding == nil {
		return nil, errors.New("model broker usage entry has an invalid binding")
	}
	out := make(map[string]any, len(binding))
	for k, v := range binding {
		switch typed := v.(type) {
		case string:
			out[k] = typed
		case int:
			out[k] = float64(typed)
		case int64:
			out[k] = float64(typed)
		case float64:
			if math.IsNaN(typed) || math.IsInf(typed, 0) {
				return nil, errors.New("model broker usage entry has an invalid binding")
			}
			out[k] = typed
		default:
			return nil, errors.New("model broker usage entry has an invalid binding")
		}
	}
	return out, nil
}

func validateEntry(entry UsageLedgerEntry) error {
	if _, err := requireKey(entry.EventID, "event id"); err != nil {
		return err
	}
	if _, err := requireKey(entry.OwnerKey, "owner key"); err != nil {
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
		return errors.New("model broker usage entry has an invalid event")
	}
	for _, sp := range entry.SpendPeriods {
		if sp.Period != SpendPeriodWindow && sp.Period != SpendPeriodWeek {
			return errors.New("model broker usage entry has an invalid spend period")
		}
		if _, err := requireTime(sp.StartMs, "spend period start"); err != nil {
			return err
		}
	}
	if entry.BalanceDebitOwnerUID != nil {
		if _, err := requireKey(*entry.BalanceDebitOwnerUID, "balance debit owner uid"); err != nil {
			return err
		}
	}
	if entry.FundedBudget != nil {
		if _, err := requireKey(entry.FundedBudget.LedgerKey, "funded budget ledger key"); err != nil {
			return err
		}
		if _, err := requireKey(entry.FundedBudget.OwnerUID, "funded budget owner uid"); err != nil {
			return err
		}
		if _, err := validateBinding(entry.FundedBudget.Binding); err != nil {
			return err
		}
		if _, err := requireTime(entry.FundedBudget.ExpiresAtMs, "funded budget expiry"); err != nil {
			return err
		}
	}
	return nil
}

func (l *PostgresUsageLedger) Record(ctx context.Context, entry UsageLedgerEntry) (bool, error) {
	if err := validateEntry(entry); err != nil {
		return false, err
	}
	type extSpendPeriod struct {
		Period  SpendPeriod `json:"period"`
		StartMs int64       `json:"start_ms"`
	}
	periods := make([]extSpendPeriod, len(entry.SpendPeriods))
	for i, sp := range entry.SpendPeriods {
		periods[i] = extSpendPeriod{Period: sp.Period, StartMs: sp.StartMs}
	}
	var fundedExt any
	if entry.FundedBudget != nil {
		fundedExt = map[string]any{
			"ledgerKey":   entry.FundedBudget.LedgerKey,
			"ownerUid":    entry.FundedBudget.OwnerUID,
			"binding":     entry.FundedBudget.Binding,
			"expiresAtMs": entry.FundedBudget.ExpiresAtMs,
		}
	}
	ext := map[string]any{
		"spendPeriods": periods,
		"balanceOwner": entry.BalanceDebitOwnerUID,
		"funded":       fundedExt,
	}
	eventJSON, err := json.Marshal(entry.Event)
	if err != nil {
		return false, err
	}
	extJSON, err := json.Marshal(ext)
	if err != nil {
		return false, err
	}

	sqlText := fmt.Sprintf(`WITH funded_check AS (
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
        WHERE ($9::jsonb -> 'funded' ->> 'ledgerKey') IS NULL OR EXISTS (SELECT 1 FROM funded_check)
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
		l.tables.fundedBudgets, l.tables.events, l.tables.events, l.tables.spend, l.tables.balances, l.tables.fundedBudgets,
	)

	var recorded, existed, fundedMatched int
	err = l.pool.QueryRow(
		ctx, sqlText,
		entry.EventID, entry.OwnerKey, entry.CreatedAt, entry.ExpiresAt, string(eventJSON),
		entry.TotalTokens, entry.CostUsd, entry.ChargeUsd, string(extJSON),
	).Scan(&recorded, &existed, &fundedMatched)
	if err != nil {
		return false, err
	}
	if entry.FundedBudget != nil && recorded == 0 && existed == 0 && fundedMatched == 0 {
		return false, errors.New(fundedBudgetLedgerMismatch)
	}
	return recorded == 1, nil
}

func (l *PostgresUsageLedger) ReadSpend(ctx context.Context, ownerKey string, period SpendPeriod, startMs int64) (SpendTotals, error) {
	var totals SpendTotals
	err := l.pool.QueryRow(
		ctx,
		fmt.Sprintf("SELECT request_count, total_tokens, cost_usd, charge_usd FROM %s WHERE owner_key = $1 AND period = $2 AND start_ms = $3", l.tables.spend),
		ownerKey, string(period), startMs,
	).Scan(&totals.RequestCount, &totals.TotalTokens, &totals.CostUsd, &totals.ChargeUsd)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SpendTotals{}, nil
		}
		return SpendTotals{}, err
	}
	return totals, nil
}

func (l *PostgresUsageLedger) ReserveRequest(ctx context.Context, rateKey string, startMs int64) (int, error) {
	key, err := requireKey(rateKey, "rate key")
	if err != nil {
		return 0, err
	}
	start, err := requireTime(startMs, "rate window start")
	if err != nil {
		return 0, err
	}
	var count int
	err = l.pool.QueryRow(
		ctx,
		fmt.Sprintf(`INSERT INTO %s AS current (owner_key, start_ms, request_count) VALUES ($1, $2, 1)
         ON CONFLICT (owner_key) DO UPDATE SET
           request_count = CASE WHEN EXCLUDED.start_ms > current.start_ms THEN 1 ELSE current.request_count + 1 END,
           start_ms = GREATEST(current.start_ms, EXCLUDED.start_ms)
         RETURNING request_count`, l.tables.rate),
		key, start,
	).Scan(&count)
	return count, err
}

func (l *PostgresUsageLedger) ReadBalance(ctx context.Context, ownerUID string) (float64, error) {
	uid, err := requireKey(ownerUID, "owner uid")
	if err != nil {
		return 0, err
	}
	var balance float64
	err = l.pool.QueryRow(ctx, fmt.Sprintf("SELECT balance_usd FROM %s WHERE owner_uid = $1", l.tables.balances), uid).Scan(&balance)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return balance, nil
}

func (l *PostgresUsageLedger) AdjustBalance(ctx context.Context, input AdjustBalanceInput) (AdjustBalanceResult, error) {
	idemp, err := requireKey(input.IdempotencyKey, "idempotency key")
	if err != nil {
		return AdjustBalanceResult{}, err
	}
	uid, err := requireKey(input.OwnerUID, "owner uid")
	if err != nil {
		return AdjustBalanceResult{}, err
	}
	delta, err := requireDelta(input.DeltaUsd, "delta")
	if err != nil {
		return AdjustBalanceResult{}, err
	}
	nowMs, err := requireTime(input.NowMs, "adjustment time")
	if err != nil {
		return AdjustBalanceResult{}, err
	}
	sqlText := fmt.Sprintf(`WITH inserted AS (
       INSERT INTO %s (idempotency_key, owner_uid, delta_usd, created_at)
       VALUES ($1, $2, $3::double precision, $4::bigint)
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
		l.tables.adjustments, l.tables.balances, l.tables.balances,
	)
	var applied int
	var balance float64
	err = l.pool.QueryRow(ctx, sqlText, idemp, uid, delta, nowMs).Scan(&applied, &balance)
	if err != nil {
		return AdjustBalanceResult{}, err
	}
	return AdjustBalanceResult{
		OwnerUID:   uid,
		BalanceUsd: balance,
		Applied:    applied == 1,
	}, nil
}

func scanFundedBudgetRow(row pgx.Row) (StoredFundedBudgetLedger, error) {
	var item StoredFundedBudgetLedger
	var bindingBytes []byte
	err := row.Scan(
		&item.LedgerKey, &item.OwnerUID, &bindingBytes,
		&item.ChargeUsd, &item.RequestCount, &item.TotalTokens, &item.UpdatedAt, &item.ExpiresAtMs, &item.ResetFloorUsd,
	)
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	if err := json.Unmarshal(bindingBytes, &item.Binding); err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	return item, nil
}

func (l *PostgresUsageLedger) ReadFundedBudgetLedger(ctx context.Context, ledgerKey string) (*StoredFundedBudgetLedger, error) {
	key, err := requireKey(ledgerKey, "ledger key")
	if err != nil {
		return nil, err
	}
	row := l.pool.QueryRow(
		ctx,
		fmt.Sprintf("SELECT ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at, reset_floor_usd FROM %s WHERE ledger_key = $1", l.tables.fundedBudgets),
		key,
	)
	item, err := scanFundedBudgetRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

func (l *PostgresUsageLedger) UpsertFundedBudgetLedger(ctx context.Context, input UpsertFundedBudgetInput) (StoredFundedBudgetLedger, error) {
	ledgerKey, err := requireKey(input.LedgerKey, "ledger key")
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	ownerUID, err := requireKey(input.OwnerUID, "owner uid")
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	binding, err := validateBinding(input.Binding)
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	expiresAtMs, err := requireTime(input.ExpiresAtMs, "expiry")
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	nowMs, err := requireTime(input.NowMs, "update time")
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	bindingJSON, err := json.Marshal(binding)
	if err != nil {
		return StoredFundedBudgetLedger{}, err
	}
	row := l.pool.QueryRow(
		ctx,
		fmt.Sprintf(`INSERT INTO %s AS current
       (ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at)
     VALUES ($1, $2, $3::jsonb, 0, 0, 0, $4::bigint, $5::bigint)
     ON CONFLICT (ledger_key) DO UPDATE SET
       updated_at = GREATEST(current.updated_at, EXCLUDED.updated_at),
       expires_at = GREATEST(current.expires_at, EXCLUDED.expires_at)
     WHERE current.owner_uid = EXCLUDED.owner_uid
       AND current.binding = EXCLUDED.binding
     RETURNING ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at, reset_floor_usd`, l.tables.fundedBudgets),
		ledgerKey, ownerUID, string(bindingJSON), nowMs, expiresAtMs,
	)
	item, err := scanFundedBudgetRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredFundedBudgetLedger{}, &FundedBudgetConflictError{LedgerKey: ledgerKey}
		}
		return StoredFundedBudgetLedger{}, err
	}
	return item, nil
}

func (l *PostgresUsageLedger) WriteOwnerGrant(ctx context.Context, ownerUID string, grant map[string]any, nowMs int64) (StoredOwnerGrant, error) {
	uid, err := requireKey(ownerUID, "owner uid")
	if err != nil {
		return StoredOwnerGrant{}, err
	}
	if grant == nil {
		return StoredOwnerGrant{}, errors.New("model broker usage entry has an invalid grant")
	}
	updatedAt, err := requireTime(nowMs, "update time")
	if err != nil {
		return StoredOwnerGrant{}, err
	}
	grantJSON, err := json.Marshal(grant)
	if err != nil {
		return StoredOwnerGrant{}, err
	}
	var res StoredOwnerGrant
	var outJSON []byte
	err = l.pool.QueryRow(
		ctx,
		fmt.Sprintf(`INSERT INTO %s (owner_uid, grant_json, updated_at)
     VALUES ($1, $2::jsonb, $3::bigint)
     ON CONFLICT (owner_uid) DO UPDATE SET
       grant_json = EXCLUDED.grant_json,
       updated_at = EXCLUDED.updated_at
     RETURNING owner_uid, grant_json, updated_at`, l.tables.ownerGrants),
		uid, string(grantJSON), updatedAt,
	).Scan(&res.OwnerUID, &outJSON, &res.UpdatedAt)
	if err != nil {
		return StoredOwnerGrant{}, err
	}
	if err := json.Unmarshal(outJSON, &res.Grant); err != nil {
		return StoredOwnerGrant{}, err
	}
	return res, nil
}

func (l *PostgresUsageLedger) ReadOwnerGrant(ctx context.Context, ownerUID string) (*StoredOwnerGrant, error) {
	uid, err := requireKey(ownerUID, "owner uid")
	if err != nil {
		return nil, err
	}
	var res StoredOwnerGrant
	var outJSON []byte
	err = l.pool.QueryRow(
		ctx,
		fmt.Sprintf("SELECT owner_uid, grant_json, updated_at FROM %s WHERE owner_uid = $1", l.tables.ownerGrants),
		uid,
	).Scan(&res.OwnerUID, &outJSON, &res.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(outJSON, &res.Grant); err != nil {
		return nil, err
	}
	return &res, nil
}

func (l *PostgresUsageLedger) DeleteOwnerGrant(ctx context.Context, ownerUID string) (bool, error) {
	uid, err := requireKey(ownerUID, "owner uid")
	if err != nil {
		return false, err
	}
	tag, err := l.pool.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE owner_uid = $1", l.tables.ownerGrants), uid)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (l *PostgresUsageLedger) ListUsageEvents(ctx context.Context, input ListUsageEventsInput) (ListUsageEventsResult, error) {
	afterSeq := input.AfterSeq
	if afterSeq < 0 {
		return ListUsageEventsResult{}, errors.New("model broker usage entry has an invalid afterSeq")
	}
	limit := input.Limit
	if limit == 0 {
		limit = DefaultUsageEventsLimit
	}
	if limit < 1 || limit > MaxUsageEventsLimit {
		return ListUsageEventsResult{}, errors.New("model broker usage entry has an invalid limit")
	}
	rows, err := l.pool.Query(
		ctx,
		fmt.Sprintf("SELECT seq, event_id, owner_key, created_at, expires_at, event FROM %s WHERE seq > $1::bigint ORDER BY seq ASC LIMIT $2", l.tables.events),
		afterSeq, limit,
	)
	if err != nil {
		return ListUsageEventsResult{}, err
	}
	defer rows.Close()
	events := []UsageEventCursorItem{}
	for rows.Next() {
		var item UsageEventCursorItem
		var eventBytes []byte
		if err := rows.Scan(&item.Seq, &item.EventID, &item.OwnerKey, &item.CreatedAt, &item.ExpiresAt, &eventBytes); err != nil {
			return ListUsageEventsResult{}, err
		}
		if err := json.Unmarshal(eventBytes, &item.Event); err != nil {
			return ListUsageEventsResult{}, err
		}
		events = append(events, item)
	}
	if err := rows.Err(); err != nil {
		return ListUsageEventsResult{}, err
	}
	nextSeq := afterSeq
	if len(events) > 0 {
		nextSeq = events[len(events)-1].Seq
	}
	return ListUsageEventsResult{Events: events, NextSeq: nextSeq}, nil
}

func (l *PostgresUsageLedger) ReadOwnerUsageSummary(ctx context.Context, ownerUID string, nowMs int64) (OwnerUsageSummary, error) {
	uid, err := requireKey(ownerUID, "owner uid")
	if err != nil {
		return OwnerUsageSummary{}, err
	}
	now, err := requireTime(nowMs, "summary time")
	if err != nil {
		return OwnerUsageSummary{}, err
	}
	winStart := UsageWindowStartMs(now)
	weekStart := WeekWindowStartMs(now)

	winTotals, err := l.ReadSpend(ctx, uid, SpendPeriodWindow, winStart)
	if err != nil {
		return OwnerUsageSummary{}, err
	}
	weekTotals, err := l.ReadSpend(ctx, uid, SpendPeriodWeek, weekStart)
	if err != nil {
		return OwnerUsageSummary{}, err
	}

	var lifetime SpendTotals
	err = l.pool.QueryRow(
		ctx,
		fmt.Sprintf(`SELECT
         count(*)::bigint AS request_count,
         COALESCE(SUM(COALESCE((event ->> 'totalTokens')::bigint, 0)), 0)::bigint AS total_tokens,
         COALESCE(SUM(COALESCE((event ->> 'costUsd')::double precision, 0)), 0) AS cost_usd,
         COALESCE(SUM(COALESCE((event ->> 'chargeUsd')::double precision, 0)), 0) AS charge_usd
       FROM %s
       WHERE owner_key = $1`, l.tables.events),
		uid,
	).Scan(&lifetime.RequestCount, &lifetime.TotalTokens, &lifetime.CostUsd, &lifetime.ChargeUsd)
	if err != nil {
		return OwnerUsageSummary{}, err
	}

	balance, err := l.ReadBalance(ctx, uid)
	if err != nil {
		return OwnerUsageSummary{}, err
	}

	fRows, err := l.pool.Query(
		ctx,
		fmt.Sprintf("SELECT ledger_key, owner_uid, binding, charge_usd, request_count, total_tokens, updated_at, expires_at, reset_floor_usd FROM %s WHERE owner_uid = $1 AND expires_at > $2::bigint ORDER BY expires_at ASC, ledger_key ASC", l.tables.fundedBudgets),
		uid, now,
	)
	if err != nil {
		return OwnerUsageSummary{}, err
	}
	defer fRows.Close()
	activeFunded := []StoredFundedBudgetLedger{}
	for fRows.Next() {
		item, err := scanFundedBudgetRow(fRows)
		if err != nil {
			return OwnerUsageSummary{}, err
		}
		activeFunded = append(activeFunded, item)
	}
	if err := fRows.Err(); err != nil {
		return OwnerUsageSummary{}, err
	}

	return OwnerUsageSummary{
		OwnerUID: uid,
		NowMs:    now,
		Window: WindowedSpendSummary{
			StartMs:      winStart,
			RequestCount: winTotals.RequestCount,
			TotalTokens:  winTotals.TotalTokens,
			CostUsd:      winTotals.CostUsd,
			ChargeUsd:    winTotals.ChargeUsd,
		},
		Week: WindowedSpendSummary{
			StartMs:      weekStart,
			RequestCount: weekTotals.RequestCount,
			TotalTokens:  weekTotals.TotalTokens,
			CostUsd:      weekTotals.CostUsd,
			ChargeUsd:    weekTotals.ChargeUsd,
		},
		Lifetime:            lifetime,
		BalanceUsd:          balance,
		ActiveFundedBudgets: activeFunded,
	}, nil
}

var _ = reflect.DeepEqual
