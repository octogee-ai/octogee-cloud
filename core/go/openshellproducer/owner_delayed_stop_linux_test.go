package openshellproducer

import (
	"errors"
	"testing"
	"time"
)

func TestLiveOutOfOrderCapture(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	o, err := OpenOwner(t.Context(), cfg, privateDir(t), f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	first, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	if err = o.Stage(first); err != nil {
		t.Fatal(err)
	}
	stop.Sequence = 0
	capture, err := o.CaptureForStage(stop)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	other := start
	other.WorkloadID, other.AttemptID, other.Sequence = "peer", "other", 2
	stamp, err := o.WitnessForStage(other)
	if err != nil {
		t.Fatal(err)
	}
	rejected, failed := o.StageDispatch(stamp, func() error { return nil }, func(Confirmation) error { return nil })
	if rejected != nil || failed != nil {
		t.Fatal(rejected, failed)
	}
	if _, err := capture(3); !errors.Is(err, errInvalid) {
		t.Fatal("issued an unstageable earlier observation", err)
	}
}
