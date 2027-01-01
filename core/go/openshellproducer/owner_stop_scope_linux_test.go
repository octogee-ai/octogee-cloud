package openshellproducer

import (
	"errors"
	"testing"
	"time"
)

func stopScopeFixture(t *testing.T) (*Owner, []Confirmation, func(Confirmation, int64) Confirmation) {
	t.Helper()
	f, cfg, _, _ := ownerEdges(t)
	o, err := OpenOwner(t.Context(), cfg, privateDir(t), f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { o.Close() })
	witness := func(a Confirmation, seq int64) Confirmation {
		t.Helper()
		a.Sequence, a.MonotonicMS, a.UnixMS = seq, 0, 0
		w, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal("stop ordinal remained reserved", seq, err)
		}
		return w
	}
	return o, f.log, witness
}

func TestLiveStopRepairPlacementIsolation(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"original placement", "other placement"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			o, log, witness := stopScopeFixture(t)
			other := log[0]
			other.PlacementID, other.WorkspaceID, other.AttemptID = "other", "other-space", "other-attempt"
			for i, a := range []Confirmation{log[0], log[1], other} {
				if err := o.Stage(witness(a, int64(i+1))); err != nil {
					t.Fatal(err)
				}
			}
			first := witness(log[2], 4)
			other.Kind = log[5].Kind
			bad := other
			bad.AttemptID = "unknown"
			rejected := witness(bad, 5)
			if err := o.StageStops(first, rejected); !errors.Is(err, errInvalid) {
				t.Fatal("accepted unrelated placements", err)
			}
			time.Sleep(10 * time.Millisecond)
			candidate := other
			if target == "original placement" {
				candidate = log[5]
			}
			fresh := witness(candidate, 5)
			if fresh.MonotonicMS <= rejected.MonotonicMS || fresh.UnixMS <= rejected.UnixMS {
				t.Fatal("transferred a rejected clock across placements")
			}
			if target == "original placement" {
				if err := o.StageStops(first, fresh); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, a := range []Confirmation{first, fresh} {
					if err := o.Stage(a); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestLiveStopRepairCompletedAttempt(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"committed", "pending", "split"} {
		for _, activity := range []string{"session", "workload"} {
			t.Run(mode+"/"+activity, func(t *testing.T) {
				t.Parallel()
				o, log, witness := stopScopeFixture(t)
				prefix := []Confirmation{log[0], log[1], log[2], log[3]}
				session, workload := log[4], log[5]
				if activity == "workload" {
					restarted := log[0]
					restarted.AttemptID = "new-workload"
					workload.AttemptID = restarted.AttemptID
					prefix = []Confirmation{log[0], log[5], restarted, log[3]}
				}
				for i, a := range prefix {
					w := witness(a, int64(i+1))
					if err := o.Stage(w); err != nil {
						t.Fatal(err)
					}
					if mode == "committed" || mode == "split" && i == 0 {
						if err := o.Confirm(t.Context(), w); err != nil {
							t.Fatal(err)
						}
					}
				}
				badSession, badWorkload := session, workload
				if activity == "session" {
					badSession = log[2]
				} else {
					badWorkload = log[5]
				}
				first, last := witness(badSession, 5), witness(badWorkload, 6)
				if err := o.StageStops(first, last); !errors.Is(err, errInvalid) {
					t.Fatal("accepted a completed attempt", err)
				}
				time.Sleep(10 * time.Millisecond)
				if activity == "session" {
					fresh := witness(session, 5)
					if fresh.MonotonicMS <= first.MonotonicMS {
						t.Fatal("duplicate session stop backdated a new attempt")
					}
					first = fresh
				}
				fresh := witness(workload, 6)
				if fresh.MonotonicMS <= last.MonotonicMS {
					t.Fatal("duplicate workload stop backdated a new attempt")
				}
				if err := o.StageStops(first, fresh); err != nil {
					t.Fatal("could not retain fresh stops", err)
				}
			})
		}
	}
}
