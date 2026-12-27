package openshellusage_test

import (
	"fmt"
	"testing"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestWorkerMoveAccounting(t *testing.T) {
	var rows []usage.Event
	for _, w := range []string{"a", "b", "c"} {
		for _, p := range [][]usage.Event{pair(1, 0, 10, "same"), pair(3, 10, 20, ""), pair(5, 20, 30, "")} {
			for j := range p {
				p[j].WorkerID = w
				if p[j].Sequence >= 5 {
					p[j].WorkloadID = ""
					p[j].Kind = []string{usage.AllocationStart, usage.AllocationStop}[j]
				}
			}
			rows = append(rows, p...)
		}
	}
	// One logical session, three independently running workloads and one
	// retained placement generation across all three worker observations.
	if r := report(t, rows, window); r.SessionMS != 10 || r.BuilderMS != 10 || r.RunningMS != 30 || r.AllocatedMS != 10 || r.Pending != 0 {
		t.Fatal(r)
	}
}

// Interleave 25 boots with overlapping clocks, reusing sequence and attempt
// numbers across workers. Only the owner and the session identify active time.
func BenchmarkWorkerHistory(b *testing.B) {
	for _, mode := range []string{"dense", "sparse", "historical"} {
		b.Run(mode, func(b *testing.B) {
			rows := make([]usage.Event, 0, 50000)
			q := window
			if mode == "historical" {
				q.FromMS = q.ToMS
				q.ToMS += 60000
			}
			want := 0
			for i := range 1000 {
				for w := range 25 {
					p := pair(int64(i+1), 0, 60000, fmt.Sprintf("session-%d-%d", w, i))
					p[1].Sequence += 999
					for j := range p {
						p[j].WorkerID = fmt.Sprintf("node-%d", w)
						if mode == "sparse" && i%10 != 0 {
							p[j].TenantID = fmt.Sprintf("tenant-%d", i%10)
						}
					}
					if p[0].TenantID == q.TenantID && mode != "historical" {
						want++
					}
					rows = append(rows, p...)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				r, err := usage.Project(rows, q)
				if err != nil || r.Pending != 0 || len(r.Sessions) != want || r.SessionMS != int64(want)*60000 || r.BuilderMS != int64(min(want, 1))*60000 {
					b.Fatalf("sessions=%d, ms=%d, builder=%d, pending=%d, err=%v", len(r.Sessions), r.SessionMS, r.BuilderMS, r.Pending, err)
				}
			}
		})
	}
}

// Clock coverage can fail on the last observation after many earlier pairs
// have already compacted. Roll back just that source, then union a logical
// session resumed across independent workers.
func TestOrderedWorkerCorrection(t *testing.T) {
	var events []usage.Observation
	for _, worker := range []string{"a", "b", "c"} {
		rows := pair(1, 0, 8, "logical")
		if worker == "c" {
			rows = pair(1, 4, 12, "logical")
		}
		running := pair(3, 12, 16, "")
		if worker == "b" {
			// Neither interval overlaps another worker. A leaked session
			// or workload must change totals after the late dispute.
			rows = pair(1, 20, 27, "disputed")
			running = pair(3, 30, 39, "")
		}
		rows = append(rows, running...)
		rows = append(rows, pair(5, 61000, 64000, "outside")...)
		for i, e := range rows {
			e.WorkerID = worker
			events = append(events, usage.Observation{Event: e, Conflict: worker == "b" && i == 5, Late: worker == "a" && i == 2})
		}
	}
	replay := func() (usage.Report, error) {
		return usage.ProjectOrdered(t.Context(), window, func(yield func(usage.Observation, error) bool) {
			for _, e := range events {
				if !yield(e, nil) {
					return
				}
			}
		})
	}
	onlyHealthyWorkers := func(r usage.Report) bool {
		return r.SessionMS == 12 && r.BuilderMS == 12 && r.RunningMS == 4 && len(r.Sessions) == 1 &&
			r.Sessions[0] == (usage.Session{SessionID: "logical", ActiveMS: 12})
	}
	r, err := replay()
	if err != nil || !onlyHealthyWorkers(r) || r.Pending != 4 {
		t.Fatal("overlap, late stop or boot rollback", r, err)
	}
	// A gap leaves bounded off-window attempts irrelevant, unlike a
	// dispute that invalidates the entire clock.
	for i := range events {
		if events[i].Event.WorkerID == "b" {
			events[i].Conflict = false
			events[i].Gap = true
		}
	}
	r, err = replay()
	if err != nil || !onlyHealthyWorkers(r) || r.Pending != 3 {
		t.Fatal("lost gap across compacted pairs", r, err)
	}
	// Exact boot chronology is stricter than independent UTC tolerance.
	for i := range events {
		events[i].Gap = false
	}
	events[11].Event.UnixMS++
	r, err = replay()
	if err != nil || r.Pending != 4 || !onlyHealthyWorkers(r) {
		t.Fatal("inconsistent monotonic anchor", r, err)
	}
	events[11].Event.UnixMS--
	r, err = replay()
	if err != nil || r.SessionMS != 19 || r.BuilderMS != 19 || r.RunningMS != 13 || r.Pending != 1 || len(r.Sessions) != 2 {
		t.Fatal("valid worker did not restore its distinct intervals", r, err)
	}
	events = append(events, events[0])
	if _, err := replay(); err == nil {
		t.Fatal("reopened a previously closed source")
	}
}
