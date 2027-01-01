package openshellproducer

import (
	"bytes"
	"slices"
	"testing"
)

func TestLiveStageStopsAtomic(t *testing.T) {
	t.Parallel()
	o, f, cfg, dir, _, opening := dispatchFixture(t)
	if err := o.Stage(opening); err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(t.Context(), opening); err != nil {
		t.Fatal(err)
	}
	witness := func(a Confirmation, seq int64) Confirmation {
		t.Helper()
		a.MonotonicMS, a.UnixMS, a.Sequence = 0, 0, seq
		stamp, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	session, workload := witness(f.log[2], 3), witness(f.log[5], 4)
	before, err := loadPrivate(o.root, ledgerHead)
	if err != nil {
		t.Fatal(err)
	}
	bad := workload
	bad.AttemptID = "another"
	if o.StageStops(session, bad) == nil {
		t.Fatal("accepted an invalid second stop")
	}
	checkpoint, err := loadPrivate(o.root, ledgerHead)
	if err != nil || !bytes.Equal(before, checkpoint) {
		t.Fatal("second stop refusal published a partial checkpoint", err)
	}
	if pending, err := o.Staged(); err != nil || len(pending) != 0 {
		t.Fatal("second stop refusal exposed a partial pair", pending, err)
	}
	if err := o.StageStops(session, workload); err != nil {
		t.Fatal(err)
	}
	checkpoint, err = loadPrivate(o.root, ledgerHead)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	// Use the exact first checkpoint, without a graceful-close flush.
	if err := writeDispatchCheckpoint(dir, checkpoint); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	pair := []Confirmation{session, workload}
	if pending, err := recovered.Staged(); err != nil || !slices.Equal(pending, pair) {
		t.Fatal("missing observed stop after recovery", pending, err)
	}
	for _, a := range pair {
		if err := recovered.StageStops(session, workload); err != nil {
			t.Fatal("retry across committed prefix failed", err)
		}
		if err := recovered.Confirm(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if err := recovered.StageStops(session, workload); err != nil {
		t.Fatal(err)
	}
	if recovered.StageStops(session, bad) == nil {
		t.Fatal("accepted divergent replay")
	}
	status, err := recovered.Status()
	if err != nil || status.Confirmed != 4 || status.OpenSessions != 0 || status.RunningWorkloads != 0 {
		t.Fatal(status, err)
	}
}
