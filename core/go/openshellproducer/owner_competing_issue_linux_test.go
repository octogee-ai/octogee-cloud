package openshellproducer

import (
	"errors"
	"testing"
)

func TestLiveFirstCapturedStampSurvivesCompetingIssue(t *testing.T) {
	t.Parallel()
	h, cfg, first, other := ownerEdges(t)
	o, err := OpenOwner(t.Context(), cfg, privateDir(t), h)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	first.Sequence = 0
	capture, err := o.CaptureForStage(first)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := capture(1)
	if err != nil {
		t.Fatal(err)
	}
	other.Sequence = 1
	if _, err := o.WitnessForStage(other); !errors.Is(err, errInvalid) {
		t.Error("competing issue replaced original")
	}
	if err := o.Stage(stamp); err != nil {
		t.Fatal("lost original capture", err)
	}
	if err := o.Confirm(t.Context(), stamp); err != nil {
		t.Fatal(err)
	}
}
