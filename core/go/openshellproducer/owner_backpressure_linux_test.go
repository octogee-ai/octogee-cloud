package openshellproducer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestLiveRejectedStopReleasesOrdinal(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"in flight", "fresh"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, cfg, start, stop := ownerEdges(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			h := delayedPlacement{f, make(chan struct{}), make(chan struct{})}
			o, err := OpenOwner(ctx, cfg, privateDir(t), h)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			done := make(chan error, 1)
			confirmStart := func() {
				t.Helper()
				a, err := o.Witness(start)
				if err != nil {
					t.Fatal(err)
				}
				go func() { done <- o.Confirm(ctx, a) }()
			}
			if mode == "in flight" {
				confirmStart()
				select {
				case <-h.entered:
				case err := <-done:
					t.Fatal("lookup did not start", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			stop.Sequence = 1
			invalid, err := o.WitnessForStage(stop)
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(o.Stage(invalid), errInvalid) {
				t.Fatal("stop without workload was not rejected")
			}
			if mode == "fresh" {
				confirmStart()
			}
			close(h.resume)
			if err := <-done; err != nil {
				t.Fatal("rejected stop still owns the ordinal", err)
			}
			if err := o.Stage(invalid); err == nil {
				t.Fatal("revived the rejected stop")
			}
		})
	}
}

func TestLiveCapturedStopRetriesOnCapacity(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	o, err := OpenOwner(t.Context(), cfg, privateDir(t), f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	var first Confirmation
	for seq := int64(1); seq <= maxPending; seq++ {
		a := start
		a.Sequence = seq
		if seq > 1 {
			a.WorkloadID, a.AttemptID = fmt.Sprint(seq), fmt.Sprint(seq)
		}
		stamp, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Stage(stamp); err != nil {
			t.Fatal(err)
		}
		if seq == 1 {
			first = stamp
		}
	}
	stop.Sequence = 0
	capture, err := o.CaptureForStage(stop)
	if err != nil {
		t.Fatal(err)
	}
	observedBy, _, err := clockReader(linuxClock).sample()
	if err != nil {
		t.Fatal(err)
	}
	const ordinal = maxPending + 1
	if _, err := capture(ordinal); !errors.Is(err, ErrFull) {
		t.Fatal("missing capacity refusal", err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := o.Confirm(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(ordinal + 1); !errors.Is(err, errInvalid) {
		t.Fatal("retry changed its reserved ordinal", err)
	}
	saved, err := capture(ordinal)
	if err != nil || saved.Sequence != ordinal || saved.MonotonicMS > observedBy ||
		saved.UnixMS-first.UnixMS != saved.MonotonicMS-first.MonotonicMS {
		t.Fatal("capacity retry lost the original observation", saved, observedBy, err)
	}
	if err := o.Stage(saved); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(ordinal); !errors.Is(err, errInvalid) {
		t.Fatal("successful capture was reused", err)
	}
}

func TestLiveFencedOpeningBlocksDispatch(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	dir := privateDir(t)
	o, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	stage := func(a Confirmation) Confirmation {
		t.Helper()
		w, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Stage(w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	if err := o.Confirm(t.Context(), stage(start)); err != nil {
		t.Fatal(err)
	}
	last := stage(stop)
	start.Sequence, start.AttemptID = 3, "new-attempt"
	blocked := stage(start)
	f.placement.Phase = "fenced"
	if err := o.Confirm(t.Context(), last); err != nil {
		t.Fatal(err)
	}
	refuse := func(owner *Owner, seq int64) {
		t.Helper()
		other := start
		other.Sequence, other.PlacementID, other.WorkspaceID = seq, "other", "other"
		stamp, err := owner.WitnessForStage(other)
		if err != nil {
			t.Fatal(err)
		}
		admitted := false
		rejection, failure := owner.StageDispatch(stamp, func() error {
			admitted = true
			return nil
		}, func(Confirmation) error { return nil })
		if admitted || !errors.Is(rejection, pool.ErrStale) || failure != nil {
			t.Fatal("dispatched behind a fenced opening", admitted, rejection, failure)
		}
	}
	refuse(o, 4)
	stop.Sequence, stop.AttemptID = 4, start.AttemptID
	cleanup := stage(stop)
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	refuse(recovered, 5)
	if pending, err := recovered.Staged(); err != nil || !slices.Equal(pending, []Confirmation{blocked, cleanup}) {
		t.Fatal("lost retained cleanup", pending, err)
	}
}
