package pgstore

import (
	"context"
	"errors"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

var ErrResetConflict = errors.New("allowance terms changed or request already used")

type ResetTerms struct {
	RequestID string  `json:"requestId"`
	Actor     string  `json:"actor"`
	Rail      string  `json:"rail"`
	Window    float64 `json:"windowUsd"`
	Week      float64 `json:"weekUsd"`
	LedgerKey string  `json:"ledgerKey"`
}
type Receipt struct {
	Canceled     bool    `json:"canceled,omitempty"`
	ResetAt      int64   `json:"resetAtMs"`
	WindowCharge float64 `json:"previousWindowChargeUsd"`
	WeekCharge   float64 `json:"previousWeekChargeUsd"`
	Spent        float64 `json:"trialSpendUsd"`
	PreviousCap  float64 `json:"previousCapUsd"`
	Cap          float64 `json:"capUsd"`
}
type resetRecord struct {
	Terms  ResetTerms
	Result Receipt
}

func (r resetRecord) replay(t ResetTerms) (Receipt, error) {
	if r.Result.Canceled {
		return Receipt{}, ErrResetConflict
	}
	return r.resolve(t)
}

func (r resetRecord) resolve(t ResetTerms) (Receipt, error) {
	if r.Result.Canceled {
		t = cancellationTerms(t)
	}
	if r.Terms != t {
		return Receipt{}, ErrResetConflict
	}
	return r.Result, nil
}

// The original ID remains in the owner/request primary key. Leave its
// redundant JSON copy empty on cancellations so older Brokers, which
// compare terms but ignore the canceled flag, always reject replay.
func cancellationTerms(t ResetTerms) ResetTerms {
	t.RequestID = ""
	return t
}

func planReset(uid string, t ResetTerms, grant model.OwnerModelBrokerGrant, ledger *model.StoredFundedBudgetLedger, now int64) (Receipt, error) {
	r := Receipt{ResetAt: now}
	if t.Actor == "" || t.RequestID == "" || t.Rail != grant.Rail {
		return Receipt{}, ErrResetConflict
	}
	switch t.Rail {
	case "prepaid_balance", "spend_window":
		l := grant.Limits
		if t.Window <= 0 || t.Week <= 0 || l.SpendWindowUsd == nil || l.SpendWeekUsd == nil || *l.SpendWindowUsd != t.Window || *l.SpendWeekUsd != t.Week || t.LedgerKey != "" || grant.FundedBudget != nil || t.Rail == "prepaid_balance" && !grant.Policy.HouseFallback {
			return Receipt{}, ErrResetConflict
		}
	case "funded_budget":
		b := grant.FundedBudget
		if b == nil || b.OwnerUID != uid || t.LedgerKey == "" || t.LedgerKey != b.LedgerKey || now >= b.ExpiresAtMs || ledger == nil || ledger.OwnerUID != uid || !model.BindingsEqual(ledger.Binding, b.LedgerBinding) || ledger.ChargeUsd >= b.HardCapUsd {
			return Receipt{}, ErrResetConflict
		}
		today, _ := b.Cap(now, 0)
		r.PreviousCap, _ = b.Cap(now, ledger.ResetFloorUsd)
		r.Spent = ledger.ChargeUsd
		r.Cap = math.Min(b.HardCapUsd, math.Max(r.PreviousCap, r.Spent+today))
	default:
		return Receipt{}, ErrResetConflict
	}
	return r, nil
}

// Receipt lookup never creates a reset, even if the current grant matches.
func (m *InMemoryUsageLedger) ReadAllowanceReset(_ context.Context, uid string, t ResetTerms) (Receipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.resets[[2]string{uid, t.RequestID}]
	if !ok {
		return Receipt{}, ErrResetConflict
	}
	return old.replay(t)
}

func (l *PostgresUsageLedger) resetRecord(ctx context.Context, db DBQuerier, uid, id string) (resetRecord, error) {
	var prior resetRecord
	err := db.QueryRow(ctx, "SELECT terms,receipt FROM "+l.tables.resets+" WHERE owner_uid=$1 AND request_id=$2", uid, id).Scan(&prior.Terms, &prior.Result)
	return prior, err
}

func (l *PostgresUsageLedger) ReadAllowanceReset(ctx context.Context, uid string, t ResetTerms) (Receipt, error) {
	prior, err := l.resetRecord(ctx, l.pool, uid, t.RequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Receipt{}, ErrResetConflict
	}
	if err != nil {
		return Receipt{}, err
	}
	return prior.replay(t)
}

// ResolveAllowanceReset returns the original decision or permanently closes an
// unused ID. A read miss alone cannot exclude delayed applications.
func (m *InMemoryUsageLedger) ResolveAllowanceReset(_ context.Context, uid string, t ResetTerms) (Receipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := [2]string{uid, t.RequestID}
	if old, ok := m.resets[key]; ok {
		return old.resolve(t)
	}
	if _, ok := m.ownerGrants[uid]; !ok {
		return Receipt{}, ErrResetConflict
	}
	r := Receipt{Canceled: true}
	m.resets[key] = resetRecord{cancellationTerms(t), r}
	return r, nil
}

func (m *InMemoryUsageLedger) ResetAllowance(_ context.Context, uid string, t ResetTerms, clock func() int64) (Receipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := [2]string{uid, t.RequestID}
	if old, ok := m.resets[key]; ok {
		return old.replay(t)
	}
	fb, ok := m.fundedBudgets[t.LedgerKey]
	if t.LedgerKey != "" && !ok {
		return Receipt{}, ErrResetConflict
	}
	now := clock()
	r, e := planReset(uid, t, m.ownerGrants[uid].Grant, &fb, now)
	if e != nil {
		return Receipt{}, e
	}
	if t.LedgerKey != "" {
		fb.ResetFloorUsd = r.Cap
		m.fundedBudgets[t.LedgerKey] = fb
	} else {
		clearPeriod := func(period string, start int64) float64 {
			k := uid + "|" + period
			v, found := m.spendPeriods[k]
			if !found || v.startMs != start {
				return 0
			}
			before := v.totals.ChargeUsd
			v.totals.ChargeUsd = 0
			m.spendPeriods[k] = v
			return before
		}
		r.WindowCharge = clearPeriod("window", model.UsageWindowStartMs(now))
		r.WeekCharge = clearPeriod("week", model.WeekWindowStartMs(now))
	}
	m.resets[key] = resetRecord{t, r}
	return r, nil
}

// The grant lock serializes retries and plan changes. Lock spend in metering
// order, retaining request counts, actual provider costs and usage events.
func (l *PostgresUsageLedger) ResetAllowance(ctx context.Context, uid string, t ResetTerms, clock func() int64) (Receipt, error) {
	return l.decideReset(ctx, uid, t, clock, false)
}

func (l *PostgresUsageLedger) ResolveAllowanceReset(ctx context.Context, uid string, t ResetTerms) (Receipt, error) {
	return l.decideReset(ctx, uid, t, nil, true)
}

func (l *PostgresUsageLedger) decideReset(ctx context.Context, uid string, t ResetTerms, clock func() int64, resolveOnly bool) (Receipt, error) {
	db, ok := l.pool.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return Receipt{}, errors.New("reset requires transactions")
	}
	tx, e := db.Begin(ctx)
	if e != nil {
		return Receipt{}, e
	}
	defer tx.Rollback(ctx)
	var grant model.OwnerModelBrokerGrant
	e = tx.QueryRow(ctx, "SELECT grant_json FROM "+l.tables.ownerGrants+" WHERE owner_uid=$1 FOR UPDATE", uid).Scan(&grant)
	missingGrant := errors.Is(e, pgx.ErrNoRows)
	if e != nil && !missingGrant {
		return Receipt{}, e
	}
	prior, e := l.resetRecord(ctx, tx, uid, t.RequestID)
	if e == nil {
		if resolveOnly {
			return prior.resolve(t)
		}
		return prior.replay(t)
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return Receipt{}, e
	}
	// Never recreate owner data after erasure. Both decisions take the
	// same grant lock before looking for a previous decision.
	if missingGrant {
		return Receipt{}, ErrResetConflict
	}
	commit := func(stored ResetTerms, r Receipt) (Receipt, error) {
		_, e = tx.Exec(ctx, "INSERT INTO "+l.tables.resets+" (owner_uid,request_id,terms,receipt) VALUES ($1,$2,$3,$4)", uid, t.RequestID, stored, r)
		if e != nil {
			return Receipt{}, e
		}
		return r, tx.Commit(ctx)
	}

	if resolveOnly {
		return commit(cancellationTerms(t), Receipt{Canceled: true})
	}
	// Share Record's lock even when a new window has no spend row yet.
	// Choose both periods only after waiting for charges and prior resets.
	key := "spend:" + uid
	if t.Rail != grant.Rail {
		return Receipt{}, ErrResetConflict
	}
	if grant.Rail == "funded_budget" {
		b := grant.FundedBudget
		if b == nil || b.OwnerUID != uid || b.LedgerKey == "" || t.LedgerKey != b.LedgerKey {
			return Receipt{}, ErrResetConflict
		}
		key = "funded:" + b.LedgerKey
	} else if t.LedgerKey != "" {
		return Receipt{}, ErrResetConflict
	}
	if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); e != nil {
		return Receipt{}, e
	}
	locked := *l
	locked.pool = tx
	locked.forUpdate = true
	var ledger *model.StoredFundedBudgetLedger
	if t.LedgerKey != "" {
		ledger, e = locked.ReadFundedBudgetLedger(ctx, t.LedgerKey)
		if e != nil {
			return Receipt{}, e
		}
	}
	now := clock()
	r, e := planReset(uid, t, grant, ledger, now)
	if e != nil {
		return Receipt{}, e
	}
	if ledger != nil {
		_, e = tx.Exec(ctx, "UPDATE "+l.tables.fundedBudgets+" SET reset_floor_usd=$2 WHERE ledger_key=$1", t.LedgerKey, r.Cap)
	} else {
		clearPeriod := func(p model.ModelBrokerSpendPeriod, start int64) (float64, error) {
			totals, err := locked.ReadSpend(ctx, uid, p, start)
			if err != nil || totals.ChargeUsd == 0 {
				return 0, err
			}
			_, err = tx.Exec(ctx, "UPDATE "+l.tables.spend+" SET charge_usd=0 WHERE owner_key=$1 AND period=$2 AND start_ms=$3", uid, string(p), start)
			return totals.ChargeUsd, err
		}
		r.WindowCharge, e = clearPeriod(model.PeriodWindow, model.UsageWindowStartMs(now))
		if e == nil {
			r.WeekCharge, e = clearPeriod(model.PeriodWeek, model.WeekWindowStartMs(now))
		}
	}
	if e != nil {
		return Receipt{}, e
	}
	return commit(t, r)
}
