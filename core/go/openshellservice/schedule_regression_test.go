package openshellservice

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestScheduledWitnessExtension(t *testing.T) {
	ctx := t.Context()
	s, q, events := journal(t)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	start := today.Add(-48 * time.Hour)
	q.FromMS, q.ToMS = start.UnixMilli(), today.UnixMilli()-86400000
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: start.Add(-time.Minute), ConfirmedAt: start.Add(-time.Second), ExpiresAt: today}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
	events[0].UnixMS, events[1].UnixMS = q.FromMS, q.ToMS+1000
	events[1].MonotonicMS = events[0].MonotonicMS + 86401000
	requireOK(t, s.Collect(ctx, "node", events[:1]))
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	proof := func(delta int64) ClockProof {
		t.Helper()
		c := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: events[0].MonotonicMS + delta, UTCMS: q.FromMS + delta}
		raw, err := json.Marshal(c)
		requireOK(t, err)
		return ClockProof{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}
	}
	old := proof(0)
	first, err := a.Refresh(ctx, q, 0, []ClockProof{old})
	if err != nil || first.Pending != 1 {
		t.Fatal("previous close", first, err)
	}
	requireOK(t, s.Collect(ctx, "node", events[1:]))
	next := proof(86401000)
	extended := []ClockProof{next, old}
	h, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, extended)
	if err != nil || h.State != "healthy" || h.MaxRevision != 2 {
		t.Fatal("new sample blocked late stop", h, err)
	}
	q.ToMS = today.UnixMilli()
	days, err := a.Read(ctx, q, true)
	if err != nil || len(days) != 3 || days[0].Pending != 1 || days[1].BuilderMS != 86400000 || days[2].BuilderMS != 1000 || days[2].Revision != 1 {
		t.Fatal("correction or new day missing", days, err)
	}
	// Full coverage can still be a rollback. Replace the original sample
	// with two later valid samples. A count check would incorrectly pass.
	newer := []ClockProof{proof(1), proof(1000), next}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, newer); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("removed signed observation", err)
	}
	if got, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 2); err != nil || !got.RanAt.Equal(h.RanAt) {
		t.Fatal("rejected bundle advanced marker", got, err)
	}
	t.Run("withdrawn", func(t *testing.T) {
		q.ToMS -= 86400000
		stale := append(extended, proof(1))
		_, err := a.Refresh(ctx, q, 2, stale)
		requireOK(t, err)
		current, err := a.Refresh(ctx, q, 3, extended)
		if err != nil || current.UnverifiedBoots != 0 || current.Revision != 4 {
			t.Fatal("manual withdrawal", current, err)
		}
		if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, stale); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("scheduled job restored withdrawn proof", err)
		}
		if m, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 2); err != nil || m.State != "stale" || !m.RanAt.Equal(h.RanAt) {
			t.Fatal("rejected rollback refreshed status", m, err)
		}
		// A genuinely new observation still extends the approved bundle.
		if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, append(extended, proof(2))); err != nil {
			t.Fatal("unrelated additional witness blocked", err)
		}
		if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, append(stale, proof(2))); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("older withdrawal forgotten after a new correction", err)
		}
	})

}

type lockCollision struct{ busy chan struct{} }

func (c lockCollision) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (c lockCollision) TraceQueryEnd(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	var pg *pgconn.PgError
	if errors.As(d.Err, &pg) && pg.Code == "55P03" {
		select {
		case c.busy <- struct{}{}:
		default:
		}
	}
}

func TestScheduledWriterRetriesCollision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, q, _ := journal(t)
	a := UsageArchive{DB: s.db}
	requireOK(t, a.Install(ctx))
	holder, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer holder.Rollback(context.Background())
	_, err = holder.Exec(ctx, "LOCK TABLE openshell_test.usage_days IN SHARE ROW EXCLUSIVE MODE")
	requireOK(t, err)
	trace := lockCollision{busy: make(chan struct{}, 1)}
	cfg := s.db.Config()
	cfg.ConnConfig.Tracer = trace
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	pub, _, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	job := UsageArchive{DB: db, Authority: pub}
	done := make(chan error, 1)
	go func() { _, err := job.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, nil); done <- err }()
	select {
	case <-trace.busy:
	case <-ctx.Done():
		t.Fatal("did not meet held writer")
	}
	requireOK(t, holder.Commit(ctx))
	if err := <-done; err != nil {
		t.Fatal("scheduled window lost after lock contention", err)
	}
	h, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1)
	if err != nil || h.State != "healthy" || h.MaxRevision != 1 {
		t.Fatal("missing or duplicate run", h, err)
	}
}

func TestScheduledAllocationQuarantine(t *testing.T) {
	ctx := t.Context()
	s, q, events := journal(t)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	from := today.Add(-24 * time.Hour)
	q.FromMS, q.ToMS = from.UnixMilli(), today.UnixMilli()
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: from.Add(-time.Minute), ConfirmedAt: from, ExpiresAt: from.Add(time.Minute)}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
	events[0].Kind, events[1].Kind = usage.AllocationStart, usage.AllocationStop
	for i := range events {
		events[i].SessionID, events[i].WorkloadID = "", ""
		events[i].UnixMS = q.FromMS + events[i].MonotonicMS
	}
	requireOK(t, s.Collect(ctx, "node", events))
	pub, _, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	prior, err := a.Refresh(ctx, q, 0, nil)
	if err != nil || prior.UnverifiedBoots != 1 {
		t.Fatal("missing manual quarantine", prior, err)
	}
	s.mustExec(t, ctx, `INSERT INTO openshell_test.allocations(placement,tenant,builder,worker,epoch,creating,started_at)
 VALUES ('lease','owner','builder','node',3,true,$1)`, from)
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, nil); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("controller overlap cleared manual quarantine", err)
	}
	if m, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || m.State != "missing" {
		t.Fatal("partial cycle committed", m, err)
	}
	fixed, err := a.Refresh(ctx, q, 1, nil)
	if err != nil || fixed.Revision != 2 || fixed.UnverifiedBoots != 0 || prior.WitnessDigest != fixed.WitnessDigest {
		t.Fatal("explicit review", fixed, err)
	}
}

func TestMonitorResponseDelay(t *testing.T) {
	ctx := t.Context()
	s, q, _ := journal(t)
	pub, _, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	h, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, nil)
	requireOK(t, err)
	db := shiftedClock(t, s, time.Now())
	db.mustExec(t, ctx, `CREATE FUNCTION openshell_test.statement_timestamp() RETURNS timestamptz LANGUAGE plpgsql VOLATILE
 AS $$ BEGIN PERFORM pg_sleep(2.1); RETURN pg_catalog.statement_timestamp(); END $$`)
	monitor := UsageArchive{DB: db.db}
	status, err := monitor.Monitor(ctx, q.TenantID, q.BuilderID, 1)
	requireOK(t, err)
	if h.ThroughMS == time.Now().UTC().Truncate(24*time.Hour).UnixMilli() && status.State != "healthy" {
		t.Fatal("query latency counted as clock skew", status)
	}
	db.mustExec(t, ctx, `CREATE OR REPLACE FUNCTION openshell_test.statement_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE
 AS $$ SELECT pg_catalog.statement_timestamp()+interval '1 minute' $$`)
	if status, err := monitor.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || status.State != "stale" {
		t.Fatal("accepted clock ahead of response", status, err)
	}
}
