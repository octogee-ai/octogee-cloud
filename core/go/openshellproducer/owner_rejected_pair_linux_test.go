package openshellproducer

import (
	"errors"
	"testing"
)

func TestLiveStartExhaustionPreservesCleanup(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"direct", "staged"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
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
