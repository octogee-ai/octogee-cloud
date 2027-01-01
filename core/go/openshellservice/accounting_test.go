package openshellservice

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestUsageArchiveCorrections(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, events := journal(t)
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	from := time.UnixMilli(q.FromMS)
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: from.Add(-time.Minute), ConfirmedAt: from.Add(-time.Second), ExpiresAt: from.Add(time.Minute), FencedAt: from.Add(10 * time.Second)}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1,removed_at=$2 WHERE id='lease'", p, from.Add(20*time.Second))
	s.mustExec(t, ctx, `INSERT INTO openshell_test.allocations(placement,tenant,builder,worker,epoch,creating,removing,started_at,stopped_at)
 VALUES('lease','owner','builder','node',3,true,true,$1,$2)`, p.ConfirmedAt, from.Add(20*time.Second))
	events[0].UnixMS = q.FromMS - 250
	events[1].UnixMS = q.FromMS + 1000
	requireOK(t, s.Collect(ctx, "node", events[:1]))
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	requireOK(t, a.Install(ctx))
	sample := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 20000, UTCMS: events[0].UnixMS, UncertaintyMS: 10}
	sign := func(offset int64) []ClockProof {
		c := sample
		c.UTCMS += offset
		raw, err := json.Marshal(c)
		requireOK(t, err)
		return []ClockProof{{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}}
	}
	first, err := a.Refresh(ctx, q, 0, sign(0))
	if err != nil || first.Pending != 1 || first.BuilderMS != 0 || first.AllocatedMS != 20000 || first.Revision != 1 {
		t.Fatal("open session", first, err)
	}
	// Upgrade from the manual-only ledger. Unknown fingerprints cannot
	// be inferred from a replacement bundle. Re-index matching evidence
	// without consuming a revision or modifying the historical receipt.
	s.mustExec(t, ctx, "ALTER TABLE openshell_test.usage_days DROP COLUMN witness_index")
	requireOK(t, a.Install(ctx))
	if _, err := a.Refresh(ctx, q, 1, sign(1)); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("unproven upgrade", err)
	}
	reindexed, err := a.Refresh(ctx, q, 1, sign(0))
	if err != nil || reindexed.Revision != 1 || !reindexed.AsOf.Equal(first.AsOf) {
		t.Fatal("upgrade spent a revision", reindexed, err)
	}
	requireOK(t, s.Collect(ctx, "node", events[1:]))
	bad := sign(0)
	bad[0].Sample.UTCMS++
	if _, err := a.Refresh(ctx, q, 1, bad); err == nil {
		t.Fatal("accepted forged reference")
	}
	drift, err := a.Refresh(ctx, q, 1, sign(2000))
	if err != nil || drift.Pending != 1 || drift.BuilderMS != 0 || drift.UnverifiedBoots != 1 {
		t.Fatal("drift", drift, err)
	}
	missing, err := a.Refresh(ctx, q, 2, nil)
	if err != nil || missing.Pending != 1 || missing.BuilderMS != 0 || missing.UnverifiedBoots != 1 {
		t.Fatal("missing clock", missing, err)
	}
	fixed, err := a.Refresh(ctx, q, 3, sign(0))
	if err != nil || fixed.BuilderMS != 1000 || fixed.SessionMS != 1000 || fixed.AllocatedMS != 20000 || fixed.Pending != 0 || fixed.UnverifiedBoots != 0 || fixed.Revision != 4 {
		t.Fatal("correction", fixed, err)
	}
	if _, err := a.Refresh(ctx, q, 2, sign(0)); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("stale correction", err)
	}
	repeat, err := a.Refresh(ctx, q, 4, sign(0))
	if err != nil || repeat.Revision != 4 {
		t.Fatal("duplicate", repeat, err)
	}
	history, err := a.Read(ctx, q, true)
	if err != nil || len(history) != 4 || history[0].Pending != 1 || history[3].BuilderMS != 1000 {
		t.Fatal("audit", history, err)
	}
	later := sample
	later.UTCMS += 100
	later.MonotonicMS += 100
	raw, err := json.Marshal(later)
	requireOK(t, err)
	proofs := append(sign(0), ClockProof{Sample: later, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))})
	multi, err := a.Refresh(ctx, q, 4, proofs)
	if err != nil || multi.Revision != 5 || multi.BuilderMS != 1000 {
		t.Fatal("long boot", multi, err)
	}
	proofs[0], proofs[1] = proofs[1], proofs[0]
	reordered, err := a.Refresh(ctx, q, 5, proofs)
	if err != nil || reordered.Revision != 5 {
		t.Fatal("same evidence reordered", reordered, err)
	}
	other := q
	other.TenantID = "elsewhere"
	if _, err := a.Read(ctx, other, false); err == nil {
		t.Fatal("cross-tenant read")
	}
	more := q
	more.ToMS += 86400000
	if _, err := a.Read(ctx, more, false); err == nil {
		t.Fatal("partial history")
	}
	conflict := events[0]
	conflict.SessionID = "different"
	if err := s.Collect(ctx, "node", []usage.Event{conflict}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal(err)
	}
	corrected, err := a.Refresh(ctx, q, 5, sign(0))
	if err != nil || corrected.BuilderMS != 0 || corrected.Pending == 0 || corrected.Revision != 6 {
		t.Fatal("late dispute", corrected, err)
	}
}

func TestUsageArchiveRetention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, _ := journal(t)
	a := UsageArchive{DB: s.db}
	requireOK(t, a.Install(ctx))
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-180 * 24 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	if _, err := a.Refresh(ctx, q, 0, nil); err != nil {
		t.Fatal(err)
	}
	other := q
	other.BuilderID = "other"
	if _, err := a.Refresh(ctx, other, 0, nil); err != nil {
		t.Fatal(err)
	}
	// A retained, pre-generation installation has a monotonic floor.
	s.mustExec(t, ctx, `ALTER TABLE openshell_test.usage_retention DROP COLUMN generation, DROP COLUMN keep_days;
	INSERT INTO openshell_test.usage_retention VALUES('owner','builder',86400000)`)
	requireOK(t, a.Install(ctx))
	state, err := a.Retention(ctx, q.TenantID, q.BuilderID)
	if err != nil || state.Generation != 1 || state.FloorMS != 86400000 {
		t.Fatal("lost pre-upgrade cutoff", state, err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO openshell_test.usage_retention AS r VALUES('owner','builder',172800000)
	  ON CONFLICT(tenant,builder) DO UPDATE SET floor_ms=greatest(r.floor_ms,excluded.floor_ms)`); err == nil {
		t.Fatal("legacy writer changed policy without the generation")
	}
	if _, err := a.Prune(ctx, q.TenantID, q.BuilderID, 0, 1); err == nil {
		t.Fatal("implicit deletion")
	}
	longer, err := a.Prune(ctx, q.TenantID, q.BuilderID, 365, 1)
	if err != nil || longer.Generation != 2 || longer.DaysPruned != 0 {
		t.Fatal("longer retention", longer, err)
	}
	if _, err := a.Prune(ctx, q.TenantID, q.BuilderID, 30, 1); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("accepted delayed prune", err)
	}
	if _, err := a.Read(ctx, q, false); err != nil {
		t.Fatal("delayed prune deleted valid history", err)
	}
	if n, err := a.Prune(ctx, q.TenantID, q.BuilderID, 90, 2); err != nil || n.DaysPruned != 1 || n.Generation != 3 {
		t.Fatal("expected one retired day", n, err)
	}
	if _, err := a.Read(ctx, q, false); err == nil {
		t.Fatal("expired day visible")
	}
	if _, err := a.Refresh(ctx, q, 0, nil); err == nil {
		t.Fatal("resurrected expired day")
	}
	if rows, err := a.Read(ctx, other, false); err != nil || len(rows) != 1 {
		t.Fatal("other owner affected", rows, err)
	}
}

func TestUsageArchiveIndexedHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, _ := journal(t)
	a := UsageArchive{DB: s.db}
	requireOK(t, a.Install(ctx))
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	// Exercise a retained population far beyond the live replay cap.
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_days(tenant,builder,day_ms,revision,summary)
 SELECT 'owner','builder-'||i,$1::bigint-j::bigint*86400000,1,$2::jsonb
 FROM generate_series(1,2000) i CROSS JOIN generate_series(0,29) j`, q.FromMS, DailyTotals{BuilderMS: 1})
	s.mustExec(t, ctx, "ANALYZE openshell_test.usage_days")
	q.BuilderID = "builder-1000"
	q.FromMS -= 29 * 86400000
	rows, err := a.Read(ctx, q, false)
	if err != nil || len(rows) != 30 || rows[0].FromMS != q.FromMS || rows[29].BuilderMS != 1 {
		t.Fatal("monthly owner window", len(rows), err)
	}
	var plan string
	requireOK(t, s.db.QueryRow(ctx, `EXPLAIN (FORMAT JSON) SELECT day_ms,revision,as_of,summary FROM openshell_test.usage_days
 WHERE tenant=$1 AND builder=$2 AND day_ms>=$3 AND day_ms<$4 ORDER BY day_ms,revision`, q.TenantID, q.BuilderID, q.FromMS, q.ToMS).Scan(&plan))
	if !strings.Contains(plan, "usage_days_pkey") {
		t.Fatal("unindexed history", plan)
	}
}

// Keep interactive limits unchanged while permitting a bounded offline
// correction beyond 100,000 observations on one boot.
func TestUsageArchiveBeyondInteractiveLimit(t *testing.T) {
	ctx := t.Context()
	s, q, events := journal(t)
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	from := time.UnixMilli(q.FromMS)
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: from.Add(-time.Minute), ConfirmedAt: from, ExpiresAt: from.Add(2 * time.Minute), FencedAt: from.Add(2 * time.Minute)}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
	s.mustExec(t, ctx, "INSERT INTO openshell_test.usage_sources(worker,boot,anchor,recorded,highest) VALUES ('node', 'boot', $1, 100002, 100002)", q.FromMS)
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_events(worker,boot,seq,tenant,builder,elapsed,body)
 SELECT 'node','boot',i,'owner','builder',i,
   (CASE WHEN i%2=1 THEN $1::jsonb ELSE $2::jsonb END) ||
   jsonb_build_object('sequence',i,'attemptId',((i+1)/2)::text,'monotonicMs',i,'unixMs',$3::bigint+i)
 FROM generate_series(1,100002) i`, events[0], events[1], q.FromMS)
	if _, err := s.Report(ctx, q); !errors.Is(err, ErrReportLimit) {
		t.Fatal("interactive limit changed", err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	sample := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 5000, UTCMS: q.FromMS + 5000, UncertaintyMS: 50}
	raw, err := json.Marshal(sample)
	requireOK(t, err)
	r, err := a.Refresh(ctx, q, 0, []ClockProof{{Sample: sample, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}})
	if err != nil || r.Pending != 0 || r.BuilderMS != 50001 || r.SessionMS != 50001 {
		t.Fatal("large snapshot", r, err)
	}
	// Even after all prior attempts have compacted, a new delivery at
	// the last sequence can invalidate every earlier interval in that boot.
	bad := events[1]
	bad.Sequence, bad.MonotonicMS, bad.UnixMS = 100002, 100002, q.FromMS+100002
	bad.AttemptID = "zzz"
	if err := s.Collect(ctx, "node", []usage.Event{bad}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("missing durable dispute", err)
	}
	fixed, err := a.Refresh(ctx, q, 1, []ClockProof{{Sample: sample, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}})
	if err != nil || fixed.BuilderMS != 0 || fixed.Pending != 50002 || fixed.Revision != 2 {
		t.Fatal("late dispute did not replace prior day", fixed, err)
	}
	history, err := a.Read(ctx, q, true)
	if err != nil || len(history) != 2 || history[0].BuilderMS != 50001 {
		t.Fatal("lost evidence", history, err)
	}
}

func TestUsageArchiveUnrelatedProofs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, _ := journal(t)
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	original, err := a.Refresh(ctx, q, 0, nil)
	requireOK(t, err)
	sample := ClockSample{WorkerID: "outside", BootID: "another", MonotonicMS: 1000, UTCMS: q.FromMS, UncertaintyMS: 10}
	raw, err := json.Marshal(sample)
	requireOK(t, err)
	next, err := a.Refresh(ctx, q, 1, []ClockProof{{Sample: sample, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}})
	if err != nil || next.Revision != original.Revision || next.WitnessDigest != original.WitnessDigest {
		t.Fatal("unrelated boot charged a correction", next, err)
	}
}

func TestUsageArchiveFutureClock(t *testing.T) {
	ctx := t.Context()
	s, q, _ := journal(t)
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	db := shiftedClock(t, s, time.Now())
	db.mustExec(t, ctx, `CREATE FUNCTION openshell_test.statement_timestamp() RETURNS timestamptz LANGUAGE SQL STABLE
 AS $$ SELECT pg_catalog.statement_timestamp()+interval '1500 milliseconds' $$`)
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: db.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	c := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 20000, UTCMS: time.Now().Add(time.Second).UnixMilli(), UncertaintyMS: 10}
	b, err := json.Marshal(c)
	requireOK(t, err)
	_, err = a.Refresh(ctx, q, 0, []ClockProof{{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), b...))}})
	if !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("accepted time beyond operator clock", err)
	}
}

type cancelReplay struct{ cancel context.CancelFunc }

func (c cancelReplay) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (c cancelReplay) TraceQueryEnd(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if d.CommandTag.String() == "FETCH 0" {
		c.cancel()
	}
}

func TestUsageArchiveCanceledReplay(t *testing.T) {
	t.Parallel()
	s, q, _ := journal(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := s.db.Config()
	cfg.ConnConfig.Tracer = cancelReplay{cancel}
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: db, Authority: pub}
	requireOK(t, a.Install(ctx))
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	proofs := make([]ClockProof, 4096)
	for i := range proofs {
		c := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: int64(i), UTCMS: q.FromMS + int64(i)}
		b, err := json.Marshal(c)
		requireOK(t, err)
		proofs[i] = ClockProof{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), b...))}
	}
	// A bad final signature makes continued verification after cancellation
	// observable without depending on machine speed.
	proofs[len(proofs)-1].Signature[0] ^= 1
	if _, err = a.Refresh(ctx, q, 0, proofs); !errors.Is(err, context.Canceled) {
		t.Fatal("continued verifying after canceled replay", err)
	}
	if _, err = a.Refresh(t.Context(), q, 0, nil); err != nil {
		t.Fatal("maintenance stayed locked", err)
	}
}

func TestUsageArchiveDisconnectedWriter(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, q, _ := journal(t)
	q.FromMS = time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour).UnixMilli()
	q.ToMS = q.FromMS + 86400000
	a := UsageArchive{DB: s.db}
	requireOK(t, a.Install(ctx))
	client := make(chan net.Conn, 1)
	cfg := s.db.Config()
	cfg.MaxConns = 1
	// Process death prevents pgx from opening a second cancellation socket.
	var dialed atomic.Bool
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, net.ErrClosed
		}
		return dial(ctx, network, address)
	}
	cfg.AfterConnect = func(_ context.Context, c *pgx.Conn) error { client <- c.PgConn().Conn(); return nil }
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	requireOK(t, db.Ping(ctx))
	socket := <-client
	blocker, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer blocker.Rollback(context.Background())
	_, err = blocker.Exec(ctx, "LOCK TABLE openshell_test.usage_retention IN ACCESS EXCLUSIVE MODE")
	requireOK(t, err)
	done := make(chan error, 1)
	go func() { _, err := (UsageArchive{DB: db}).Refresh(ctx, q, 0, nil); done <- err }()
	pid := waitingOn(t, ctx, s, int(blocker.Conn().PgConn().PID()))
	requireOK(t, socket.Close())
	if err := <-done; err == nil {
		t.Fatal("disconnected writer committed")
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		var held bool
		requireOK(t, blocker.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE pid=$1 AND relation='openshell_test.usage_days'::regclass AND granted AND mode='ShareRowExclusiveLock')`, pid).Scan(&held))
		if !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disconnected writer retained global maintenance lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScheduledReconciliation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, events := journal(t)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	from := today.Add(-24 * time.Hour)
	q.FromMS, q.ToMS = from.UnixMilli(), today.UnixMilli()
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: "node", WorkspaceID: "uid", ReservedAt: from.Add(-time.Minute), ConfirmedAt: from.Add(-time.Second), ExpiresAt: from.Add(time.Minute)}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
	events[0].UnixMS, events[1].UnixMS = q.FromMS-250, q.FromMS+1000
	requireOK(t, s.Collect(ctx, "node", events[:1]))
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	status := func(builder string) ReconciliationStatus {
		t.Helper()
		h, err := a.Monitor(ctx, q.TenantID, builder, 2)
		requireOK(t, err)
		return h
	}
	if status("builder").State != "missing" {
		t.Fatal("invented first observation")
	}
	c := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 20000, UTCMS: events[0].UnixMS}
	raw, err := json.Marshal(c)
	requireOK(t, err)
	proofs := []ClockProof{{Sample: c, Signature: ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}}
	run := func() ReconciliationStatus {
		t.Helper()
		r, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, proofs)
		requireOK(t, err)
		return r
	}
	if r := run(); r.PendingDays != 2 || r.State != "pending" || r.ThroughMS != q.ToMS || status("other").State != "missing" {
		t.Fatal("open interval or wrong scope", r)
	}
	if r := run(); r.MaxRevision != 1 {
		t.Fatal("scheduled duplicate spent a revision", r)
	}
	requireOK(t, s.Collect(ctx, "node", events[1:]))
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, nil); err == nil {
		t.Fatal("incomplete bundle overwrote history")
	}
	if r := run(); r.MaxRevision != 2 || r.State != "healthy" || status("builder").State != "healthy" {
		t.Fatal("missing automatic correction", r)
	}
	both := q
	both.FromMS -= 86400000
	history, err := a.Read(ctx, both, true)
	if err != nil || len(history) != 4 || history[1].BuilderMS != 250 || history[3].BuilderMS != 1000 {
		t.Fatal("incorrect cross-midnight replacement", history, err)
	}
	// A manual quarantine must survive a delayed job's older evidence.
	_, err = a.Refresh(ctx, q, 2, nil)
	requireOK(t, err)
	if status("builder").State != "stale" {
		t.Fatal("health ignored newer manual revision")
	}
	before := status("builder")
	if _, err = a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, proofs); err == nil {
		t.Fatal("stale witness bundle replaced manual revision")
	}
	if h := status("builder"); h != before {
		t.Fatal("failed schedule advanced health", h)
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 4, proofs); err == nil {
		t.Fatal("unbounded maintenance window")
	}
}

func TestMonitorUTCOffsetBoundaries(t *testing.T) {
	midnight := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	start := midnight.Add(-5 * time.Second)
	h := ReconciliationStatus{RanAt: start.Add(-time.Hour), ThroughMS: midnight.Add(-24 * time.Hour).UnixMilli()}
	if !h.current(start, start, midnight.Add(-time.Millisecond)) {
		t.Fatal("healthy cycle expired before UTC midnight")
	}
	if h.current(start, start, midnight) {
		t.Fatal("slow response masked an unobserved closed day")
	}
	if h.current(start, start.Add(-3*time.Second), start) || h.current(start, start, start.Add(-time.Second)) {
		t.Fatal("clock rollback went unobserved")
	}
}

func TestUsageArchiveReplayLegacyCorrections(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := legacyCorrectionFixture(t)
	history, err := a.Read(ctx, q, true)
	requireOK(t, err)
	if err := a.Reindex(ctx, q, 2, samples[:1]); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("replayed out of order", err)
	}
	if err := a.Reindex(ctx, q, 1, samples[:1]); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("incomplete proof set approved", err)
	}
	requireOK(t, a.Reindex(ctx, q, 1, samples))
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, samples[:1]); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("incomplete migration permitted safe-looking bundle", err)
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, "another", 1, nil); err != nil {
		t.Fatal("migration blocked another owner", err)
	}
	for i := 0; i < 2; i++ {
		requireOK(t, a.Reindex(ctx, q, 2, samples[:1]))
		requireOK(t, a.Reindex(ctx, q, 1, samples))
	}
	got, err := a.Read(ctx, q, true)
	if err != nil || !slices.Equal(got, history) {
		t.Fatal("changed original receipts", got, err)
	}
	for _, days := range []int{1, 2} {
		if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, days, samples); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("replayed withdrawal forgotten", days, err)
		}
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, samples[:1]); err != nil {
		t.Fatal("reconciled bundle rejected", err)
	}
	if _, err := a.Refresh(ctx, q, 2, samples); err != nil {
		t.Fatal("manual reapproval rejected", err)
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 2, samples); err != nil {
		t.Fatal("reapproved proof rejected", err)
	}
}

func TestUsageArchiveReplayAcrossEmptySet(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := withdrawalFixture(t)
	revisions := [][]ClockProof{samples, nil, samples[:1]}
	for i, proofs := range revisions {
		day, err := a.Refresh(ctx, q, i, proofs)
		if err != nil || day.Revision != i+1 {
			t.Fatal("missing revision", day, err)
		}
	}
	_, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, samples[:1])
	requireOK(t, err)
	_, err = a.DB.Exec(ctx, `ALTER TABLE openshell_test.usage_days DROP COLUMN witness_index,DROP COLUMN masked_index;
 DROP TABLE openshell_test.usage_withdrawals`)
	requireOK(t, err)
	requireOK(t, a.Install(ctx))
	if status, err := a.Monitor(ctx, q.TenantID, q.BuilderID, 1); err != nil || status.State != "stale" {
		t.Fatal("healthy receipt during upgrade", status, err)
	}
	for i, proofs := range revisions {
		requireOK(t, a.Reindex(ctx, q, i+1, proofs))
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, samples); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("forgot withdrawal on empty set", err)
	}
	if _, err := a.ReconcileDays(ctx, q.TenantID, q.BuilderID, 1, samples[:1]); err != nil {
		t.Fatal("lost explicit reinstatement after empty set", err)
	}
}

func TestUsageArchiveRefusesCorrectionGap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, q, samples := withdrawalFixture(t)
	for i, proofs := range [][]ClockProof{samples, samples[:1], samples, samples[:1]} {
		_, err := a.Refresh(ctx, q, i, proofs)
		requireOK(t, err)
	}
	// A missing intermediate index must never replay withdrawal changes
	// behind an already indexed correction or permit further changes.
	_, err := a.DB.Exec(ctx, "UPDATE openshell_test.usage_days SET witness_index=NULL WHERE revision=2")
	requireOK(t, err)
	if err := a.Reindex(ctx, q, 2, samples[:1]); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("indexed past a later correction", err)
	}
	if _, err := a.Refresh(ctx, q, 4, samples); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("appended to a gapped correction history", err)
	}
}
