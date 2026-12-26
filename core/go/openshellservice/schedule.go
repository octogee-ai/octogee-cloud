package openshellservice

import (
	"context"
	"crypto/ed25519"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// ReconciliationStatus is safe to emit to an operator log. No account IDs,
// session details, witness material or durations are included.
type ReconciliationStatus struct {
	State        string    `json:"state"`
	RanAt        time.Time `json:"ranAt"`
	ThroughMS    int64     `json:"throughMs"`
	LookbackDays int       `json:"lookbackDays"`
	PendingDays  int       `json:"pendingDays"`
	MaxRevision  int       `json:"maxRevision"`
}

func (r *ReconciliationStatus) classify() {
	switch {
	case r.MaxRevision >= 60:
		r.State = "revision_pressure"
	case r.PendingDays > 0:
		r.State = "pending"
	default:
		r.State = "healthy"
	}
}

func scheduleValid(tenant, builder string, days int) bool {
	return days >= 1 && days <= 3 && validOwner(tenant, builder)
}

// ReconcileDays runs one bounded, owner-scoped job. Derive the closed
// window from both clocks. A failed day rolls back the entire window and
// the successful-run marker. No pruning or scheduling happens here.
func (a UsageArchive) ReconcileDays(ctx context.Context, tenant, builder string, days int, proofs []ClockProof) (ReconciliationStatus, error) {
	var result ReconciliationStatus
	if !scheduleValid(tenant, builder, days) || len(proofs) > MaxClockProofs || len(a.Authority) != ed25519.PublicKeySize {
		return result, pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := a.maintain(ctx, func(tx pgx.Tx, now time.Time) error {
		through := min(now.UnixMilli(), time.Now().UnixMilli()) / dayMS * dayMS
		result = ReconciliationStatus{RanAt: now, ThroughMS: through, LookbackDays: days}
		revisions := 0
		for day := through - int64(days)*dayMS; day < through; day += dayMS {
			q := usage.Query{Environment: "test", TenantID: tenant, BuilderID: builder, FromMS: day, ToMS: day + dayMS}
			var out DailyUsage
			if err := a.refreshDay(ctx, tx, q, nil, proofs, now, &out); err != nil {
				return err
			}
			revisions += out.Revision
			result.MaxRevision = max(result.MaxRevision, out.Revision)
			if out.Pending > 0 {
				result.PendingDays++
			}
		}
		result.classify()
		tag, err := tx.Exec(ctx, `INSERT INTO openshell_test.usage_runs AS r
 (tenant,builder,through_ms,lookback_days,ran_at,pending_days,max_revision,revision_count)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(tenant,builder)
 DO UPDATE SET through_ms=excluded.through_ms,lookback_days=excluded.lookback_days,
 ran_at=excluded.ran_at,pending_days=excluded.pending_days,max_revision=excluded.max_revision,revision_count=excluded.revision_count
 WHERE r.through_ms<=excluded.through_ms AND r.ran_at<=excluded.ran_at`, tenant, builder, through, days, now, result.PendingDays, result.MaxRevision, revisions)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return pool.ErrConflict
		}
		return nil
	})
	if err != nil {
		return ReconciliationStatus{}, err
	}
	return result, nil
}

// Monitor checks the latest successful cycle without reading journals or
// publishing usage. A manual revision invalidates the last run's summary.
func (a UsageArchive) Monitor(ctx context.Context, tenant, builder string, days int) (ReconciliationStatus, error) {
	var h ReconciliationStatus
	if !scheduleValid(tenant, builder, days) {
		return h, pool.ErrInvalid
	}
	var changed bool
	var now time.Time
	err := a.DB.QueryRow(ctx, `SELECT through_ms,lookback_days,ran_at,pending_days,max_revision,
 statement_timestamp(), (SELECT count(DISTINCT d.day_ms)<>r.lookback_days
 OR count(*)<>r.revision_count OR coalesce(bool_or(d.as_of>r.ran_at),false)
 FROM openshell_test.usage_days d WHERE d.tenant=r.tenant AND d.builder=r.builder
 AND d.day_ms>=r.through_ms-r.lookback_days::bigint*86400000 AND d.day_ms<r.through_ms)
 FROM openshell_test.usage_runs r WHERE tenant=$1 AND builder=$2 AND NOT EXISTS (
 SELECT FROM openshell_test.usage_retention t WHERE t.tenant=r.tenant AND t.builder=r.builder
 AND t.floor_ms>r.through_ms-r.lookback_days::bigint*86400000)`, tenant, builder).Scan(&h.ThroughMS, &h.LookbackDays, &h.RanAt, &h.PendingDays, &h.MaxRevision, &now, &changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReconciliationStatus{State: "missing"}, nil
	}
	if err != nil {
		return ReconciliationStatus{}, err
	}
	h.classify()
	if changed || time.Since(now).Abs() > 2*time.Second || h.RanAt.After(now) || h.LookbackDays != days || h.ThroughMS != now.UnixMilli()/dayMS*dayMS {
		h.State = "stale"
	}
	return h, nil
}
