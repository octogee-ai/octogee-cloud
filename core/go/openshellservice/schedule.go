package openshellservice

import (
	"context"
	"crypto/ed25519"
	"errors"
	"math/rand/v2"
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

var errWriterBusy = errors.New("accounting writer busy")

// Retry only the initial NOWAIT lock, before a snapshot or any mutations.
// Release the failed transaction and its connection while backing off.
// Allow one competing full-minute writer to finish. Each acquisition and
// replay still has its own one-minute budget within the outer deadline.
func (a UsageArchive) scheduledWriter(ctx context.Context, fn func(context.Context, pgx.Tx, time.Time) error) error {
	until := time.Now().Add(70 * time.Second)
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 4*time.Second) {
		attempt, cancel := context.WithTimeout(ctx, time.Minute)
		err := a.maintain(attempt, func(tx pgx.Tx, now time.Time) error { return fn(attempt, tx, now) })
		cancel()
		if !errors.Is(err, errWriterBusy) {
			return err
		}
		pause := delay + rand.N(delay)
		if time.Until(until) < pause {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

// A retained, digest-only correction could have withdrawn a sample that
// also appears on a different day. Probe the partial index once per owner.
const legacyCorrections = `EXISTS(SELECT FROM openshell_test.usage_days
 WHERE tenant=$1 AND builder=$2 AND revision>1 AND witness_index IS NULL
 AND day_ms>=coalesce((SELECT floor_ms FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2),0))`

// ReconcileDays runs one bounded, owner-scoped job. Derive the closed
// window from both clocks. A failed day rolls back the entire window and
// the successful-run marker. No pruning or scheduling happens here.
func (a UsageArchive) ReconcileDays(ctx context.Context, tenant, builder string, days int, proofs []ClockProof) (ReconciliationStatus, error) {
	var result ReconciliationStatus
	if !scheduleValid(tenant, builder, days) || len(proofs) > MaxClockProofs || len(a.Authority) != ed25519.PublicKeySize {
		return result, pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 130*time.Second)
	defer cancel()
	sent := time.Now().UTC()
	err := a.scheduledWriter(ctx, func(ctx context.Context, tx pgx.Tx, now time.Time) error {
		var unresolved bool
		if err := tx.QueryRow(ctx, "SELECT "+legacyCorrections, tenant, builder).Scan(&unresolved); err != nil {
			return err
		}
		if unresolved {
			return pool.ErrConflict
		}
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
 DO UPDATE SET invalidated=false,through_ms=excluded.through_ms,lookback_days=excluded.lookback_days,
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
	// Commit may have crossed UTC midnight. Keep the dated receipt and
	// report the missing newly closed day even on a successful write.
	if !result.current(sent, result.RanAt, time.Now().UTC()) {
		result.State = "stale"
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
	sent := time.Now().UTC()
	err := a.DB.QueryRow(ctx, `SELECT through_ms,lookback_days,ran_at,pending_days,max_revision,
 statement_timestamp(), r.invalidated OR `+legacyCorrections+` OR (SELECT count(DISTINCT d.day_ms)<>r.lookback_days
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
	received := time.Now().UTC()
	h.classify()
	if changed || !h.current(sent, now, received) || h.LookbackDays != days {
		h.State = "stale"
	}
	return h, nil
}

// statement_timestamp identifies the start of the SQL operation. Account
// for time spent waiting on the reply, but never call yesterday's cycle
// current when a response arrives after the next UTC cutoff.
func (h ReconciliationStatus) current(sent, server, received time.Time) bool {
	const skew = 2 * time.Second
	return !received.Before(sent) && !server.Before(sent.Add(-skew)) && !server.After(received.Add(skew)) &&
		!h.RanAt.After(server) && h.ThroughMS == server.UnixMilli()/dayMS*dayMS && h.ThroughMS == received.UnixMilli()/dayMS*dayMS
}
