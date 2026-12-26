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
