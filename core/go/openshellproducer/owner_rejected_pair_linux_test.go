package openshellproducer

import (
	"errors"
	"testing"
)

func TestLiveIssuedPairCorrection(t *testing.T) {
	o, f, _, _, _, opening := dispatchFixture(t)
	if err := o.Stage(opening); err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(t.Context(), opening); err != nil {
		t.Fatal(err)
	}
	session, workload := f.log[2], f.log[5]
	session.MonotonicMS, session.UnixMS = 0, 0
	workload.MonotonicMS, workload.UnixMS, workload.Sequence = 0, 0, 4
	first, err := o.WitnessForStage(session)
	if err != nil {
		t.Fatal(err)
	}
	typo := workload
	typo.WorkspaceID = "wrong-workspace"
	second, err := o.WitnessForStage(typo)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.StageStops(first, second); !errors.Is(err, errInvalid) {
		t.Fatal("accepted a mismatched workspace", err)
	}
	if pending, err := o.Staged(); err != nil || len(pending) != 0 {
		t.Fatal("published only part of the pair", pending, err)
	}
	if _, err := o.WitnessForStage(session); !errors.Is(err, errInvalid) {
		t.Fatal("released the valid session stamp", err)
	}
	corrected, err := o.WitnessForStage(workload)
	if err != nil {
		t.Fatal("invalid workload retained its ordinal", err)
	}
	if err := o.StageStops(first, corrected); err != nil {
		t.Fatal("could not retry with the original session stamp", err)
	}
	for _, stop := range []Confirmation{first, corrected} {
		if err := o.Confirm(t.Context(), stop); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLiveStartExhaustionPreservesCleanup(t *testing.T) {
	for _, mode := range []string{"direct", "staged"} {
		t.Run(mode, func(t *testing.T) {
			f, cfg, start, stop := ownerEdges(t)
			o, err := OpenOwner(t.Context(), cfg, privateDir(t), f)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			if err := o.Confirm(t.Context(), f.log[0]); err != nil {
				t.Fatal(err)
			}
			// Model the final ordinal with one real workload still open.
			// No test lookup traverses the omitted historical prefix.
			o.head.Count = maxRecords - 1
			o.head.Last.Change.Sequence = o.head.Count
			start.Sequence, start.WorkloadID, start.AttemptID = maxRecords, "other", "next"
			blocked, err := o.WitnessForStage(start)
			if err == nil {
				err = o.Stage(blocked)
			}
			if !errors.Is(err, ErrFull) {
				t.Fatal("start consumed the final stop reservation", err)
			}
			stop.Sequence = maxRecords
			witness := o.Witness
			if mode == "staged" {
				witness = o.WitnessForStage
			}
			last, err := witness(stop)
			if err != nil {
				t.Fatal("exhausted opening blocked cleanup issuance", err)
			}
			if mode == "staged" {
				if err := o.Stage(last); err != nil {
					t.Fatal(err)
				}
			}
			if err := o.Confirm(t.Context(), last); err != nil {
				t.Fatal("exhausted opening blocked cleanup confirmation", err)
			}
			status, err := o.Status()
			if err != nil || status.Confirmed != maxRecords || status.RunningWorkloads != 0 {
				t.Fatal(status, err)
			}
		})
	}
}
