package openshellservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func journal(t testing.TB) (*Service, usage.Query, []usage.Event) {
	t.Helper()
	s := fixture(t)
	// A historical, already fenced placement may have delayed observations.
	at := time.Now().UTC().Add(-90 * time.Second).Truncate(time.Millisecond)
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: "owner", BuilderID: "builder", WorkerID: "node", Phase: "fenced", WorkspaceID: "uid", ReservedAt: at.Add(-time.Second), ConfirmedAt: at, ExpiresAt: at.Add(119 * time.Second), FencedAt: at.Add(60 * time.Second)}
	s.mustExec(t, t.Context(), "insert into openshell_test.placements(id,body) values ($1,$2)", p.PlacementID, p)
	q := usage.Query{TenantID: p.TenantID, BuilderID: p.BuilderID, Environment: "test", FromMS: at.UnixMilli(), ToMS: at.UnixMilli() + 60000}
	a := usage.Event{Version: 1, Environment: "test", TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: p.WorkerID, BootID: "boot", Sequence: 1, PlacementID: p.PlacementID, Epoch: 3, WorkloadID: "w", SessionID: "s", AttemptID: "attempt", Kind: usage.SessionStart, UnixMS: q.FromMS, MonotonicMS: 20000}
	b := a
	b.Sequence, b.Kind = 2, usage.SessionStop
	b.UnixMS += 1250
	b.MonotonicMS += 1250
	return s, q, []usage.Event{a, b}
}

func TestUsageActivePlacementWithoutFence(t *testing.T) {
	t.Parallel()
	s := configured(t)
	ctx := t.Context()
	r, err := s.Command(ctx, request(1))
	requireOK(t, err)
	p := r.Placement
	if _, err := s.apply(ctx, pool.Command{Op: "confirm", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: "uid"}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Inspect(ctx, p.PlacementID)
	if err != nil || st.Placement.Phase != "active" || !st.Placement.FencedAt.IsZero() {
		t.Fatal("active placement", st, err)
	}
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: st.Placement.ConfirmedAt.UnixMilli()}
	q.ToMS = q.FromMS + 5
	awaitDBTime(t, ctx, s, time.UnixMilli(q.ToMS))
	start := usage.Event{Version: 1, Environment: q.Environment, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: p.WorkerID, BootID: "boot", Sequence: 1, PlacementID: p.PlacementID, Epoch: int64(p.Epoch), AttemptID: "attempt", SessionID: "s", WorkloadID: "w", Kind: usage.SessionStart, UnixMS: q.FromMS, MonotonicMS: 100}
	stop := start
	stop.Sequence, stop.Kind, stop.UnixMS, stop.MonotonicMS = 2, usage.SessionStop, q.ToMS, 105
	requireOK(t, s.Collect(ctx, p.WorkerID, []usage.Event{start, stop}))
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.SessionMS != 5 || r.BuilderMS != 5 {
		t.Fatal("serialized placement", r, err)
	}
	// A legacy writer may emit Go's zero timestamp explicitly.
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{fencedAt}','"0001-01-01T00:00:00Z"'::jsonb) WHERE id=$1`, p.PlacementID); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.SessionMS != 5 || r.BuilderMS != 5 {
		t.Fatal("explicit zero fence", r, err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{expiresAt}',to_jsonb($1::timestamptz)) WHERE id=$2`, time.UnixMilli(q.ToMS-1), p.PlacementID); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.SessionMS != 0 || r.BuilderMS != 0 {
		t.Fatal("ignored lease expiry", r, err)
	}
}

func TestUsageCutoffTruncatesFractionBeforeComparison(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", events))
	st, err := s.Inspect(ctx, "lease")
	requireOK(t, err)
	// PostgreSQL rounds the native timestamp to the next millisecond.
	// The journal uses Go UnixMilli, which truncates it instead.
	cutoff := time.UnixMilli(events[1].UnixMS - 1).UTC().Add(999900 * time.Nanosecond)
	for _, field := range []string{"fence", "expiry"} {
		p := st.Placement
		if field == "fence" {
			p.FencedAt = cutoff
		} else {
			p.ExpiresAt = cutoff
		}
		s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
		if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.BuilderMS != 0 || r.SessionMS != 0 {
			t.Errorf("%s: %+v %v", field, r, err)
		}
	}
}

func TestUsageLateStartsKeepSharedBootContiguous(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"fence", "expiry"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			s, q, base := journal(t)
			ctx := t.Context()
			st, err := s.Inspect(ctx, "lease")
			requireOK(t, err)
			other := st.Placement
			other.PlacementID, other.TenantID, other.BuilderID = "second", "another", "another-builder"
			s.mustExec(t, ctx, "INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)", other.PlacementID, other)
			p := st.Placement
			cutoff := time.UnixMilli(q.FromMS + 3).UTC()
			if field == "fence" {
				p.FencedAt = cutoff
			} else {
				p.ExpiresAt = cutoff
			}
			s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id='lease'", p)
			rows := observedSessions(q, base, 5)
			// Keep one valid attempt, then starts on and beyond the boundary.
			rows[2].Kind, rows[3].Kind = usage.WorkloadStart, usage.WorkloadStop
			rows[4].Kind, rows[5].Kind = usage.AllocationStart, usage.AllocationStop
			for i := 2; i < 6; i++ {
				rows[i].SessionID = ""
				if i >= 4 {
					rows[i].WorkloadID = ""
				}
			}
			for i := 8; i < 10; i++ {
				rows[i].TenantID, rows[i].BuilderID, rows[i].PlacementID = other.TenantID, other.BuilderID, other.PlacementID
			}
			for range 2 {
				requireOK(t, s.Collect(ctx, "node", rows))
			}
			if r, err := s.Report(ctx, q); err != nil || r.Pending != 3 || r.SessionMS != 1 || r.BuilderMS != 1 || r.RunningMS != 0 || r.AllocatedMS != 0 {
				t.Fatal(r, err)
			}
			q.TenantID, q.BuilderID = other.TenantID, other.BuilderID
			if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.SessionMS != 1 || r.BuilderMS != 1 {
				t.Fatal(r, err)
			}
		})
	}
}

func TestUsageOutOfOrderGapAndConcurrentReplay(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	events[0].Sequence, events[1].Sequence = 2, 3
	requireOK(t, s.Collect(ctx, "node", events))
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.BuilderMS != 0 {
		t.Fatal(r, err)
	}
	after := q
	after.FromMS = events[1].UnixMS
	if r, err := s.Report(ctx, after); err != nil || r.Pending != 0 || r.BuilderMS != 0 {
		t.Fatalf("closed attempt leaked past its stop: %+v %v", r, err)
	}
	first := events[0]
	first.Sequence, first.Kind, first.WorkloadID, first.SessionID = 1, usage.AllocationStart, "", ""
	first.UnixMS -= 250
	first.MonotonicMS -= 250
	events = append(events, first)
	var g sync.WaitGroup
	for range 8 {
		g.Go(func() {
			if err := s.Collect(ctx, "node", events); err != nil {
				t.Error(err)
			}
		})
	}
	g.Wait()
	r, err := s.Report(ctx, q)
	if err != nil || r.Pending != 1 || r.SessionMS != 1250 || r.BuilderMS != 1250 {
		t.Fatal(r, err)
	}
	q.TenantID = "another"
	if other, err := s.Report(ctx, q); err != nil || len(other.Sessions) != 0 || other.BuilderMS != 0 || other.Pending != 0 {
		t.Fatal(other, err)
	}
}

// Compare the source rows and clock in one snapshot. An empty report
// alone would not reveal an orphan source or an advanced clock floor.
func usageCheckpoint(t *testing.T, s *Service) string {
	t.Helper()
	var snapshot string
	requireOK(t, s.db.QueryRow(t.Context(), `SELECT jsonb_build_array(
		jsonb_agg(s ORDER BY worker,boot),`+usageFloor+`)::text
		FROM openshell_test.usage_sources s`).Scan(&snapshot))
	return snapshot
}

type cancelCollect struct {
	prefix string
	cancel context.CancelFunc
}

type collectQuery struct{}

func (c cancelCollect) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(d.SQL, c.prefix) {
		return context.WithValue(ctx, collectQuery{}, true)
	}
	return ctx
}

func (c cancelCollect) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if d.Err == nil && ctx.Value(collectQuery{}) != nil {
		c.cancel()
	}
}

func TestCanceledCollectionReusesConnection(t *testing.T) {
	s, _, events := journal(t)
	before := usageCheckpoint(t, s)
	for _, step := range []string{"INSERT INTO openshell_test.usage_clock AS c", "UPDATE openshell_test.usage_sources SET recorded"} {
		t.Run(step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := s.db.Config()
			cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 1, 0, 0
			cfg.ConnConfig.Tracer = cancelCollect{step, cancel}
			db, err := pgxpool.NewWithConfig(ctx, cfg)
			requireOK(t, err)
			defer func() {
				closed := make(chan struct{})
				go func() { db.Close(); close(closed) }()
				select {
				case <-closed:
				case <-time.After(2 * time.Second):
					t.Errorf("collector pool close timed out with %d acquired connections", db.Stat().AcquiredConns())
				}
			}()
			collector := &Service{db: db}
			var first, next int
			requireOK(t, db.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&first))
			if err := collector.Collect(ctx, "node", events); !errors.Is(err, context.Canceled) {
				t.Fatal("expected cancellation between statements", err)
			}
			resumed, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			requireOK(t, db.QueryRow(resumed, "SELECT pg_backend_pid()").Scan(&next))
			if first != next || usageCheckpoint(t, s) != before {
				t.Fatal("canceled batch changed state or discarded connection", first, next)
			}
		})
	}
}

func TestUsageInvalidBindingsRollbackEntireBatch(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	before := usageCheckpoint(t, s)
	for _, change := range []func(*usage.Event){
		func(e *usage.Event) { e.TenantID = "another" }, func(e *usage.Event) { e.BuilderID = "other" }, func(e *usage.Event) { e.WorkerID = "another" }, func(e *usage.Event) { e.Epoch++ },
		func(e *usage.Event) { e.PlacementID = "missing" }, func(e *usage.Event) { e.UnixMS = q.FromMS - 1 },
		func(e *usage.Event) { e.BuilderID = "unauthorized"; e.Kind = usage.SessionStart; e.UnixMS = q.ToMS }, func(e *usage.Event) { e.UnixMS = time.Now().Add(time.Hour).UnixMilli() },
	} {
		bad := events[1]
		change(&bad)
		if err := s.Collect(ctx, "node", []usage.Event{events[0], bad}); !errors.Is(err, pool.ErrStale) && !errors.Is(err, pool.ErrInvalid) {
			t.Fatal(err)
		}
		if usageCheckpoint(t, s) != before {
			t.Fatal("invalid batch modified sources or clock")
		}
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.BuilderMS != 0 {
		t.Fatal(r, err)
	}
	requireOK(t, s.Collect(ctx, "node", events))
	if r, err := s.Report(ctx, q); err != nil || r.BuilderMS != 1250 {
		t.Fatal(r, err)
	}
}

func TestUsageQuarantineSurvivesRetry(t *testing.T) {
	t.Parallel()
	for _, problem := range []string{"collision", "clock", "sequence"} {
		t.Run(problem, func(t *testing.T) {
			t.Parallel()
			s, q, events := journal(t)
			ctx := t.Context()
			requireOK(t, s.Collect(ctx, "node", events))
			bad := events[1]
			switch problem {
			case "collision":
				bad.SessionID = "new"
			case "clock":
				bad.Sequence = 3
				bad.UnixMS++
			case "sequence":
				bad.Sequence = 3
				bad.UnixMS--
				bad.MonotonicMS--
			}
			if err := s.Collect(ctx, "node", []usage.Event{bad}); !errors.Is(err, pool.ErrConflict) {
				t.Fatal(err)
			}
			if err := s.Collect(ctx, "node", events); !errors.Is(err, pool.ErrConflict) {
				t.Fatal("conflict overwritten", err)
			}
			if r, err := s.Report(ctx, q); err != nil || r.Pending == 0 || r.SessionMS != 0 {
				t.Fatal(r, err)
			}
		})
	}
}

func observedSessions(q usage.Query, base []usage.Event, n int) []usage.Event {
	events := make([]usage.Event, 0, n*2)
	for i := range n {
		for j, e := range base {
			e.Sequence += int64(i * 2)
			e.AttemptID = fmt.Sprint(i)
			e.SessionID = e.AttemptID
			e.UnixMS = q.FromMS + int64(i*3+j)
			e.MonotonicMS = e.UnixMS - q.FromMS + 20000
			events = append(events, e)
		}
	}
	return events
}

func BenchmarkUsageJournal(b *testing.B) {
	seed := func(b *testing.B) (*Service, usage.Query, []usage.Event) {
		s, q, base := journal(b)
		events := observedSessions(q, base, 128)
		if err := s.Collect(b.Context(), "node", events); err != nil {
			b.Fatal(err)
		}
		return s, q, events
	}
	b.Run("replay256", func(b *testing.B) {
		s, _, events := seed(b)
		for b.Loop() {
			if err := s.Collect(b.Context(), "node", events); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("report256", func(b *testing.B) {
		s, q, _ := seed(b)
		for b.Loop() {
			if r, err := s.Report(b.Context(), q); err != nil || r.Pending != 0 || r.SessionMS != 128 {
				b.Fatal(r, err)
			}
		}
	})
	b.Run("append256", func(b *testing.B) {
		writer, scope, prototype := journal(b)
		events := observedSessions(scope, prototype, 128)
		id := 0
		for b.Loop() {
			id++
			boot := fmt.Sprint(id)
			for i := range events {
				events[i].BootID = boot
			}
			if err := writer.Collect(b.Context(), "node", events); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("appendSameBoot256", func(b *testing.B) {
		writer, scope, base := journal(b)
		events := observedSessions(scope, base, 128)
		var seq int64
		for b.Loop() {
			// Parallel one-millisecond sessions, contiguous within a boot.
			at := seq / 256
			for i := range events {
				e := &events[i]
				e.Sequence = seq + int64(i) + 1
				e.AttemptID = fmt.Sprint(seq + int64(i%128))
				e.SessionID = e.AttemptID
				e.Kind = usage.SessionStart
				offset := at + int64(i/128)
				if i >= 128 {
					e.Kind = usage.SessionStop
				}
				e.UnixMS = scope.FromMS + offset
				e.MonotonicMS = 20000 + offset
			}
			if err := writer.Collect(b.Context(), "node", events); err != nil {
				b.Fatal(err)
			}
			seq += 256
		}
	})
	b.Run("report20000", func(b *testing.B) {
		reader, scope, prototype := journal(b)
		rows := observedSessions(scope, prototype, 10000)
		for len(rows) > 0 {
			n := min(len(rows), 256)
			if err := reader.Collect(b.Context(), "node", rows[:n]); err != nil {
				b.Fatal(err)
			}
			rows = rows[n:]
		}
		for b.Loop() {
			r, err := reader.Report(b.Context(), scope)
			if err != nil || r.Pending != 0 || r.BuilderMS != 10000 || len(r.Sessions) != 10000 {
				b.Fatal(err, r.Pending, r.BuilderMS, len(r.Sessions))
			}
		}
	})
}

func TestUsageLateStopPreservesOtherAttemptsAndResourceEvidence(t *testing.T) {
	t.Parallel()
	s, q, base := journal(t)
	ctx := t.Context()
	facts := observedSessions(q, base, 2)
	late := facts[3]
	late.Sequence = 6
	late.UnixMS = q.ToMS + 1
	late.MonotonicMS = 80001
	retained := facts[2]
	retained.SessionID = ""
	retained.Kind, retained.Sequence = usage.WorkloadStart, 4
	allocation := retained
	allocation.Kind, allocation.Sequence, allocation.WorkloadID = usage.AllocationStart, 5, ""
	retainedStop := retained
	retainedStop.Kind, retainedStop.Sequence, retainedStop.UnixMS, retainedStop.MonotonicMS = usage.WorkloadStop, 7, q.ToMS+2, 80002
	allocationStop := retainedStop
	allocationStop.Kind, allocationStop.Sequence, allocationStop.WorkloadID = usage.AllocationStop, 8, ""
	// Preserve the contiguous journal when the late stop fills the gap.
	earlier := append(facts[:3:3], retained, allocation, retainedStop, allocationStop)
	requireOK(t, s.Collect(ctx, "node", earlier))
	if r, err := s.Report(ctx, q); err != nil || r.SessionMS != 0 {
		t.Fatal(r, err)
	}
	for range 2 {
		requireOK(t, s.Collect(ctx, "node", []usage.Event{late}))
	}
	q.ToMS += 10
	if r, err := s.Report(ctx, q); err != nil || r.SessionMS != 1 || r.Pending != 1 || r.RunningMS != 59999 || r.AllocatedMS != 59999 {
		t.Fatal(r, err)
	}
}

func TestUsageExcludesPostReceiptFactsFromEvidence(t *testing.T) {
	t.Parallel()
	s, q, base := journal(t)
	ctx := t.Context()
	receipt := pool.Receipt{VerifiedAt: time.UnixMilli(q.ToMS + 500).UTC()}
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{receipt}',$1::jsonb)`, receipt); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{usage.AllocationStart, usage.AllocationStop, usage.WorkloadStart, usage.WorkloadStop, usage.SessionStart, usage.SessionStop} {
		e := base[1]
		e.Sequence = int64(i + 1)
		e.Kind, e.UnixMS, e.MonotonicMS = kind, q.ToMS+501+int64(i), 80501+int64(i)
		if kind != usage.SessionStop && kind != usage.SessionStart {
			e.SessionID = ""
		}
		if kind == usage.AllocationStop || kind == usage.AllocationStart {
			e.WorkloadID = ""
		}
		if err := s.Collect(ctx, "node", []usage.Event{e}); err != nil {
			t.Fatal(kind, err)
		}
	}
	q.ToMS += 2000
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.BuilderMS != 0 || r.RunningMS != 0 || r.AllocatedMS != 0 || r.SessionMS != 0 || len(r.Sessions) != 0 {
		t.Fatal(r, err)
	}
}

func TestLegacyCollectorAfterMigration(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_sources(worker,boot,anchor,recorded,highest)
 VALUES ('node', 'boot', $1, 2, 2)`, events[0].UnixMS-events[0].MonotonicMS)
	for _, e := range events {
		s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_events(worker,boot,seq,tenant,builder,elapsed,body)
 VALUES('node','boot',$1,'owner','builder',$2,$3)`, e.Sequence, e.MonotonicMS, e)
	}
	var floor time.Time
	if err := s.db.QueryRow(ctx, "SELECT "+usageFloor).Scan(&floor); err != nil || floor.UnixMilli() != events[1].UnixMS {
		t.Fatal("legacy clock not maintained", floor, err)
	}
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_post_receipt VALUES ('node','boot',1),('node','boot',2)`)
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.BuilderMS != 0 {
		t.Fatal("legacy markers ignored", r, err)
	}
}

func TestReportSkipsLargeExcludedHistory(t *testing.T) {
	s, q, events := journal(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", events))
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_events(worker,boot,seq,tenant,builder,elapsed,body,excluded)
 SELECT 'node','boot',i,'owner','builder',$2,$1::jsonb||jsonb_build_object('sequence',i),true FROM generate_series(3,50003) i`, events[1], events[1].MonotonicMS)
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_sources(worker,boot,anchor)
 SELECT 'node','retired-'||i,0 FROM generate_series(1,5001) i`)
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_post_receipt_facts
 SELECT worker,boot,sha256(convert_to(($1::jsonb||jsonb_build_object('bootId',boot))::text,'UTF8'))
 FROM openshell_test.usage_sources WHERE boot LIKE 'retired-%'`, events[1])
	s.mustExec(t, ctx, `UPDATE openshell_test.usage_sources SET conflict=jsonb_build_array($1::jsonb||jsonb_build_object('bootId',boot)) WHERE boot LIKE 'retired-%'`, events[1])
	var excluded int
	requireOK(t, s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.usage_disputes WHERE excluded").Scan(&excluded))
	if excluded != 5001 {
		t.Fatal("initial disputes missing visibility", excluded)
	}
	s.mustExec(t, ctx, "ANALYZE openshell_test.usage_disputes")
	s.mustExec(t, ctx, "ANALYZE openshell_test.usage_events")
	var plan string
	if err := s.db.QueryRow(ctx, `EXPLAIN (FORMAT JSON) SELECT body FROM openshell_test.usage_disputes WHERE body->>'tenantId'='owner' AND body->>'builderId'='builder' AND NOT excluded LIMIT 50001`).Scan(&plan); err != nil || !strings.Contains(plan, "os_dispute_visible") {
		t.Fatal("dispute visibility", plan, err)
	}
	if err := s.db.QueryRow(ctx, `EXPLAIN (FORMAT JSON) SELECT body FROM openshell_test.usage_events WHERE tenant='owner' AND builder='builder' AND NOT excluded LIMIT 50001`).Scan(&plan); err != nil || !strings.Contains(plan, "os_usage_visible") {
		t.Fatal("visible history not indexed", err, plan)
	}
	if r, err := s.Report(ctx, q); err != nil || r.BuilderMS != 1250 || r.Pending != 0 {
		t.Fatal(r, err)
	}
}

func TestReceiptExclusionBoundToPayloadAcrossDisputes(t *testing.T) {
	t.Parallel()
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			t.Parallel()
			s, q, base := journal(t)
			ctx := t.Context()
			valid := base[1]
			rejected := valid
			rejected.PlacementID, rejected.TenantID = "retired", "former"
			receipt := pool.Receipt{VerifiedAt: time.UnixMilli(q.FromMS + 1).UTC()}
			s.mustExec(t, ctx, `INSERT INTO openshell_test.placements(id,body)
    SELECT 'retired',body||jsonb_build_object('placementId','retired','tenantId','former','receipt',$1::jsonb)
    FROM openshell_test.placements WHERE id='lease'`, receipt)
			first, second := valid, rejected
			if reverse {
				first, second = second, first
			}
			if err := s.Collect(ctx, "node", []usage.Event{first, second}); !errors.Is(err, pool.ErrConflict) {
				t.Fatal(err)
			}
			rejected.AttemptID = "changed"
			if err := s.Collect(ctx, "node", []usage.Event{rejected}); !errors.Is(err, pool.ErrConflict) {
				t.Fatal(err)
			}
			if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.BuilderMS != 0 {
				t.Fatal("lost valid disputed payload", r, err)
			}
			q.TenantID = "former"
			if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.BuilderMS != 0 {
				t.Fatal("included rejected dispute", r, err)
			}
		})
	}
}

func TestPostReceiptSequencePreservesNextTenant(t *testing.T) {
	t.Parallel()
	s, proof, late := removedPlacement(t)
	ctx := t.Context()
	if _, err := s.Verify(ctx, proof); err != nil {
		t.Fatal(err)
	}
	forged := late
	forged.TenantID = "wrong"
	if err := s.Collect(ctx, "node", []usage.Event{forged}); !errors.Is(err, pool.ErrStale) {
		t.Fatal("accepted wrong owner", err)
	}
	for range 2 {
		requireOK(t, s.Collect(ctx, "node", []usage.Event{late}))
	}
	if _, err := s.Verify(ctx, proof); err != nil {
		t.Fatal("receipt replay", err)
	}
	c := request(905)
	c.TenantID = "other"
	r, err := s.Command(ctx, c)
	requireOK(t, err)
	p := r.Placement
	confirmed, err := s.apply(ctx, pool.Command{Op: "confirm", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: "next"})
	requireOK(t, err)
	start := late
	start.Sequence++
	start.PlacementID, start.TenantID, start.BuilderID, start.Epoch = p.PlacementID, p.TenantID, p.BuilderID, int64(p.Epoch)
	start.Kind, start.WorkloadID, start.SessionID = usage.SessionStart, "work", "session"
	start.UnixMS = confirmed.Placement.ConfirmedAt.UnixMilli()
	start.MonotonicMS += start.UnixMS - late.UnixMS
	stop := start
	stop.Sequence++
	stop.Kind = usage.SessionStop
	stop.UnixMS += 5
	stop.MonotonicMS += 5
	awaitDBTime(t, ctx, s, time.UnixMilli(stop.UnixMS))
	requireOK(t, s.Collect(ctx, "node", []usage.Event{start, stop}))
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: start.UnixMS, ToMS: stop.UnixMS}
	if report, err := s.Report(ctx, q); err != nil || report.BuilderMS != 5 || report.Pending != 0 {
		t.Fatal(report, err)
	}
	late.AttemptID = "changed"
	if err := s.Collect(ctx, "node", []usage.Event{late}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("changed replay", err)
	}
	if _, err := s.Verify(ctx, proof); err != nil {
		t.Fatal("receipt replay after dispute", err)
	}
}

func TestConflictingSequenceQuarantinesAllOwners(t *testing.T) {
	t.Parallel()
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			t.Parallel()
			s, q, original := journal(t)
			ctx := t.Context()
			st, err := s.Inspect(ctx, "lease")
			requireOK(t, err)
			p := st.Placement
			p.PlacementID, p.TenantID, p.BuilderID = "lease2", "owner2", "builder2"
			if _, err = s.db.Exec(ctx, "INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)", p.PlacementID, p); err != nil {
				t.Fatal(err)
			}
			other := append([]usage.Event(nil), original...)
			for i := range other {
				other[i].PlacementID, other[i].TenantID, other[i].BuilderID = p.PlacementID, p.TenantID, p.BuilderID
			}
			if reverse {
				original, other = other, original
			}
			requireOK(t, s.Collect(ctx, "node", original))
			if err := s.Collect(ctx, "node", other); !errors.Is(err, pool.ErrConflict) {
				t.Fatal(err)
			}
			p.PlacementID, p.TenantID, p.BuilderID = "lease3", "owner3", "builder3"
			if _, err = s.db.Exec(ctx, "INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)", p.PlacementID, p); err != nil {
				t.Fatal(err)
			}
			third := append([]usage.Event(nil), original...)
			for i := range third {
				third[i].PlacementID, third[i].TenantID, third[i].BuilderID = p.PlacementID, p.TenantID, p.BuilderID
			}
			for range 2 {
				if err := s.Collect(ctx, "node", third); !errors.Is(err, pool.ErrConflict) {
					t.Fatal(err)
				}
			}
			for _, owner := range []usage.Event{original[0], other[0], third[0]} {
				q.TenantID, q.BuilderID = owner.TenantID, owner.BuilderID
				if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.SessionMS != 0 || len(r.Sessions) > 0 {
					t.Fatal(r, err)
				}
			}
			q.BuilderID = "unrelated"
			if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 {
				t.Fatal(r, err)
			}
		})
	}
}

func TestUsageClockInversionAcrossMissingSequence(t *testing.T) {
	t.Parallel()
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse-%t", reverse), func(t *testing.T) {
			t.Parallel()
			s, q, events := journal(t)
			events[0].Sequence, events[1].Sequence = 3, 1
			if reverse {
				events[0], events[1] = events[1], events[0]
			}
			requireOK(t, s.Collect(t.Context(), "node", events[:1]))
			if err := s.Collect(t.Context(), "node", events[1:]); !errors.Is(err, pool.ErrConflict) {
				t.Fatalf("undetected journal inversion: %v", err)
			}
			if err := s.Collect(t.Context(), "node", events[:1]); !errors.Is(err, pool.ErrConflict) {
				t.Fatal("lost quarantine", err)
			}
			if r, err := s.Report(t.Context(), q); err != nil || r.Pending != 1 || r.BuilderMS != 0 {
				t.Fatal(r, err)
			}
		})
	}
}

func TestUsageSameMillisecondFenceReplay(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	e := events[0]
	e.UnixMS = q.ToMS - 1
	e.Kind, e.SessionID = usage.WorkloadStart, ""
	requireOK(t, s.Collect(ctx, "node", []usage.Event{e}))
	// A prior start and the later fence can have indistinguishable
	// millisecond timestamps. Only the already committed start can count.
	fence := time.UnixMilli(e.UnixMS).UTC().Add(900 * time.Microsecond)
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{fencedAt}',to_jsonb($1::timestamptz))`, fence); err != nil {
		t.Fatal(err)
	}
	if err := s.Collect(ctx, "node", []usage.Event{e}); err != nil {
		t.Fatal("committed fact refused", err)
	}
	late := e
	late.Sequence, late.AttemptID = 2, "late"
	stop := e
	stop.Sequence, stop.Kind = 3, usage.WorkloadStop
	stop.UnixMS += 2
	stop.MonotonicMS += 2
	lateStop := stop
	lateStop.Sequence, lateStop.AttemptID = 4, late.AttemptID
	lateStop.MonotonicMS += 3
	lateStop.UnixMS += 3
	requireOK(t, s.Collect(ctx, "node", []usage.Event{late, stop, lateStop}))
	q.ToMS += 5
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.RunningMS != 2 {
		t.Fatal("wrong start eligibility on replay", r, err)
	}
}

func TestUsageSameMillisecondFenceDisputedReplay(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	primary := events[0]
	primary.UnixMS = q.ToMS - 1
	requireOK(t, s.Collect(ctx, "node", []usage.Event{primary}))
	initial, additional := primary, primary
	initial.AttemptID, additional.AttemptID = "initial", "additional"
	for _, batch := range [][]usage.Event{{primary, initial}, {additional}} {
		if err := s.Collect(ctx, "node", batch); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("expected dispute", err)
		}
	}
	assertStored := func(events ...usage.Event) {
		t.Helper()
		var copies int
		requireOK(t, s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.usage_disputes WHERE body=$1::jsonb", primary).Scan(&copies))
		if copies != 0 {
			t.Fatal("primary copied into disputes", copies)
		}
		for _, e := range events {
			var count int
			requireOK(t, s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.usage_disputes WHERE body=$1::jsonb AND NOT excluded", e).Scan(&count))
			if count != 1 {
				t.Fatalf("got %d copies of %v", count, e)
			}
		}
	}
	assertStored(initial, additional)
	// Reopen a pre-index journal. The original dispute is still in
	// the source array, and exact primary copies must stay out.
	s.mustExec(t, ctx, "DROP TRIGGER index_conflict ON openshell_test.usage_sources")
	s.mustExec(t, ctx, "DELETE FROM openshell_test.usage_disputes WHERE body=$1::jsonb", initial)
	_, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	assertStored(initial, additional)
	fence := time.UnixMilli(primary.UnixMS).UTC().Add(900 * time.Microsecond)
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{fencedAt}',to_jsonb($1::timestamptz))`, fence); err != nil {
		t.Fatal(err)
	}
	for _, e := range []usage.Event{primary, initial, additional} {
		if err := s.Collect(ctx, "node", []usage.Event{e}); !errors.Is(err, pool.ErrConflict) {
			t.Errorf("replay %s: %v", e.AttemptID, err)
		}
	}
	assertStored(initial, additional)
	changed := additional
	changed.SessionID = "changed"
	if err := s.Collect(ctx, "node", []usage.Event{initial, changed}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("lost sequence conflict", err)
	}
	assertStored(initial, additional, changed)
}

func TestReportBudgetCountsDistinctFacts(t *testing.T) {
	s, q, events := journal(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", events[:1]))
	losing := events[0]
	losing.AttemptID = "other"
	// This dispute contains both primary records, including a new stop,
	// and two copies of one losing payload with the first sequence.
	if err := s.Collect(ctx, "node", []usage.Event{losing, events[0], events[1], losing}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal(err)
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 2 {
		t.Fatal(r, err)
	}
	third := losing
	third.AttemptID = "third"
	for range 2 {
		if err := s.Collect(ctx, "node", []usage.Event{events[0], losing, third, third, events[1]}); !errors.Is(err, pool.ErrConflict) {
			t.Fatal(err)
		}
	}
	// Seed the rest of the 50k replay budget without 196 round trips.
	filler := events[0]
	filler.BootID = "filler"
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_sources(worker,boot,anchor,recorded,highest)
 VALUES ('node', 'filler', $1, 49996, 49996)`, filler.UnixMS-filler.MonotonicMS)
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_events(worker,boot,seq,tenant,builder,elapsed,body)
 SELECT 'node','filler',i,'owner','builder',$2,$1::jsonb || jsonb_build_object('sequence',i,'attemptId',i::text)
 FROM generate_series(1,49996) i`, filler, filler.MonotonicMS)
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 49999 {
		t.Fatal(r.Pending, err)
	}
	fourth := third
	fourth.AttemptID = "fourth"
	if err := s.Collect(ctx, "node", []usage.Event{fourth}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.Report(ctx, q); !errors.Is(err, ErrReportLimit) {
		t.Fatal("missing distinct losing fact", err)
	}
}

func TestLegacyConflictWhileCollecting(t *testing.T) {
	t.Parallel()
	s, _, events := journal(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", events))
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	work, cancel := context.WithCancel(ctx)
	var collectors sync.WaitGroup
	defer collectors.Wait()
	defer tx.Rollback(ctx)
	defer cancel()
	_, err = tx.Exec(ctx, "SELECT FROM openshell_test.usage_sources FOR UPDATE")
	requireOK(t, err)
	done := make(chan error, 1)
	collectors.Go(func() { done <- s.Collect(work, "node", events) })
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	_, err = tx.Exec(ctx, "UPDATE openshell_test.usage_sources SET conflict=$1", events)
	requireOK(t, err)
	requireOK(t, tx.Commit(ctx))
	if err := <-done; !errors.Is(err, pool.ErrConflict) {
		t.Fatal(err)
	}
}

func TestUsageGapFillsBeforeConcurrentNewerBatch(t *testing.T) {
	t.Parallel()
	s, q, events := journal(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", events[1:]))
	newer := events[1]
	newer.Sequence, newer.Kind, newer.SessionID, newer.WorkloadID = 3, usage.AllocationStop, "", ""
	newer.UnixMS++
	newer.MonotonicMS++
	// Hold the boot row so the gap fill has to queue before a newer batch.
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	work, cancel := context.WithCancel(ctx)
	var collectors sync.WaitGroup
	defer collectors.Wait()
	defer tx.Rollback(ctx)
	defer cancel()
	if _, err := tx.Exec(ctx, "SELECT FROM openshell_test.usage_sources WHERE worker='node' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	collectors.Go(func() { results <- s.Collect(work, "node", events[:1]) })
	first := waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	collectors.Go(func() { results <- s.Collect(work, "node", []usage.Event{newer}) })
	waitingOn(t, ctx, s, first)
	requireOK(t, tx.Commit(ctx))
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	var rows int
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.usage_events WHERE worker='node'").Scan(&rows); err != nil || rows != 3 {
		t.Fatal(rows, err)
	}
	var recorded, highest int
	requireOK(t, s.db.QueryRow(ctx, "SELECT recorded,highest FROM openshell_test.usage_sources WHERE worker='node' AND boot='boot'").Scan(&recorded, &highest))
	if r, err := s.Report(ctx, q); err != nil || recorded != 3 || highest != 3 || r.SessionMS != 1250 {
		t.Fatal(recorded, highest, r, err)
	}
}

func requireOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
