package openshellproducer

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// Confirm checks cancellation before waiting for the admission mutex.
type enteringConfirm struct {
	context.Context
	once    sync.Once
	entered chan struct{}
}

func (c *enteringConfirm) Err() error {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Err()
}

func TestLiveWithdrawQueuedConfirm(t *testing.T) {
	f, cfg, start, stop := ownerEdges(t)
	dir := privateDir(t)
	open := func() *Owner {
		t.Helper()
		o, err := OpenOwner(t.Context(), cfg, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { o.Close() })
		return o
	}
	o := open()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check := &enteringConfirm{Context: ctx, entered: make(chan struct{})}
	first, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("withdraw")
	done := make(chan error, 1)
	rejected, failed := o.StageDispatch(first, func() error {
		go func() { done <- o.Confirm(check, first) }()
		select {
		case <-check.entered:
			return refused
		case <-ctx.Done():
			return ctx.Err()
		}
	}, func(Confirmation) error { return nil })
	if rejected != refused || failed != nil {
		t.Fatal(rejected, failed)
	}
	if err := <-done; !errors.Is(err, errInvalid) {
		t.Fatal("queued confirmation admitted a refused workload", err)
	}
	if err := o.Confirm(ctx, first); !errors.Is(err, errInvalid) {
		t.Fatal("retry admitted a refused workload", err)
	}
	next, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	var effective Confirmation
	rejected, failed = o.StageDispatch(next, func() error { return nil }, func(a Confirmation) error {
		effective = a
		return refused
	})
	if rejected != refused || failed != nil {
		t.Fatal(rejected, failed)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open()
	later, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []Confirmation{first, next, effective} {
		if err := o.Confirm(ctx, a); !errors.Is(err, errInvalid) {
			t.Fatal("restart admitted a withdrawn reservation", err)
		}
	}
	if err := o.Stage(later); err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(ctx, later); err != nil {
		t.Fatal(err)
	}
	end, err := o.Witness(stop)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(ctx, end); err != nil {
		t.Fatal("direct confirmation failed", err)
	}
}

func TestLiveWithdrawRestageCheckpoint(t *testing.T) {
	o, f, cfg, dir, _, session := dispatchFixture(t)
	var effective Confirmation
	rejected, failed := o.StageDispatch(session, func() error { return nil }, func(a Confirmation) error {
		effective = a
		return nil
	})
	if rejected != nil || failed != nil {
		t.Fatal(rejected, failed)
	}
	if err := o.Stage(effective); err != nil {
		t.Fatal(err)
	}
	// Save immediately after Stage returns. A graceful Close can otherwise
	// disguise a missing sync and allow a false positive on recovery.
	checkpoint, err := loadPrivate(o.root, ledgerHead)
	if err != nil {
		t.Fatal(err)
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
	if err := recovered.Confirm(t.Context(), effective); err != nil {
		t.Fatal("restage returned success without persisting the accepted clock", err)
	}
}

func TestLiveWithdrawLegacyCheckpoint(t *testing.T) {
	// Existing journal entries are byte-hashed. Re-encoding a record
	// without a staging identity must preserve the original encoding.
	const legacy = `{"BootID":"boot","WorkerID":"node","Realm":"test-node","WorkspaceID":"w","PlacementID":"p","Epoch":3,"Sequence":1,"MonotonicMS":42,"UnixMS":99,"WorkloadID":"sandbox","SessionID":"","AttemptID":"running","Kind":"workload_start"}`
	var entry Confirmation
	if err := json.Unmarshal([]byte(legacy), &entry); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(entry)
	if err != nil || string(raw) != legacy {
		t.Fatal("legacy record encoding changed", string(raw), err)
	}

	f, cfg, start, _ := ownerEdges(t)
	dir := privateDir(t)
	o, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	direct, err := o.Witness(start)
	if err != nil {
		t.Fatal(err)
	}
	h := o.head
	h.Pending = []Confirmation{direct}
	raw, err = json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeDispatchCheckpoint(dir, append([]byte(stagedHeader), raw...)); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if pending, err := recovered.Staged(); err != nil || len(pending) != 1 || pending[0] != direct {
		t.Fatal("missing legacy pending evidence", pending, err)
	}
	if err := recovered.Confirm(t.Context(), direct); err != nil {
		t.Fatal("legacy pending evidence could not be confirmed", err)
	}
}
