package openshellservice

import (
	"context"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

func TestControllerAllocationLifecycle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := configured(t)
	s, err := NewWithAllocationMeter(ctx, base.db, testRoutes(), true)
	requireOK(t, err)
	dir := t.TempDir()
	attachFixture(t, s, dir)
	c := request(1)
	s.mustCommand(t, ctx, c)
	st, err := s.Inspect(ctx, c.PlacementID)
	requireOK(t, err)
	p := st.Placement
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: p.ReservedAt.UnixMilli(), ToMS: p.ExpiresAt.Add(time.Minute).UnixMilli()}
	check := func(s *Service, q usage.Query, pending int, allocated int64) {
		t.Helper()
		r, err := s.Report(ctx, q)
		if err != nil || r.Pending != pending || r.AllocatedMS != allocated || r.SessionMS != 0 || r.RunningMS != 0 || r.BuilderMS != 0 {
			t.Fatalf("expected pending %d allocated %d, got %+v err %v", pending, allocated, r, err)
		}
	}
	check(s, q, 0, 0)
	external := usage.Event{Version: 1, Environment: q.Environment, TenantID: q.TenantID, BuilderID: q.BuilderID, WorkerID: p.WorkerID, PlacementID: p.PlacementID, Epoch: int64(p.Epoch), AttemptID: "outside", BootID: "boot", Sequence: 1, UnixMS: q.FromMS, Kind: usage.AllocationStart}
	requireOK(t, base.Collect(ctx, p.WorkerID, []usage.Event{external}))
	check(s, q, 0, 0)
	requireOK(t, s.Reconcile(ctx, p.PlacementID))
	check(s, q, 1, 0)
	other := q
	other.TenantID = "another"
	check(s, other, 0, 0)
	other = q
	other.BuilderID = "another"
	check(s, other, 0, 0)
	// An ordinary restart must finish existing intervals even if switched off.
	resumed, err := New(ctx, base.db, testRoutes())
	requireOK(t, err)
	attachFixture(t, resumed, dir)
	resumed.mustCommand(t, ctx, c)
	requireOK(t, resumed.Reconcile(ctx, p.PlacementID))
	resumed.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch})
	check(resumed, q, 1, 0)
	st, err = resumed.Inspect(ctx, p.PlacementID)
	requireOK(t, err)
	awaitDBTime(t, ctx, resumed, st.Placement.FencedAt.Add(3*time.Millisecond))
	for range 2 {
		requireOK(t, resumed.Reconcile(ctx, p.PlacementID))
	}
	st, err = resumed.Inspect(ctx, p.PlacementID)
	requireOK(t, err)
	start, stop := st.Placement.ConfirmedAt.UnixMilli(), st.RemovedAt.UnixMilli()
	check(resumed, q, 0, stop-start)
	clipped := q
	clipped.FromMS, clipped.ToMS = stop-2, stop+1
	check(resumed, clipped, 0, 2)
	clipped.FromMS = stop
	check(resumed, clipped, 0, 0)
	// A retracted stop must not turn an interval of unknown occupancy into usage.
	requireOK(t, resumed.Recheck(ctx, p.PlacementID, 0))
	check(resumed, q, 1, 0)
}

func TestSessionEvidenceOffset(t *testing.T) {
	observed := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC).UnixMilli()
	for _, valid := range []string{"2026-01-02T12:00:00Z", "2026-01-02T17:30:00.123456789+05:30"} {
		if lateSessionStop(observed, valid, valid) {
			t.Fatalf("rejected valid cutoff %q", valid)
		}
	}
	for _, bad := range []string{"2026-01-02T12:00:00-00:60", "2026-01-02T12:00:00-24:00",
		"2026-01-02T12:00:00,5Z", "2026-01-02T12:00:00.1234567891Z"} {
		if !lateSessionStop(observed, bad, "") || !lateSessionStop(observed, "2026-01-02T12:00:01Z", bad) {
			t.Fatalf("accepted malformed cutoff %q", bad)
		}
	}
}

func completedAllocations(t *testing.T) (*Service, Status, Status) {
	t.Helper()
	ctx := t.Context()
	s, err := NewWithAllocationMeter(ctx, configured(t).db, testRoutes(), true)
	requireOK(t, err)
	attachFixture(t, s, t.TempDir())
	roundTrip(t, s, 1, true)
	roundTrip(t, s, 2, true)
	first, err := s.Inspect(ctx, request(1).PlacementID)
	requireOK(t, err)
	second, err := s.Inspect(ctx, request(2).PlacementID)
	requireOK(t, err)
	return s, first, second
}

// Invalid evidence for one placement must not hide unrelated valid usage
// in the same owner's window.
func TestInvalidAllocationEvidence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, first, second := completedAllocations(t)
	p := first.Placement
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: p.ReservedAt.UnixMilli(), ToMS: second.RemovedAt.UnixMilli() + 1}
	want := second.RemovedAt.UnixMilli() - second.Placement.ConfirmedAt.UnixMilli()
	check := func(t *testing.T) {
		t.Helper()
		if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.AllocatedMS != want || want <= 0 {
			t.Fatalf("expected one pending and %d valid ms, got %+v %v", want, r, err)
		}
	}
	for _, field := range []string{"reservedAt", "confirmedAt", "expiresAt", "fencedAt"} {
		t.Run(field, func(t *testing.T) {
			s.mustExec(t, ctx, `UPDATE openshell_test.placements SET body=jsonb_set($2::jsonb,ARRAY[$3::text],'"not-a-time"') WHERE id=$1`, p.PlacementID, p, field)
			check(t)
		})
	}
	t.Run("invalid-offset", func(t *testing.T) {
		// -00:60 normalizes to -01:00 in time.Parse. Without syntax
		// validation the shifted expiry would still admit the interval.
		expiry := p.ExpiresAt.UTC().Format("2006-01-02T15:04:05.999999999") + "-00:60"
		s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=jsonb_set($2::jsonb,'{expiresAt}',to_jsonb($3::text)) WHERE id=$1", p.PlacementID, p, expiry)
		check(t)
	})
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$2 WHERE id=$1", p.PlacementID, p)
	for _, missing := range []string{"creation", "removal"} {
		t.Run(missing, func(t *testing.T) {
			s.mustExec(t, ctx, `UPDATE openshell_test.allocations SET creating=$2,removing=$3 WHERE placement=$1`, p.PlacementID, missing != "creation", missing != "removal")
			check(t)
		})
	}
	t.Run("infinite", func(t *testing.T) {
		s.mustExec(t, ctx, `UPDATE openshell_test.allocations SET creating=true,removing=true,stopped_at='infinity' WHERE placement=$1`, p.PlacementID)
		check(t)
	})
}

// A legacy worker shares one sequence across allocation and session facts.
// Admit legacy evidence for ordering even when the controller owns duration.
func TestLegacyAllocationSequence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, session := journal(t)
	start := session[0]
	start.Kind, start.WorkloadID, start.SessionID = usage.AllocationStart, "", ""
	start.PlacementID, start.TenantID, start.BuilderID = "managed", "other", "other-builder"
	start.UnixMS -= 100
	start.MonotonicMS -= 100
	stop := start
	stop.Kind, stop.Sequence = usage.AllocationStop, 2
	stop.UnixMS += 10
	stop.MonotonicMS += 10
	session[0].Sequence, session[1].Sequence = 3, 4
	p := pool.Placement{PlacementID: start.PlacementID, TenantID: start.TenantID, BuilderID: start.BuilderID, WorkerID: start.WorkerID, Epoch: uint64(start.Epoch), ReservedAt: time.UnixMilli(start.UnixMS), ConfirmedAt: time.UnixMilli(start.UnixMS + 1), ExpiresAt: time.UnixMilli(q.ToMS), FencedAt: time.UnixMilli(stop.UnixMS - 1)}
	s.mustExec(t, ctx, "INSERT INTO openshell_test.placements(id,body,removed_at) VALUES($1,$2,$3)", p.PlacementID, p, time.UnixMilli(stop.UnixMS))
	s.mustExec(t, ctx, `INSERT INTO openshell_test.allocations(placement,tenant,builder,worker,epoch,creating,removing,started_at,stopped_at)
	VALUES($1,$2,$3,$4,$5,true,true,$6,$7)`, p.PlacementID, p.TenantID, p.BuilderID, p.WorkerID, p.Epoch, p.ConfirmedAt, time.UnixMilli(stop.UnixMS))
	invalid := start
	invalid.Epoch++
	if err := s.Collect(ctx, "node", []usage.Event{invalid}); !errors.Is(err, pool.ErrStale) {
		t.Fatal("accepted wrong generation", err)
	}
	requireOK(t, s.Collect(ctx, "node", []usage.Event{start}))
	requireOK(t, s.Collect(ctx, "node", session))
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.SessionMS != 0 {
		t.Fatal("missing sequence should still block session", r, err)
	}
	for range 2 {
		requireOK(t, s.Collect(ctx, "node", []usage.Event{start, stop, session[0], session[1]}))
	}
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.SessionMS != 1250 || r.BuilderMS != 1250 {
		t.Fatal("legacy sequence blocked unrelated session", r, err)
	}
	managed := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: start.UnixMS, ToMS: q.ToMS}
	checkManaged := func() {
		t.Helper()
		if r, err := s.Report(ctx, managed); err != nil || r.Pending != 0 || r.AllocatedMS != 9 {
			t.Fatal("only controller duration should count", r, err)
		}
	}
	checkManaged()
	var excluded, post int
	requireOK(t, s.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE excluded), (SELECT count(*) FROM openshell_test.usage_post_receipt) FROM openshell_test.usage_events`).Scan(&excluded, &post))
	if excluded != 2 || post != 0 {
		t.Fatal("incorrect exclusion reason", excluded, post)
	}
	for _, attempt := range []string{"initial", "later"} {
		start.AttemptID = attempt
		if err := s.Collect(ctx, "node", []usage.Event{start}); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("lost dispute", err)
		}
	}
	requireOK(t, s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.usage_disputes WHERE excluded").Scan(&excluded))
	if excluded != 2 {
		t.Fatal("disputes missing exclusion", excluded)
	}
	checkManaged()
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.SessionMS != 0 {
		t.Fatal("conflicting sequence should quarantine boot", r, err)
	}
}

// Two successive reservations belong to one Builder. A downlevel collector
// persisted a second clock for only the first of them.
func TestAllocationLegacyConflictWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, first, second := completedAllocations(t)
	p := first.Placement
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: first.RemovedAt.UnixMilli(), ToMS: second.RemovedAt.UnixMilli() + 1}
	external := usage.Event{Version: 1, Environment: q.Environment, TenantID: p.TenantID, BuilderID: p.BuilderID, WorkerID: p.WorkerID, PlacementID: p.PlacementID, Epoch: int64(p.Epoch), AttemptID: "legacy", BootID: "boot", Sequence: 1, Kind: usage.AllocationStart, UnixMS: p.ReservedAt.UnixMilli()}

	s.mustExec(t, ctx, "INSERT INTO openshell_test.usage_sources(worker,boot,anchor,recorded,highest) VALUES ('node', 'boot', $1, 2, 2)", external.UnixMS)
	last := external
	last.Sequence, last.Kind, last.UnixMS, last.MonotonicMS = 2, usage.AllocationStop, external.UnixMS+1, 1
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_events(worker,boot,seq,tenant,builder,elapsed,body)
	VALUES('node','boot',1,'owner','builder',0,$1),('node','boot',2,'owner','builder',1,$2)`, external, last)
	// Model pre-upgrade entries stored before the exclusion triggers existed.
	s.mustExec(t, ctx, "UPDATE openshell_test.usage_events SET excluded=false WHERE boot='boot'")
	expected := second.RemovedAt.UnixMilli() - second.Placement.ConfirmedAt.UnixMilli()
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.AllocatedMS != expected || expected <= 0 {
		t.Fatal("legacy source blocked later usage", r, err)
	}
	q.FromMS = p.ReservedAt.UnixMilli()
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.AllocatedMS != expected {
		t.Fatal("conflicting clocks should count once as pending", r, err)
	}
	q.ToMS = q.FromMS
	q.FromMS -= 1000
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.AllocatedMS != 0 {
		t.Fatal("legacy source blocked earlier usage", r, err)
	}
}

func TestAllocationOptInNeverReassignsLegacyPlacement(t *testing.T) {
	t.Parallel()
	s := configured(t)
	c := request(1)
	ctx := t.Context()
	r, err := s.Command(ctx, c)
	requireOK(t, err)
	p := r.Placement
	upgraded, err := NewWithAllocationMeter(ctx, s.db, testRoutes(), true)
	requireOK(t, err)
	upgraded.mustCommand(t, ctx, c)
	first := usage.Event{Version: 1, Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, WorkerID: p.WorkerID, PlacementID: p.PlacementID, Epoch: int64(p.Epoch), AttemptID: "provider", BootID: "boot", Sequence: 1, UnixMS: p.ReservedAt.UnixMilli(), Kind: usage.AllocationStart}
	last := first
	last.Kind, last.Sequence, last.MonotonicMS, last.UnixMS = usage.AllocationStop, 2, 3, first.UnixMS+3
	awaitDBTime(t, ctx, s, time.UnixMilli(last.UnixMS))
	requireOK(t, upgraded.Collect(ctx, p.WorkerID, []usage.Event{first, last}))
	q := usage.Query{Environment: "test", TenantID: c.TenantID, BuilderID: c.BuilderID, FromMS: first.UnixMS, ToMS: last.UnixMS}
	if report, err := upgraded.Report(ctx, q); err != nil || report.AllocatedMS != 3 || report.Pending != 0 {
		t.Fatal(report, err)
	}
}

// Ambiguous provider retries and implausible removal clocks must not turn
// later observations of an empty inventory into retained runtime.
func TestAllocationUncertainRemoval(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"clock", "retry", "retry-clock", "identity", "reservation-after-stop", "reservation-after-confirmation", "reservation-missing"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			base := configured(t)
			s, err := NewWithAllocationMeter(ctx, base.db, testRoutes(), true)
			requireOK(t, err)
			resume := make(chan struct{})
			close(resume)
			b := &heldCleanup{started: make(chan string, 1), resume: resume}
			s.routes["node"] = route{"realm", b}
			c := request(2)
			s.mustCommand(t, ctx, c)
			requireOK(t, s.Reconcile(ctx, c.PlacementID))
			s.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: c.PlacementID, WorkerID: "node", Realm: "realm", Epoch: c.Epoch})
			st, err := s.Inspect(ctx, c.PlacementID)
			requireOK(t, err)
			p := st.Placement
			awaitDBTime(t, ctx, s, p.ConfirmedAt.Add(3*time.Millisecond))
			switch mode {
			case "clock":
				// An independent controller clock must catch a forward step even if
				// the cleanup transaction and the reporting query see the same time.
				s = shiftedClock(t, s, p.ConfirmedAt.Add(time.Hour))
			case "retry", "retry-clock":
				// Simulate a lost cleanup commit after the provider call returned.
				s.mustExec(t, ctx, `CREATE FUNCTION openshell_test.lost_removal() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'lost'; END $$;
 CREATE CONSTRAINT TRIGGER lost AFTER UPDATE ON openshell_test.placements DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW WHEN (NEW.removed_at IS NOT NULL) EXECUTE FUNCTION openshell_test.lost_removal()`)
				err = s.Reconcile(ctx, c.PlacementID)
				if err == nil {
					t.Fatal("expected rejected commit")
				}
				select {
				case id := <-b.started:
					if id != c.PlacementID {
						t.Fatal("unexpected cleanup target", id)
					}
				default:
					t.Fatal("reconciliation failed before provider cleanup", err)
				}
				s.mustExec(t, ctx, "DROP TRIGGER lost ON openshell_test.placements")
				if mode == "retry-clock" {
					s = shiftedClock(t, s, p.ConfirmedAt.Add(time.Hour))
				}
			}
			requireOK(t, s.Reconcile(ctx, c.PlacementID))
			closed, err := s.Inspect(ctx, c.PlacementID)
			requireOK(t, err)
			if closed.RemovedAt == nil {
				t.Fatal("missing provider removal")
			}
			q := usage.Query{Environment: "test", TenantID: c.TenantID, BuilderID: c.BuilderID, FromMS: p.ReservedAt.UnixMilli(), ToMS: p.ExpiresAt.UnixMilli()}
			switch mode {
			case "identity":
				s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=jsonb_set(body,'{epoch}','999') WHERE id=$1", c.PlacementID)
			case "reservation-missing":
				s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=body-'reservedAt' WHERE id=$1", c.PlacementID)
			case "reservation-after-stop", "reservation-after-confirmation":
				// Corrupt reservation evidence must neither hide this pair from
				// the report nor allow it to contribute any duration.
				reserved := p.ConfirmedAt.Add(time.Microsecond)
				if mode == "reservation-after-stop" {
					reserved = closed.RemovedAt.Add(2 * time.Millisecond)
					q.ToMS = closed.RemovedAt.UnixMilli() + 1
				}
				s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=jsonb_set(body,'{reservedAt}',to_jsonb($2::timestamptz)) WHERE id=$1", c.PlacementID, reserved)
			}
			if r, err := s.Report(ctx, q); err != nil || r.Pending != 1 || r.AllocatedMS != 0 {
				t.Fatal("uncertain occupancy counted", r, err)
			}
			// A verified removal bounds the latest possible occupancy even
			// after a retry. A suspect timestamp or wrong owner cannot.
			q.FromMS = closed.RemovedAt.UnixMilli()
			q.ToMS = q.FromMS + 1000
			want := 1
			if mode == "retry" {
				want = 0
			}
			if r, err := s.Report(ctx, q); err != nil || r.Pending != want || r.AllocatedMS != 0 {
				t.Fatalf("post-removal report must have %d pending, got %+v %v", want, r, err)
			}
		})
	}
}

func TestAllocationSharesReportLimit(t *testing.T) {
	s, q, events := journal(t)
	ctx := t.Context()
	seed := func(first, last int, from, to int64) {
		t.Helper()
		s.mustExec(t, ctx, `WITH create_rows AS (
 INSERT INTO openshell_test.placements(id,body,removed_at)
 SELECT 'managed-'||i,jsonb_build_object('placementId','managed-'||i,'tenantId','owner','builderId','builder',
 'workerId','node','epoch',i,'reservedAt',$1::timestamptz,'confirmedAt',$1::timestamptz,'fencedAt',$2::timestamptz,'expiresAt',$2::timestamptz), $2
 FROM generate_series($3::int,$4::int) i RETURNING id,body)
 INSERT INTO openshell_test.allocations(placement,tenant,builder,worker,epoch,creating,removing,started_at,stopped_at)
 SELECT id,'owner','builder','node',(body->>'epoch')::bigint,true,true,$1,$2 FROM create_rows`, time.UnixMilli(from), time.UnixMilli(to), first, last)
	}
	// 24,999 pairs plus one session consume the complete 50,000 fact budget.
	// Closed pairs ending at FromMS and a reservation at ToMS cost nothing.
	seed(1, 24999, q.FromMS, q.FromMS+10)
	seed(25000, 50001, q.FromMS-10, q.FromMS)
	seed(50002, 50002, q.ToMS, q.ToMS+20)
	requireOK(t, s.Collect(ctx, "node", events))
	if r, err := s.Report(ctx, q); err != nil || r.Pending != 0 || r.AllocatedMS != 249990 || r.BuilderMS != 1250 {
		t.Error("combined owner projection", r, err)
	}
	// A disputed clock makes even a seemingly later reservation unsafe
	// to exclude. It must consume budget as pending evidence.
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET disputed=true WHERE placement='managed-50002'")
	if _, err := s.Report(ctx, q); !errors.Is(err, ErrReportLimit) {
		t.Fatal("unreliable allocation escaped the shared budget", err)
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET disputed=false WHERE placement='managed-50002'")
	extra := events[0]
	extra.AttemptID, extra.BootID = "other", "other"
	requireOK(t, s.Collect(ctx, "node", []usage.Event{extra}))
	if _, err := s.Report(ctx, q); !errors.Is(err, ErrReportLimit) {
		t.Fatal("combined report exceeded budget", err)
	}
	end := events[1]
	end.AttemptID, end.BootID = extra.AttemptID, extra.BootID
	requireOK(t, s.Collect(ctx, "node", []usage.Event{end}))
	// More than 50,000 older placements precede one overlapping pair.
	q.FromMS, q.ToMS = q.ToMS+5, q.ToMS+15
	check := func(ms int64, pending int) {
		t.Helper()
		r, err := s.Report(ctx, q)
		if err != nil || r.AllocatedMS != ms || r.Pending != pending || r.BuilderMS != 0 {
			t.Errorf("want %d ms and %d pending, got %+v %v", ms, pending, r, err)
		}
	}
	check(10, 0)
	q.FromMS, q.ToMS = q.ToMS+5, q.ToMS+1000
	check(0, 0)
	// Old removal times cannot hide a later dispute or malformed evidence.
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET disputed=true WHERE placement='managed-1'")
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=body-'reservedAt' WHERE id='managed-2'")
	check(0, 2)
	// A broad report hits the budget with roughly half the rows unread.
	// Repeated refusals must leave this sequential fixture's connection reusable.
	q.FromMS = events[0].UnixMS - 10
	before := s.db.Stat().NewConnsCount()
	for range 2 {
		if _, err := s.Report(ctx, q); !errors.Is(err, ErrReportLimit) {
			t.Fatal("expected report limit for overlapping history", err)
		}
	}
	requireOK(t, s.db.Ping(ctx))
	if opened := s.db.Stat().NewConnsCount() - before; opened != 0 {
		t.Fatalf("over-budget reports opened %d replacement connections", opened)
	}
}

// Use the pre-meter controller's durable guard protocol and a real fixture
// CLI. A downlevel writer knows nothing about allocations, even when another
// replica opted in at reservation time.
func TestAllocationMixedVersion(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"legacy-confirm", "lost-removal", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			base := configured(t)
			s, err := NewWithAllocationMeter(ctx, base.db, testRoutes(), true)
			requireOK(t, err)
			attachFixture(t, s, t.TempDir())
			r, err := s.Command(ctx, request(7))
			requireOK(t, err)
			p := r.Placement
			q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: p.ReservedAt.UnixMilli(), ToMS: p.ExpiresAt.UnixMilli()}
			check := func(from, to int64, pending int) {
				t.Helper()
				window := q
				window.FromMS, window.ToMS = from, to
				report, err := s.Report(ctx, window)
				if err != nil || report.Pending != pending || report.AllocatedMS != 0 {
					t.Errorf("expected pending %d, got %+v %v", pending, report, err)
				}
			}
			legacy := func(creating bool) string {
				token := newToken()
				s.mustExec(t, ctx, "INSERT INTO openshell_test.provider_writes(placement,realm,creating,token) VALUES($1,$2,$3,$4::text::uuid)", p.PlacementID, p.Realm, creating, token)
				return token
			}
			target := worker.Target{Realm: p.Realm, Workspace: p.WorkspaceName, Subject: p.GatewayID, PlacementID: p.PlacementID, Generation: p.Epoch}
			client := s.routes[p.WorkerID].client
			transition := pool.Command{Op: "release", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch}
			switch mode {
			case "legacy-confirm":
				token := legacy(true)
				uid, err := client.Ensure(ctx, target)
				requireOK(t, err)
				confirm := transition
				confirm.Op, confirm.WorkspaceID = "confirm", uid
				_, err = s.apply(ctx, confirm)
				requireOK(t, err)
				requireOK(t, s.completeWrite(token, completedWrite{id: p.PlacementID, workspace: uid}))
				check(q.FromMS, q.ToMS, 1)
			case "lost-removal":
				requireOK(t, s.Reconcile(ctx, p.PlacementID))
			case "interrupted":
				token, _, err := s.guardWrite(ctx, p.PlacementID)
				requireOK(t, err)
				check(q.FromMS-1000, q.FromMS, 0)
				check(q.FromMS, q.ToMS, 1)
				requireOK(t, s.releaseWrite(p.PlacementID, token))
			}
			s.mustCommand(t, ctx, transition)
			if mode == "lost-removal" {
				token := legacy(false)
				st, err := s.Inspect(ctx, p.PlacementID)
				requireOK(t, err)
				target.WorkspaceID = st.Placement.WorkspaceID
				requireOK(t, client.Remove(ctx, target))
				// The external deletion succeeded but its placement write rolled back.
				tx, err := s.db.Begin(ctx)
				requireOK(t, err)
				defer tx.Rollback(ctx)
				_, err = tx.Exec(ctx, "UPDATE openshell_test.placements SET removed_at=clock_timestamp() WHERE id=$1", p.PlacementID)
				requireOK(t, err)
				requireOK(t, tx.Rollback(ctx))
				requireOK(t, s.releaseWrite(p.PlacementID, token))
			}
			requireOK(t, s.Reconcile(ctx, p.PlacementID))
			check(q.FromMS, q.ToMS, 1)
			check(q.FromMS-1000, q.FromMS, 0)
			if mode == "interrupted" || mode == "legacy-confirm" {
				st, err := s.Inspect(ctx, p.PlacementID)
				requireOK(t, err)
				stop := st.RemovedAt.UnixMilli()
				check(stop, stop+1000, 0)
				if mode == "legacy-confirm" {
					// A legacy controller wrote confirmedAt without started_at.
					// Contradictory evidence invalidates even the removal bound.
					for _, confirmed := range []time.Time{st.Placement.FencedAt, st.RemovedAt.Add(time.Microsecond)} {
						s.mustExec(t, ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{confirmedAt}',to_jsonb($2::timestamptz)) WHERE id=$1`, p.PlacementID, confirmed)
						check(stop, stop+1000, 1)
					}
				}
			}
		})
	}
}

// Hold a real guard insert after it has locked provider_writes but before
// the AFTER trigger updates allocations. A restarting replica must let the
// trigger finish before taking any conflicting lock on allocations.
func TestStartupDuringAllocationGuard(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	base := configured(t)
	s, err := NewWithAllocationMeter(ctx, base.db, testRoutes(), true)
	requireOK(t, err)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	r, err := s.Command(ctx, request(1))
	requireOK(t, err)
	p := r.Placement
	s.mustExec(t, ctx, `CREATE FUNCTION openshell_test.pause_guard() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock(1739,43); RETURN NEW; END $$;
 CREATE TRIGGER pause_guard BEFORE INSERT ON openshell_test.provider_writes
 FOR EACH ROW EXECUTE FUNCTION openshell_test.pause_guard()`)
	block, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer block.Rollback(context.Background())
	var pid int
	requireOK(t, block.QueryRow(ctx, "SELECT pg_backend_pid() FROM pg_advisory_xact_lock(1739,43)").Scan(&pid))
	created := make(chan error, 1)
	go func() { created <- s.Reconcile(ctx, p.PlacementID) }()
	guard := waitingOn(t, ctx, s, pid)
	started := make(chan error, 1)
	go func() {
		_, err := NewWithAllocationMeter(ctx, s.db, testRoutes(), true)
		started <- err
	}()
	startup := waitingOn(t, ctx, s, guard)
	var waiting string
	var blocked bool
	requireOK(t, s.db.QueryRow(ctx, `SELECT mode, EXISTS (
 SELECT FROM pg_locks WHERE pid=$1 AND relation='openshell_test.allocations'::regclass AND granted
 AND mode IN ('ShareLock','ShareRowExclusiveLock','ExclusiveLock','AccessExclusiveLock'))
 FROM pg_locks WHERE pid=$1 AND relation='openshell_test.provider_writes'::regclass AND NOT granted`, startup).Scan(&waiting, &blocked))
	t.Logf("startup waits for %s on provider_writes, blocks allocations writer: %t", waiting, blocked)
	requireOK(t, block.Commit(ctx))
	requireOK(t, <-created)
	requireOK(t, <-started)
	if blocked {
		t.Fatal("startup blocked the guard's own allocation trigger")
	}
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: p.ReservedAt.UnixMilli(), ToMS: p.ExpiresAt.UnixMilli()}
	if report, err := s.Report(ctx, q); err != nil || report.Pending != 1 || report.AllocatedMS != 0 {
		t.Fatal("lost open allocation", report, err)
	}
}
