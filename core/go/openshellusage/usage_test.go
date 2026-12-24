package openshellusage_test

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"testing"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

var window = usage.Query{Environment: "test", TenantID: "owner", BuilderID: "builder", FromMS: 100_000, ToMS: 160_000}

func pair(seq, start, end int64, session string) []usage.Event {
	a := usage.Event{Version: 1, Environment: "test", TenantID: "owner", BuilderID: "builder", WorkerID: "worker", BootID: "boot", PlacementID: "placement", Epoch: 1, Sequence: seq, AttemptID: strconv.FormatInt(seq, 10), WorkloadID: "workload", SessionID: session, Kind: usage.SessionStart, UnixMS: start + 100_000, MonotonicMS: start + 20_000}
	b := a
	b.Kind = usage.SessionStop
	b.Sequence++
	b.UnixMS = end + 100_000
	b.MonotonicMS = end + 20_000
	if session == "" {
		a.Kind, b.Kind = usage.WorkloadStart, usage.WorkloadStop
	}
	return []usage.Event{a, b}
}

func report(t *testing.T, rows []usage.Event, q usage.Query) usage.Report {
	t.Helper()
	r, err := usage.Project(rows, q)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestMalformedUnrelatedBoot(t *testing.T) {
	rows := pair(1, 0, 100, "good")
	bad := rows[0]
	bad.TenantID, bad.BootID, bad.Version = "another", "other", 0
	rows = append(rows, bad)
	if r := report(t, rows, window); r.SessionMS != 100 || r.Pending != 0 {
		t.Fatal(r)
	}
	rows[2].BootID = "boot"
	if _, err := usage.Project(rows, window); err == nil {
		t.Fatal("ignored malformed event on shared boot")
	}
}

func TestConcurrentWorkAndRetainedAllocation(t *testing.T) {
	// One session overlaps its retry, another runs concurrently. Idle running
	// time and a stopped but still allocated placement must stay separate.
	allocation := pair(1, -500, 61_000, "")
	allocation[0].Kind, allocation[1].Kind = usage.AllocationStart, usage.AllocationStop
	allocation[0].WorkloadID, allocation[1].WorkloadID = "", ""
	w := pair(3, 0, 42000, "")
	v := pair(5, 12000, 30000, "")
	v[0].WorkloadID, v[1].WorkloadID = "second", "second"
	rows := slices.Concat(allocation, w, v, pair(7, 1000, 10000, "a"), pair(9, 9000, 20000, "a"), pair(11, 15000, 32000, "b"))
	// Sequence is per boot. Simulate a journal ordered by source monotonic time.
	slices.SortStableFunc(rows, func(a, b usage.Event) int { return int(a.MonotonicMS - b.MonotonicMS) })
	for i := range rows {
		rows[i].Sequence = int64(i + 1)
	}
	rows = append(rows, rows...)
	slices.Reverse(rows)
	r := report(t, rows, window)
	if r.Pending != 0 || r.SessionMS != 36000 || r.BuilderMS != 31000 || r.RunningMS != 60000 || r.AllocatedMS != 60000 || !reflect.DeepEqual(r.Sessions, []usage.Session{{SessionID: "a", ActiveMS: 19000}, {SessionID: "b", ActiveMS: 17000}}) {
		t.Fatalf("replayed totals: %+v", r)
	}
}

func TestQuarantinedStartOnlyExcludesItsOwnAttempt(t *testing.T) {
	rows := slices.Concat(pair(1, 0, 10, "first"), pair(3, 11, 18, "other"))
	pending := usage.Quarantine{Starts: map[string]bool{rows[0].Key(): true}}
	r, err := usage.ProjectWithQuarantine(rows, window, pending)
	if err != nil || r.Pending != 1 || r.BuilderMS != 7 || r.SessionMS != 7 || len(r.Sessions) != 1 || r.Sessions[0].SessionID != "other" {
		t.Fatal(r, err)
	}
	q := window
	q.FromMS = rows[1].UnixMS
	if r, err := usage.ProjectWithQuarantine(rows, q, pending); err != nil || r.Pending != 0 || r.BuilderMS != 7 {
		t.Fatal(r, err)
	}
}

func TestSequenceGapRespectsTrustedAttemptBounds(t *testing.T) {
	rows := pair(2, 1000, 2000, "a")
	source := usage.Source{WorkerID: rows[0].WorkerID, BootID: rows[0].BootID}
	pending := usage.Quarantine{Gaps: map[usage.Source]bool{source: true}}
	for _, tc := range []struct {
		from, to int64
		want     int
	}{
		{0, 1000, 0}, {999, 1001, 1}, {1999, 2001, 1}, {2000, 3000, 0},
	} {
		q := window
		q.FromMS, q.ToMS = window.FromMS+tc.from, window.FromMS+tc.to
		r, err := usage.ProjectWithQuarantine(rows, q, pending)
		if err != nil || r.Pending != tc.want || r.BuilderMS != 0 || r.SessionMS != 0 {
			t.Fatalf("window %+v: %+v %v", tc, r, err)
		}
	}
	// A disputed source cannot provide a trustworthy bound even with a complete pair.
	pending.Sources = map[usage.Source]bool{source: true}
	q := window
	q.FromMS = rows[1].UnixMS
	if r, err := usage.ProjectWithQuarantine(rows, q, pending); err != nil || r.Pending != 1 || r.BuilderMS != 0 {
		t.Fatalf("disputed source: %+v %v", r, err)
	}
}

func TestMissingStopAndLateEvidenceAcrossPeriods(t *testing.T) {
	rows := pair(1, 59999, 60002, "background")
	if r := report(t, rows[:1], window); r.Pending != 1 || r.BuilderMS != 0 {
		t.Fatalf("unconfirmed time: %+v", r)
	}
	next := window
	next.FromMS, next.ToMS = 160000, 220000
	if r := report(t, rows[1:], next); r.Pending != 1 || r.BuilderMS != 0 {
		t.Fatalf("orphan stop: %+v", r)
	}
	if a, b := report(t, rows, window), report(t, rows, next); a.Pending+b.Pending != 0 || a.BuilderMS != 1 || b.BuilderMS != 2 {
		t.Fatalf("period split: %+v %+v", a, b)
	}
}

func TestSeparateOwnersBootsAndEnvironments(t *testing.T) {
	rows := pair(1, 0, 10, "x")
	for i, e := range pair(1, 10, 20, "x") {
		e.BootID = "boot2"
		rows = append(rows, e)
		e.BootID = "boot"
		e.Environment = "prod"
		rows = append(rows, e)
		e.Environment = "test"
		e.Sequence = int64(i + 3)
		e.TenantID = "new-payer"
		e.Epoch = 2
		rows = append(rows, e)
		e.Sequence += 2
		e.UnixMS += 10
		e.MonotonicMS += 10
		e.TenantID = "owner"
		e.BuilderID = "different"
		rows = append(rows, e)
	}
	if r := report(t, rows, window); r.BuilderMS != 20 || r.Pending != 0 || r.SessionMS != 20 {
		t.Fatalf("payer totals: %+v", r)
	}
	q := window
	q.TenantID = "new-payer"
	if r := report(t, rows, q); r.BuilderMS != 10 || r.Pending != 0 {
		t.Fatalf("new payer totals: %+v", r)
	}
}

func TestAmbiguousEvidenceStaysPending(t *testing.T) {
	for name, change := range map[string]func(*usage.Event){
		"clock jump":        func(e *usage.Event) { e.UnixMS++ },
		"backwards clock":   func(e *usage.Event) { e.UnixMS = 99999; e.MonotonicMS = 19999 },
		"reboot":            func(e *usage.Event) { e.BootID = "new" },
		"move":              func(e *usage.Event) { e.Epoch++ },
		"swapped session":   func(e *usage.Event) { e.SessionID = "other" },
		"workload change":   func(e *usage.Event) { e.WorkloadID = "other" },
		"sequence reversed": func(e *usage.Event) { e.Sequence = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			rows := pair(3, 0, 1000, "a")
			change(&rows[1])
			if r := report(t, rows, window); r.Pending == 0 || r.SessionMS != 0 || r.BuilderMS != 0 {
				t.Fatalf("ambiguous time: %+v", r)
			}
		})
	}
}

func TestConflictCannotWinByOrdering(t *testing.T) {
	for _, seq := range []int64{2, 3} {
		rows := pair(1, 0, 1000, "a")
		other := rows[1]
		other.Sequence = seq
		other.UnixMS += 10
		other.MonotonicMS += 10
		rows = append(rows, other)
		a := report(t, rows, window)
		slices.Reverse(rows)
		if b := report(t, rows, window); a.Pending != 1 || a.BuilderMS != 0 || !reflect.DeepEqual(a, b) {
			t.Fatalf("conflicting evidence: %+v %+v", a, b)
		}
	}
}

func TestRejectMalformedFactAndBlankScope(t *testing.T) {
	for _, mutate := range []func(*usage.Event){
		func(e *usage.Event) { e.Version++ }, func(e *usage.Event) { e.Sequence = 0 }, func(e *usage.Event) { e.Epoch = 0 },
		func(e *usage.Event) { e.WorkerID = "bad\nworker" }, func(e *usage.Event) { e.Kind = "helper" },
		func(e *usage.Event) { e.SessionID = "" }, func(e *usage.Event) { e.WorkloadID = "" }, func(e *usage.Event) { e.MonotonicMS = -1 },
	} {
		rows := pair(1, 0, 100, "a")
		mutate(&rows[0])
		if usage.Validate(rows[0]) == nil {
			t.Fatalf("accepted malformed event %+v", rows[0])
		}
	}
	q := window
	q.TenantID = ""
	if _, err := usage.Project(nil, q); err == nil {
		t.Fatal("accepted unscoped query")
	}
}

func BenchmarkConcurrentSessions(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			rows := make([]usage.Event, 0, n*2)
			for i := range n {
				p := pair(int64(i+1), 0, 60000, strconv.Itoa(i))
				p[1].Sequence += int64(n - 1)
				rows = append(rows, p...)
			}
			b.ReportAllocs()
			for b.Loop() {
				r, err := usage.Project(rows, window)
				if err != nil || r.Pending != 0 || r.BuilderMS != 60000 || r.SessionMS != int64(n)*60000 {
					b.Fatalf("incorrect projection: %v, %d ms", err, r.SessionMS)
				}
			}
		})
	}
}

func TestOtherTenantClockConflictQuarantinesSharedBoot(t *testing.T) {
	for _, other := range []usage.Event{pair(2, 500, 510, "second")[0], pair(2, 1100, 1110, "second")[0]} {
		rows := pair(1, 0, 1000, "first")
		rows[1].Sequence = 3
		other.TenantID = "other"
		if other.UnixMS < rows[1].UnixMS {
			other.UnixMS++
		}
		if r := report(t, append(rows, other), window); r.Pending != 1 || r.BuilderMS != 0 || len(r.Sessions) != 0 {
			t.Fatal(r)
		}
	}
}

func TestDifferentUTCAnchorsWithinBootQuarantineOnlyThatSource(t *testing.T) {
	rows := pair(1, 0, 1000, "s")
	drifted := pair(3, 1200, 1800, "s")
	for i := range drifted {
		drifted[i].UnixMS += 500
	}
	healthy := pair(1, 2000, 2400, "other")
	for i := range healthy {
		healthy[i].WorkerID = "second"
	}
	rows = slices.Concat(rows, drifted, healthy)
	a := report(t, rows, window)
	slices.Reverse(rows)
	if b := report(t, rows, window); a.Pending != 2 || a.BuilderMS != 400 || !reflect.DeepEqual(a, b) {
		t.Fatalf("clock conflict: %+v %+v", a, b)
	}
}

func TestConflictingSourceAcrossTenants(t *testing.T) {
	rows := pair(1, 0, 1000, "s")
	forged := rows[1]
	forged.TenantID = "second"
	rows = append(rows, forged)
	rows = append(rows, pair(3, 1500, 1900, "later")...)
	if r := report(t, rows, window); r.Pending != 2 || r.BuilderMS != 0 {
		t.Fatalf("source key collision: %+v", r)
	}
}

func TestJournalIdentitySurvivesRetryAndReboot(t *testing.T) {
	a := pair(1, 100, 200, "s")[0]
	b := a
	b.SessionID = "other"
	if a.Key() != b.Key() {
		t.Fatal("new payload must collide on journal key")
	}
	b.BootID = "next"
	if a.Key() == b.Key() {
		t.Fatal("reboot must permit sequence reuse")
	}
}

func TestNoFeasibleTimeline(t *testing.T) {
	for _, caseName := range []string{"incompatible anchors", "monotonic gap"} {
		t.Run(caseName, func(t *testing.T) {
			rows := pair(1, 10, 15, "kept")
			rows[1].Sequence = 3
			left, right := pair(2, 5, 20, "disputed")[0], pair(2, 20, 30, "other")[0]
			if caseName == "incompatible anchors" {
				left.UnixMS++
				right.UnixMS += 2
			}
			rows = append(rows, left, right)
			for range 2 {
				if r := report(t, rows, window); r.BuilderMS != 0 || r.SessionMS != 0 || r.Pending == 0 {
					t.Fatal(r)
				}
				slices.Reverse(rows)
			}
		})
	}
}

func TestCollisionsPreserveSharedClockDispute(t *testing.T) {
	rows := pair(1, 0, 1000, "a")
	shifted := pair(3, 1100, 1500, "other")[0]
	shifted.UnixMS++
	rows = append(rows, shifted)
	shifted.AttemptID = "another"
	sameClock := shifted
	sameClock.UnixMS--
	for _, input := range [][]usage.Event{rows, append(slices.Clone(rows), shifted), append(slices.Clone(rows), sameClock)} {
		for range 2 {
			if r := report(t, input, window); r.SessionMS != 0 || r.Pending == 0 {
				t.Fatal("revived disputed session", r)
			}
			slices.Reverse(input)
		}
	}
}

func TestSequenceCollisionQuarantinesOnlyDisputedBoot(t *testing.T) {
	healthy := pair(1, 200, 280, "healthy")
	for i := range healthy {
		healthy[i].BootID = "restarted"
	}
	rows := slices.Concat(pair(1, 0, 50, "bad"), pair(3, 100, 150, "later"), healthy, healthy)
	conflicting := rows[1]
	conflicting.UnixMS += 5
	conflicting.MonotonicMS += 5
	rows = append(rows, conflicting)
	a := report(t, rows, window)
	slices.Reverse(rows)
	want := []usage.Session{{SessionID: "healthy", ActiveMS: 80}}
	if b := report(t, rows, window); a.Pending != 2 || a.BuilderMS != 80 || a.SessionMS != 80 ||
		!slices.Equal(a.Sessions, want) || !reflect.DeepEqual(a, b) {
		t.Fatalf("collision order: %+v %+v", a, b)
	}
}

func TestWorkloadIDIsScopedToPlacementAndGeneration(t *testing.T) {
	one := pair(1, 0, 1000, "")
	two := pair(2, 100, 800, "")
	three := pair(3, 200, 600, "")
	one[1].Sequence, two[1].Sequence, three[1].Sequence = 6, 5, 4
	for i := range two {
		two[i].PlacementID = "other"
		three[i].Epoch++
	}
	r := report(t, slices.Concat(one, two, three), window)
	if r.Pending != 0 || r.RunningMS != 2100 {
		t.Fatalf("concurrent placements coalesced: %+v", r)
	}
}
