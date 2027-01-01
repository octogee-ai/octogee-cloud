package openshellservice

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestScheduledWitnessExtension(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func withdrawalFixture(t *testing.T) (UsageArchive, usage.Query, []ClockProof) {
	t.Helper()
	ctx := t.Context()
	s, q, events := journal(t)
	today := time.Now().UTC().Truncate(24 * time.Hour).UnixMilli()
	q.FromMS, q.ToMS = today-2*dayMS, today-dayMS
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: time.UnixMilli(q.FromMS - 1000), ConfirmedAt: time.UnixMilli(q.FromMS - 1000), ExpiresAt: time.UnixMilli(today)}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
	for i := range events {
		events[i].UnixMS = q.ToMS - 20500 + events[i].MonotonicMS
	}
	requireOK(t, s.Collect(ctx, "node", events))
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	var samples []ClockProof
	for _, e := range events {
		c := ClockSample{WorkerID: e.WorkerID, BootID: e.BootID, MonotonicMS: e.MonotonicMS, UTCMS: e.UnixMS}
		b, err := json.Marshal(c)
		requireOK(t, err)
		samples = append(samples, ClockProof{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), b...))})
	}
	return a, q, samples
}

func legacyCorrectionFixture(t *testing.T) (UsageArchive, usage.Query, []ClockProof) {
	t.Helper()
	ctx := t.Context()
	a, q, samples := withdrawalFixture(t)
	for revision, proofs := range [][]ClockProof{samples, samples[:1]} {
		day, err := a.Refresh(ctx, q, revision, proofs)
		if err != nil || day.Revision != revision+1 {
			t.Fatal("missing correction", day, err)
		}
	}
	_, err := a.DB.Exec(ctx, `ALTER TABLE openshell_test.usage_days DROP COLUMN witness_index,DROP COLUMN masked_index;
 DROP TABLE openshell_test.usage_withdrawals,openshell_test.usage_runs`)
	requireOK(t, err)
	requireOK(t, a.Install(ctx))
	return a, q, samples
}

func TestScheduledLegacyWithdrawal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := legacyCorrectionFixture(t)
	_, refreshErr := a.Refresh(ctx, q, 2, samples[:1])
	for _, days := range []int{1, 2} {
		if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, days, samples); !errors.Is(err, pool.ErrConflict) {
			t.Fatalf("legacy correction allowed withdrawn evidence in %d-day window: %v", days, err)
		}
	}
	if !errors.Is(refreshErr, pool.ErrConflict) {
		t.Fatal("reindexed only latest revision", refreshErr)
	}
	if h, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || h.State != "missing" {
		t.Fatal("rejected legacy evidence advanced marker", h, err)
	}
}

func TestScheduledReindexFirstReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := withdrawalFixture(t)
	// Recreate the mixed-version state left by an earlier scheduler:
	// a digest-only capture, followed by indexed totals with the same
	// signed observations after a pending attempt was resolved.
	_, err := a.Refresh(ctx, q, 0, samples)
	requireOK(t, err)
	_, err = a.DB.Exec(ctx, `INSERT INTO openshell_test.usage_days(tenant,builder,day_ms,revision,summary,witness_index)
 SELECT tenant,builder,day_ms,2,summary,witness_index FROM openshell_test.usage_days;
 UPDATE openshell_test.usage_days SET witness_index=NULL,summary=jsonb_set(summary,'{pending}','1') WHERE revision=1`)
	requireOK(t, err)
	approved, err := a.Refresh(ctx, q, 2, samples[:1])
	if err != nil || approved.Revision != 3 {
		t.Fatal("missing manual withdrawal", approved, err)
	}
	replay := func() error {
		_, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, samples)
		return err
	}
	if err := replay(); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("withdrawal missing before reindex", err)
	}
	requireOK(t, a.Reindex(ctx, q, 1, samples))
	if err := replay(); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("first revision reapproved a later withdrawal", err)
	}
}

func TestScheduledLegacyReceiptCannotSkipIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := withdrawalFixture(t)
	_, err := a.Refresh(ctx, q, 0, samples)
	requireOK(t, err)
	_, err = a.DB.Exec(ctx, `UPDATE openshell_test.usage_days
 SET witness_index=NULL,summary=jsonb_set(summary,'{pending}','1')`)
	requireOK(t, err)
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, samples); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("scheduled change skipped original receipt", err)
	}
	requireOK(t, a.Reindex(ctx, q, 1, samples))
	h, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, samples)
	if err != nil || h.MaxRevision != 2 || h.PendingDays != 0 {
		t.Fatal("indexed correction blocked", h, err)
	}
}

func TestScheduledWithdrawalAcrossDays(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := withdrawalFixture(t)
	today := q.ToMS + dayMS
	refresh := func(r int, proofs []ClockProof) {
		t.Helper()
		_, err := a.Refresh(ctx, q, r, proofs)
		requireOK(t, err)
	}
	delay := func() error { _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, samples); return err }
	refresh(0, samples)
	refresh(1, samples[:1])
	if err := delay(); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("withdrawn proof reused on first capture of next day", err)
	}
	if h, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || h.State != "missing" {
		t.Fatal("rejected bundle advanced marker", h, err)
	}
	next := q
	next.FromMS, next.ToMS = q.ToMS, today
	if _, err := a.Read(ctx, next, false); !errors.Is(err, pool.ErrStale) {
		t.Fatal("partial day", err)
	}
	refresh(2, samples)
	requireOK(t, delay())
	refresh(3, samples[:1])
	if h, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || h.State != "stale" {
		t.Fatal("withdrawal outside window remained healthy", h, err)
	}
	if err := delay(); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("withdrawn proof reused on existing day", err)
	}
	// Independent days can both withdraw the same observation. Reapprove
	// only one. Expiring the earlier day releases the remaining block.
	latest := q
	q.FromMS, q.ToMS = today-45*dayMS, today-44*dayMS
	refresh(0, samples)
	refresh(1, samples[:1])
	q = latest
	refresh(4, samples)
	if err := delay(); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("approval cleared a different day's withdrawal", err)
	}
	pruned, err := a.Prune(ctx, q.TenantID, q.BuilderID, 30, 0)
	requireOK(t, err)
	status, err := json.Marshal(pruned)
	requireOK(t, err)
	var counters map[string]int64
	requireOK(t, json.Unmarshal(status, &counters))
	if counters["withdrawalsPruned"] != 1 {
		t.Fatal("orphaned withdrawal", pruned)
	}
	requireOK(t, delay())
}

func TestScheduledClockAgreement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, _ := journal(t)
	db := shiftedClock(t, s, time.Now())
	db.mustExec(t, ctx, `CREATE FUNCTION openshell_test.statement_timestamp() RETURNS timestamptz LANGUAGE SQL STABLE
 AS $$ SELECT pg_catalog.statement_timestamp()+interval '1 day' $$`)
	pub, _, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: db.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, nil); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("published future timestamp", err)
	}
	a.DB = s.db
	if h, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || h.State != "missing" {
		t.Fatal("published marker", h, err)
	}
	h, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, nil)
	if err != nil || h.MaxRevision != 1 {
		t.Fatal("future timestamp poisoned next run", h, err)
	}
}

type delayedCommit struct{}

func (delayedCommit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (delayedCommit) TraceQueryEnd(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if d.CommandTag.String() == "COMMIT" {
		time.Sleep(2 * time.Second)
	}
}
func TestScheduledMidnightCommit(t *testing.T) {
	t.Parallel()
	s, q, _ := journal(t)
	s.mustExec(t, t.Context(), `CREATE FUNCTION openshell_test.statement_timestamp() RETURNS timestamptz LANGUAGE SQL STABLE
 AS $$ SELECT timestamptz '2000-01-01 23:59:59+00' $$`)
	pub, _, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	requireOK(t, (UsageArchive{DB: s.db}).Install(t.Context()))
	cfg := s.db.Config()
	cfg.ConnConfig.Tracer = delayedCommit{}
	cfg.ConnConfig.RuntimeParams["search_path"] = "openshell_test, pg_catalog"
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(24*time.Hour - time.Second)
		ctx := t.Context()
		db, err := pgxpool.NewWithConfig(ctx, cfg)
		requireOK(t, err)
		defer db.Close()
		a := UsageArchive{DB: db, Authority: pub}
		h, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, nil)
		requireOK(t, err)
		if time.Now().UTC().Day() != 2 {
			t.Fatal("did not cross the cutoff")
		}
		if h.State != "stale" {
			t.Fatal("expired window reported healthy after commit", h)
		}
	})
}

func TestScheduledMaskedClockEvidence(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"supplied", "withdrawn", "legacy", "replacement", "old-writer"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s, q, session := journal(t)
			today := time.Now().UTC().Truncate(24 * time.Hour)
			from := today.Add(-24 * time.Hour)
			q.FromMS, q.ToMS = from.UnixMilli(), today.UnixMilli()
			p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: from.Add(-time.Minute), ConfirmedAt: from, ExpiresAt: from.Add(time.Minute)}
			s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
			allocation := append([]usage.Event(nil), session...)
			allocation[0].Kind, allocation[1].Kind = usage.AllocationStart, usage.AllocationStop
			for i := range session {
				allocation[i].SessionID, allocation[i].WorkloadID = "", ""
				allocation[i].UnixMS = q.FromMS + allocation[i].MonotonicMS
				session[i].Sequence += 2
				session[i].MonotonicMS += 5000
				session[i].UnixMS = q.FromMS + session[i].MonotonicMS
			}
			requireOK(t, s.Collect(ctx, "node", allocation))
			pub, priv, err := ed25519.GenerateKey(nil)
			requireOK(t, err)
			a := UsageArchive{DB: s.db, Authority: pub}
			requireOK(t, a.Install(ctx))
			c := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 20000, UTCMS: q.FromMS + 20000}
			raw, err := json.Marshal(c)
			requireOK(t, err)
			proofs := []ClockProof{{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}}
			first, err := a.Refresh(ctx, q, 0, proofs)
			if err != nil || first.AllocatedMS != 1250 {
				t.Fatal("worker allocation unavailable", first, err)
			}
			s.mustExec(t, ctx, `INSERT INTO openshell_test.allocations(placement,tenant,builder,worker,epoch,creating,started_at)
 VALUES ('lease','owner','builder','node',3,true,$1)`, from)
			if mode == "legacy" {
				s.mustExec(t, ctx, "ALTER TABLE openshell_test.usage_days DROP COLUMN witness_index")
				requireOK(t, a.Install(ctx))
			}
			masked, err := a.Refresh(ctx, q, 1, proofs)
			if err != nil || masked.Revision != 2 || masked.WitnessDigest == first.WitnessDigest {
				t.Fatal("controller did not supersede worker", masked, err)
			}
			if mode == "withdrawn" {
				removed, err := a.Refresh(ctx, q, 2, nil)
				if err != nil || removed.Revision != 3 || removed.DailyTotals != masked.DailyTotals {
					t.Fatal("missed withdrawal during suppression", removed, err)
				}
				if _, err := a.Refresh(ctx, q, 2, proofs); !errors.Is(err, pool.ErrConflict) {
					t.Fatal("stale writer restored suppressed sample", err)
				}
			}
			if mode == "old-writer" {
				// An older binary appends only a digest after the indexed
				// controller takeover. Its receipt cannot attest to hidden proofs.
				s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_days(tenant,builder,day_ms,revision,summary)
 SELECT tenant,builder,day_ms,3,jsonb_set(summary,'{pending}','1') FROM openshell_test.usage_days WHERE revision=2`)
				requireOK(t, a.Reindex(ctx, q, 3, nil))
			}
			requireOK(t, s.Collect(ctx, "node", session))
			if mode == "replacement" {
				c.MonotonicMS++
				c.UTCMS++
				raw, err := json.Marshal(c)
				requireOK(t, err)
				replacement := ClockProof{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}
				if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, []ClockProof{replacement}); !errors.Is(err, pool.ErrConflict) {
					t.Fatal("replacement dropped masked clock evidence on reappearance", err)
				}
				proofs = append(proofs, replacement)
			}
			_, err = a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, proofs)
			if mode == "withdrawn" || mode == "old-writer" {
				if !errors.Is(err, pool.ErrConflict) {
					t.Fatal("suppressed withdrawal forgotten", err)
				}
				if _, err := a.Refresh(ctx, q, 3, proofs); err != nil {
					t.Fatal("manual restoration rejected", err)
				}
				_, err = a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, proofs)
			}
			if err != nil {
				t.Fatal("still-supplied witness marked withdrawn", err)
			}
			days, err := a.Read(ctx, q, false)
			if err != nil || len(days) != 1 || days[0].BuilderMS != 1250 {
				t.Fatal("later session lost", days, err)
			}
		})
	}
}

func TestScheduledUnrelatedDuplicateClock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, events := journal(t)
	q.ToMS = time.Now().UTC().Truncate(24 * time.Hour).UnixMilli()
	q.FromMS = q.ToMS - 86400000
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	c := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 20000, UTCMS: events[0].UnixMS}
	raw, err := json.Marshal(c)
	requireOK(t, err)
	proof := ClockProof{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}
	bundle := []ClockProof{proof, proof}
	first, err := a.Refresh(ctx, q, 0, nil)
	requireOK(t, err)
	repeat, err := a.Refresh(ctx, q, 1, bundle)
	if err != nil || repeat.Revision != 1 || repeat.DailyTotals != first.DailyTotals {
		t.Fatal("unrelated duplicate blocked owner", repeat, err)
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, bundle); err != nil {
		t.Fatal("unrelated duplicate blocked schedule", err)
	}
	bad := proof
	bad.Sample.UTCMS--
	if _, err := a.Refresh(ctx, q, 1, []ClockProof{proof, bad}); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("ignored invalid signature", err)
	}
	requireOK(t, s.Collect(ctx, "node", events))
	if _, err := a.Refresh(ctx, q, 1, bundle); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("visible duplicate accepted", err)
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, bundle); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("visible duplicate accepted on schedule", err)
	}
}
