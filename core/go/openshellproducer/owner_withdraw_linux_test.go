package openshellproducer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	t.Parallel()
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
	// Direct observations expose the durable withdrawal generation,
	// even when staging stamps would already require a pending entry.
	direct, err := o.Witness(start)
	if err != nil {
		t.Fatal(err)
	}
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
	retry, err := o.Witness(start)
	if err != nil {
		t.Fatal(err)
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
	// Reopen from the exact refusal boundary. Neither graceful close
	// nor a replacement reservation may mask an unsynced withdrawal.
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
	o = open()
	if pending, err := o.Staged(); err != nil || len(pending) != 0 {
		t.Fatal("recovered a withdrawn intent", pending, err)
	}
	for _, a := range []Confirmation{first, next, effective, direct, retry} {
		if err := o.Confirm(ctx, a); !errors.Is(err, errInvalid) {
			t.Fatal("restart admitted a withdrawn reservation", err)
		}
	}
	later, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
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

func TestLiveWithdrawFirstRefusalCheckpoint(t *testing.T) {
	t.Parallel()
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
	first, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("first refusal")
	rejected, failed := o.StageDispatch(first, func() error { return refused }, func(Confirmation) error {
		t.Fatal("dispatched a refused workload")
		return nil
	})
	if rejected != refused || failed != nil {
		t.Fatal(rejected, failed)
	}
	// Stop at the first refusal. A later withdrawal or graceful close
	// could otherwise persist a generation that was missing at this point.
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
	if pending, err := recovered.Staged(); err != nil || len(pending) != 0 {
		t.Fatal("recovered a refused dispatch", pending, err)
	}
	if err := recovered.Confirm(t.Context(), direct); !errors.Is(err, errInvalid) {
		t.Fatal("first refusal failed to invalidate the direct witness", err)
	}
	if err := recovered.Confirm(t.Context(), first); !errors.Is(err, errInvalid) {
		t.Fatal("first refusal admitted a speculative opening", err)
	}
	fresh, err := recovered.Witness(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.Confirm(t.Context(), fresh); err != nil {
		t.Fatal("fresh evidence blocked after first refusal", err)
	}
}

func TestLiveWithdrawRestageCheckpoint(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

	// Frozen pending-v1 checkpoint and envelope. Only Linux boot identity
	// and the three clock values are specific to this running machine.
	const checkpoint = `openshell-pending-v1
{"Worker":"node","Boot":"%[1]s","Count":0,"offset":%[2]d,"Digest":[0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0],"Last":{"Change":{"BootID":"","WorkerID":"","Realm":"","WorkspaceID":"","PlacementID":"","Epoch":0,"Sequence":0,"MonotonicMS":0,"UnixMS":0,"WorkloadID":"","SessionID":"","AttemptID":"","Kind":""},"Binding":{"placementId":"","workerId":"","realm":"","region":"","tenantId":"","builderId":"","gatewayId":"","agentId":"","epoch":0,"resources":{"milliCPU":0,"memoryMiB":0,"tasks":0,"diskMiB":0,"inodes":0,"slots":0},"workspaceName":"","phase":"","reservedAt":"0001-01-01T00:00:00Z","expiresAt":"0001-01-01T00:00:00Z"}},"pending":[{"BootID":"%[1]s","WorkerID":"node","Realm":"test-node","WorkspaceID":"w","PlacementID":"p","Epoch":3,"Sequence":1,"MonotonicMS":%[3]d,"UnixMS":%[4]d,"WorkloadID":"sandbox","SessionID":"","AttemptID":"running","Kind":"workload_start"}]}`
	f, cfg, _, _ := ownerEdges(t)
	dir := privateDir(t)
	direct := f.log[0]
	raw = []byte(fmt.Sprintf(checkpoint, cfg.BootID, direct.UnixMS-direct.MonotonicMS, direct.MonotonicMS, direct.UnixMS))
	sum := sha256.Sum256(raw)
	if err := os.WriteFile(filepath.Join(dir, "head"), append(sum[:], raw...), 0600); err != nil {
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
