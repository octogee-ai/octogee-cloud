package openshellservice

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func journal(t testing.TB) (*Service, usage.Query, []usage.Event) {
	t.Helper()
	s := fixture(t)
	// A historical, already fenced placement may have delayed observations.
	at := time.Now().UTC().Add(-90 * time.Second).Truncate(time.Millisecond)
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: "owner", BuilderID: "builder", WorkerID: "node", Phase: "fenced", WorkspaceID: "uid", ReservedAt: at.Add(-time.Second), ConfirmedAt: at, ExpiresAt: at.Add(119 * time.Second), FencedAt: at.Add(60 * time.Second)}
	if _, err := s.db.Exec(t.Context(), "insert into openshell_test.placements(id,body) values ($1,$2)", p.PlacementID, p); err != nil {
		t.Fatal(err)
	}
	q := usage.Query{TenantID: p.TenantID, BuilderID: p.BuilderID, Environment: "test", FromMS: at.UnixMilli(), ToMS: at.UnixMilli() + 60000}
	a := usage.Event{Version: 1, Environment: "test", TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: p.WorkerID, BootID: "boot", Sequence: 1, PlacementID: p.PlacementID, Epoch: 3, WorkloadID: "w", SessionID: "s", AttemptID: "attempt", Kind: usage.SessionStart, UnixMS: q.FromMS, MonotonicMS: 20000}
	b := a
	b.Sequence, b.Kind = 2, usage.SessionStop
	b.UnixMS += 1250
	b.MonotonicMS += 1250
	return s, q, []usage.Event{a, b}
}

func TestUsageOutOfOrderGapAndConcurrentReplay(t *testing.T) {
	s, q, events := journal(t)
	ctx := t.Context()
	events[0].Sequence, events[1].Sequence = 2, 3
	if err := s.Collect(ctx, "node", events); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.BuilderMS != 0 {
		t.Fatal(r, err)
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

func TestUsageInvalidBindingsRollbackEntireBatch(t *testing.T) {
	s, q, events := journal(t)
	ctx := t.Context()
	for _, change := range []func(*usage.Event){
		func(e *usage.Event) { e.TenantID = "another" }, func(e *usage.Event) { e.BuilderID = "other" }, func(e *usage.Event) { e.WorkerID = "another" }, func(e *usage.Event) { e.Epoch++ },
		func(e *usage.Event) { e.PlacementID = "missing" }, func(e *usage.Event) { e.UnixMS = q.FromMS - 1 },
		func(e *usage.Event) { e.UnixMS = q.ToMS; e.Kind = usage.SessionStart }, func(e *usage.Event) { e.UnixMS = time.Now().Add(time.Hour).UnixMilli() },
	} {
		bad := events[1]
		change(&bad)
		if err := s.Collect(ctx, "node", []usage.Event{events[0], bad}); !errors.Is(err, pool.ErrStale) && !errors.Is(err, pool.ErrInvalid) {
			t.Fatal(err)
		}
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.BuilderMS != 0 {
		t.Fatal(r, err)
	}
	if err := s.Collect(ctx, "node", events); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Report(ctx, q); err != nil || r.BuilderMS != 1250 {
		t.Fatal(r, err)
	}
}

func TestUsageQuarantineSurvivesRetry(t *testing.T) {
	for _, problem := range []string{"collision", "clock", "sequence"} {
		t.Run(problem, func(t *testing.T) {
			s, q, events := journal(t)
			ctx := t.Context()
			if err := s.Collect(ctx, "node", events); err != nil {
				t.Fatal(err)
			}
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
