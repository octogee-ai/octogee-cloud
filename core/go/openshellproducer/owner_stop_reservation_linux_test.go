package openshellproducer

import (
	"errors"
	"testing"
	"time"
)

func TestLiveStopPairPreservesIndependentWorkload(t *testing.T) {
	t.Parallel()
	o, log, witness := stopScopeFixture(t)
	other := log[0]
	other.PlacementID, other.WorkspaceID, other.AttemptID = "other", "other-space", "other-attempt"
	for i, a := range []Confirmation{log[0], log[1], other} {
		if err := o.Stage(witness(a, int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	// Keep real evidence for the preceding ordinal so the independent
	// workload stop can still be staged in observation order.
	session := log[2]
	session.Sequence, session.MonotonicMS, session.UnixMS = 0, 0, 0
	captured, err := o.CaptureForStage(session)
	if err != nil {
		t.Fatal(err)
	}
	session.AttemptID = "unmatched"
	bad := witness(session, 4)
	other.Kind = log[5].Kind
	genuine := witness(other, 5)
	if err := o.StageStops(bad, genuine); !errors.Is(err, errInvalid) {
		t.Fatal("accepted mixed placements", err)
	}
	if err := o.Stage(bad); !errors.Is(err, errInvalid) {
		t.Fatal("accepted unmatched stop", err)
	}
	fresh, err := captured(4)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(fresh); err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(genuine); err != nil {
		t.Fatal("discarded the original independent workload evidence", err)
	}
	pending, err := o.Staged()
	if err != nil || len(pending) != 5 || pending[4] != genuine {
		t.Fatal("independent observation changed", pending, err)
	}
}

func TestLiveStopPairStaleCorrection(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"direct", "staged"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			o, log, witness := stopScopeFixture(t)
			if err := o.Confirm(t.Context(), log[0]); err != nil {
				t.Fatal(err)
			}
			stale := witness(log[2], 3)
			time.Sleep(10 * time.Millisecond)
			start := witness(log[1], 2)
			if start.MonotonicMS <= stale.MonotonicMS {
				t.Fatal("fixture needs an earlier ordinal with a newer timestamp")
			}
			if err := o.Stage(start); err != nil {
				t.Fatal(err)
			}
			if err := o.Confirm(t.Context(), start); err != nil {
				t.Fatal(err)
			}
			wrong := log[5]
			wrong.WorkspaceID = "wrong"
			if err := o.StageStops(stale, witness(wrong, 4)); !errors.Is(err, errInvalid) {
				t.Fatal("accepted stale session", err)
			}
			if err := o.Stage(stale); !errors.Is(err, errInvalid) {
				t.Fatal("accepted an out-of-order observation", err)
			}
			for i, a := range []Confirmation{log[2], log[5]} {
				a.Sequence, a.MonotonicMS, a.UnixMS = int64(i+3), 0, 0
				var err error
				if mode == "direct" {
					a, err = o.Witness(a)
				} else {
					a, err = o.WitnessForStage(a)
					if err == nil {
						err = o.Stage(a)
					}
				}
				if err != nil {
					t.Fatal("stale peer kept a correction reserved", i, err)
				}
				if err := o.Confirm(t.Context(), a); err != nil {
					t.Fatal("stale peer blocked fresh evidence", i, err)
				}
			}
		})
	}
}
