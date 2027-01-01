package openshellproducer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type delayedPlacement struct {
	*lifecycleFixture
	entered, resume chan struct{}
}

func (h delayedPlacement) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	if seq == 1 {
		close(h.entered)
		select {
		case <-ctx.Done():
			return pool.Placement{}, ctx.Err()
		case <-h.resume:
		}
	}
	return h.lifecycleFixture.Placement(ctx, id, epoch, seq)
}

func ownerEdges(t *testing.T) (*lifecycleFixture, LifecycleConfig, Confirmation, Confirmation) {
	t.Helper()
	if !ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires dedicated UID")
	}
	f := ownerLog(t)
	start, stop := f.log[0], f.log[5]
	start.MonotonicMS, start.UnixMS = 0, 0
	stop.MonotonicMS, stop.UnixMS, stop.Sequence = 0, 0, 2
	return f, LifecycleConfig{Enabled: true, WorkerID: start.WorkerID, BootID: start.BootID}, start, stop
}

func TestLiveWitnessDuringPlacement(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	h := delayedPlacement{f, make(chan struct{}), make(chan struct{})}
	o, err := OpenOwner(ctx, cfg, privateDir(t), h)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer o.Close()
	defer cancel()
	start, err = o.Witness(start)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- o.Confirm(ctx, start) }()
	select {
	case <-h.entered:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop, err = o.Witness(stop)
	if err != nil {
		t.Fatal("stop lost its original timestamp during lookup", err)
	}
	if stop.UnixMS-start.UnixMS != stop.MonotonicMS-start.MonotonicMS {
		t.Fatal("unstable clock offset")
	}
	if o.Confirm(ctx, stop) == nil {
		t.Fatal("stop committed ahead of start")
	}
	close(h.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(ctx, stop); err != nil {
		t.Fatal(err)
	}
	if got, err := o.Confirmation(ctx, cfg.BootID, 2); err != nil || got != stop {
		t.Fatal("stop was restamped", got, err)
	}
}

func TestLivePlacementTimeRoundTrip(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	ctx := t.Context()
	dir := privateDir(t)
	f.placement.ConfirmedAt = time.Now().Add(-time.Second)
	commit := func(a Confirmation) {
		t.Helper()
		o, err := OpenOwner(ctx, cfg, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		defer o.Close()
		witnessed, err := o.Witness(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Confirm(ctx, witnessed); err != nil {
			t.Fatal(err)
		}
	}
	commit(start)
	commit(stop) // Reopen against the original in-memory placement.
	dir = privateDir(t)
	commit(start)
	saved, err := json.Marshal(f.placement)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded pool.Placement
	if err := json.Unmarshal(saved, &reloaded); err != nil {
		t.Fatal(err)
	}
	f.placement = reloaded
	commit(stop)
}

func TestLiveInterruptedOwnerInitialization(t *testing.T) {
	t.Parallel()
	f, cfg, _, _ := ownerEdges(t)
	ctx := t.Context()
	dir := privateDir(t)
	scratch := filepath.Join(dir, ".head.new")
	if err := os.WriteFile(scratch, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if o, err := OpenOwner(ctx, cfg, dir, nil); err == nil {
		o.Close()
		t.Fatal("replay initialized missing log")
	}
	if raw, err := os.ReadFile(scratch); err != nil || string(raw) != "partial" {
		t.Fatal("replay changed scratch")
	}
	o, err := OpenOwner(ctx, cfg, dir, f)
	if err != nil {
		t.Fatal("live writer could not recover interrupted first checkpoint", err)
	}
	if err := o.Confirm(ctx, f.log[0]); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "head")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scratch, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if other, err := OpenOwner(ctx, cfg, dir, f); err == nil {
		other.Close()
		t.Fatal("accepted events with missing checkpoint")
	}
	if raw, err := os.ReadFile(scratch); err != nil || string(raw) != "stale" {
		t.Fatal("changed unrecoverable directory")
	}
}
