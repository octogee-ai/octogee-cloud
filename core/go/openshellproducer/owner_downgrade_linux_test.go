package openshellproducer

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

// Model the old decoder. Unknown observation metadata disappears when
// reconstructing Last for the interrupted-append byte-prefix check.
type legacyTail struct {
	Change struct {
		BootID, WorkerID, Realm, WorkspaceID, PlacementID string
		Epoch                                             uint64
		Sequence, MonotonicMS, UnixMS                     int64
		WorkloadID, SessionID, AttemptID, Kind            string
	}
	Binding json.RawMessage
}

func TestLiveCommittedJournalDowngrade(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	dir := privateDir(t)
	o, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	first, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(first); err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption after moving Last into events but before
	// updating the checkpoint. The pending queue has already drained.
	tail, err := encodedRecord(o.head.Last)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.events.WriteAt(tail, 0); err != nil {
		t.Fatal(err)
	}
	if err := o.events.Sync(); err != nil {
		t.Fatal(err)
	}
	raw, err := loadPrivate(o.root, ledgerHead)
	if err != nil {
		t.Fatal(err)
	}
	body, marked := bytes.CutPrefix(raw, []byte(committedHeader))
	if !marked || committedHeader != "openshell-committed-v2\n" {
		t.Fatal("missing committed journal version")
	}
	var legacy struct{ Last legacyTail }
	if err := json.Unmarshal(body, &legacy); err != nil {
		t.Fatal(err)
	}
	old, err := json.Marshal(legacy.Last)
	if err != nil || bytes.HasPrefix(append(old, '\n'), tail) {
		t.Fatal("legacy reconstruction must drop staging metadata", err)
	}
	var current struct{ Last ownerRecord }
	if err := json.Unmarshal(body, &current); err != nil {
		t.Fatal(err)
	}
	if exact, err := encodedRecord(current.Last); err != nil || !bytes.Equal(exact, tail) {
		t.Fatal("current decoder lost interrupted-append tail", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if err := recovered.Confirm(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	last, err := recovered.Witness(stop)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.Confirm(t.Context(), last); err != nil {
		t.Fatal(err)
	}
	raw, err = loadPrivate(recovered.root, ledgerHead)
	if err != nil || json.Valid(raw) {
		t.Fatal("direct tail erased the version of the committed journal", err)
	}
}

func TestLiveIntentPrefixReplay(t *testing.T) {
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
		a.Sequence, a.UnixMS, a.MonotonicMS = seq, 0, 0
		stamp, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	session, workload := witness(f.log[2], 3), witness(f.log[5], 4)
	if err := o.StageStops(session, workload); err != nil {
		t.Fatal(err)
	}
	start := f.log[0]
	start.AttemptID = "new"
	intent := witness(start, 5)
	var checkpoint []byte
	refused := errors.New("interrupted admission")
	rejected, failure := o.StageDispatch(intent, func() error {
		var err error
		checkpoint, err = loadPrivate(o.root, ledgerHead)
		if err != nil {
			return err
		}
		return refused
	}, func(Confirmation) error { return nil })
	if rejected != refused || failure != nil {
		t.Fatal(rejected, failure)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeDispatchCheckpoint(dir, checkpoint); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	for _, stop := range []Confirmation{session, workload} {
		if err := recovered.StageStops(session, workload); err != nil {
			t.Fatal("recovered intent blocked an exact stop replay", err)
		}
		if err := recovered.Stage(stop); err != nil {
			t.Fatal(err)
		}
		bad := workload
		bad.AttemptID = "wrong"
		if recovered.StageStops(session, bad) == nil {
			t.Fatal("accepted divergent stop replay")
		}
		if err := recovered.Confirm(t.Context(), stop); err != nil {
			t.Fatal(err)
		}
	}
	if err := recovered.StageStops(session, workload); err != nil {
		t.Fatal(err)
	}
	if recovered.Stage(intent) == nil || recovered.Confirm(t.Context(), intent) == nil {
		t.Fatal("promoted unresolved intent")
	}
	start.Sequence, start.UnixMS, start.MonotonicMS = 6, 0, 0
	if _, err := recovered.WitnessForStage(start); err == nil {
		t.Fatal("allowed new evidence after unresolved intent")
	}
}

func TestLiveCommittedJournalUpgrade(t *testing.T) {
	t.Parallel()
	o, f, cfg, dir, _, session := dispatchFixture(t)
	// The first record contains no staging metadata. Its encoding must
	// remain readable by owners which support direct observations only.
	raw, err := loadPrivate(o.root, ledgerHead)
	if err != nil || !json.Valid(raw) {
		t.Fatal("direct-only log changed format", err)
	}
	if err := o.Stage(session); err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	// A previous build serialized this committed head without a header.
	old, err := json.Marshal(o.head)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeDispatchCheckpoint(dir, old); err != nil {
		t.Fatal(err)
	}
	inspect, err := OpenOwner(t.Context(), cfg, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer inspect.Close()
	raw, err = loadPrivate(inspect.root, ledgerHead)
	if err != nil || !bytes.Equal(raw, old) {
		t.Fatal("replay changed the checkpoint", err)
	}
	if err := inspect.Close(); err != nil {
		t.Fatal(err)
	}
	writer, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	raw, err = loadPrivate(writer.root, ledgerHead)
	if err != nil || json.Valid(raw) || !bytes.HasSuffix(raw, old) {
		t.Fatal("writer failed to mark the prior journal without changing evidence", err)
	}
	if err := writer.Confirm(t.Context(), session); err != nil {
		t.Fatal(err)
	}
}
