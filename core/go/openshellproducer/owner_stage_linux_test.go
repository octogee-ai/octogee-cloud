package openshellproducer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestLiveStageBeforeHistoryCommit(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	dir := privateDir(t)
	open := func(h PlacementHistory) *Owner {
		t.Helper()
		o, err := OpenOwner(t.Context(), cfg, dir, h)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { o.Close() })
		return o
	}
	o := open(f)
	stamped, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	changed := stamped
	changed.WorkloadID = "substitute"
	if o.Stage(changed) == nil {
		t.Fatal("staged an unwitnessed substitution")
	}
	last, err := o.WitnessForStage(stop)
	if err != nil {
		t.Fatal(err)
	}
	if o.Stage(last) == nil {
		t.Fatal("skipped first ordinal")
	}
	for _, a := range []Confirmation{stamped, stamped, last} {
		if err := o.Stage(a); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := loadPrivate(o.root, ledgerHead)
	if err != nil || json.Valid(raw) {
		t.Fatal("a legacy owner could silently discard staged observations", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open(nil)
	pending, err := o.Staged()
	if err != nil || !slices.Equal(pending, []Confirmation{stamped, last}) {
		t.Fatal(pending, err)
	}
	pending[0] = changed
	pending, err = o.Staged()
	if err != nil || pending[0] != stamped || o.Stage(stamped) == nil {
		t.Fatal("recovery mutated pending evidence")
	}
	s, err := o.Status()
	if err != nil || s.Confirmed != 0 {
		t.Fatal("pending became confirmed during recovery")
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open(f)
	if o.Confirm(t.Context(), changed) == nil || o.Confirm(t.Context(), last) == nil {
		t.Fatal("overwrote or skipped pending evidence")
	}
	if err := o.Confirm(t.Context(), stamped); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open(f)
	pending, err = o.Staged()
	if err != nil || !slices.Equal(pending, []Confirmation{last}) {
		t.Fatal(pending, err)
	}
	if err := o.Confirm(t.Context(), stamped); err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(t.Context(), last); err != nil {
		t.Fatal(err)
	}
	pending, err = o.Staged()
	if err != nil || len(pending) != 0 {
		t.Fatal(pending, err)
	}
	got, err := o.Confirmation(t.Context(), cfg.BootID, 2)
	if err != nil || got != last {
		t.Fatal(got, err)
	}
	raw, err = loadPrivate(o.root, ledgerHead)
	body, marked := bytes.CutPrefix(raw, []byte(committedHeader))
	if err != nil || !marked || !json.Valid(body) {
		t.Fatal("drained log lost its committed format marker", err)
	}
}

func TestLiveStageBoundsAndRecovery(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	dir := privateDir(t)
	o, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	stop.Sequence = 1
	bad, err := o.WitnessForStage(stop)
	if err != nil {
		t.Fatal(err)
	}
	if o.Stage(bad) == nil {
		t.Fatal("staged stop without a start")
	}
	for i := int64(1); i <= maxPending; i++ {
		a := start
		a.Sequence = i
		a.WorkloadID = fmt.Sprint(i)
		a.AttemptID = a.WorkloadID
		a, err = o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Stage(a); err != nil {
			t.Fatalf("stage %d: %v", i, err)
		}
	}
	pending, err := o.Staged()
	if err != nil || len(pending) != 96 {
		t.Fatal(len(pending), err)
	}
	stop.Sequence, stop.WorkloadID, stop.AttemptID = 97, "1", "1"
	if issued, err := o.WitnessForStage(stop); !errors.Is(err, ErrFull) || issued != (Confirmation{}) {
		t.Fatal("issued a stamp outside the staging window", issued, err)
	}
	if err := o.Confirm(t.Context(), pending[0]); err != nil {
		t.Fatal(err)
	}
	last, err := o.WitnessForStage(stop)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(last); err != nil {
		t.Fatal(err)
	}
	want := append(pending[1:], last)
	pending, err = o.Staged()
	if err != nil || !slices.Equal(pending, want) {
		t.Fatal("draining one slot did not preserve the exact staged suffix and retried stop", err)
	}
	pending[3].UnixMS++
	h := o.head
	h.Pending = pending
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err = writePrivate(o.root, o.lock, ledgerScratch, ledgerHead, append([]byte(stagedHeader), b...)); err != nil {
		t.Fatal(err)
	}
	if err = o.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := OpenOwner(t.Context(), cfg, dir, f); err == nil {
		other.Close()
		t.Fatal("recovered inconsistent clock")
	}
}

func TestLiveStageCompetingLookup(t *testing.T) {
	t.Parallel()
	f, cfg, start, _ := ownerEdges(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	h := delayedPlacement{f, make(chan struct{}), make(chan struct{})}
	dir := privateDir(t)
	o, err := OpenOwner(ctx, cfg, dir, h)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer o.Close()
	defer cancel()
	other := start
	other.WorkloadID = "other"
	substitute, err := o.Witness(other)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- o.Confirm(ctx, substitute) }()
	select {
	case <-h.entered:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	a, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(a); err != nil {
		t.Fatal(err)
	}
	close(h.resume)
	if err := <-done; !errors.Is(err, errInvalid) {
		t.Fatal("competing confirmation displaced staged evidence", err)
	}
	check := func(owner *Owner) {
		t.Helper()
		if status, err := owner.Status(); err != nil || status.Confirmed != 0 || status.RunningWorkloads != 0 {
			t.Fatal("competing confirmation advanced the ledger", status, err)
		}
		if pending, err := owner.Staged(); err != nil || !slices.Equal(pending, []Confirmation{a}) {
			t.Fatal("competing confirmation changed pending evidence", pending, err)
		}
	}
	check(o)
	// Recover the exact result of the rejected append, before Close can
	// publish another checkpoint. Use the normal history on reopen.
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
	recovered, err := OpenOwner(ctx, cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	check(recovered)
	if err := recovered.Confirm(ctx, a); err != nil {
		t.Fatal("original evidence no longer confirmable", err)
	}
}

func TestLiveStageFenceDuringLookup(t *testing.T) {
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
	start.Sequence, start.AttemptID = 3, "second"
	next := stage(start)
	f.placement.Phase = "fenced"
	if err := o.Confirm(t.Context(), last); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o, err = OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if pending, err := o.Staged(); err != nil || !slices.Equal(pending, []Confirmation{next}) {
		t.Fatal(pending, err)
	}
	if err := o.Confirm(t.Context(), next); err == nil {
		t.Fatal("promoted an opening after a fence")
	}
}

func TestLiveWitnessWithoutStagingDuringLookup(t *testing.T) {
	t.Parallel()
	f, cfg, start, stop := ownerEdges(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	h := delayedPlacement{f, make(chan struct{}), make(chan struct{})}
	o, err := OpenOwner(ctx, cfg, privateDir(t), h)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer o.Close()
	defer cancel()
	first, err := o.Witness(start)
	if err != nil {
		t.Fatal(err)
	}
	if o.Stage(first) == nil {
		t.Fatal("direct witness was registered for staging")
	}
	done := make(chan error, 1)
	go func() { done <- o.Confirm(ctx, first) }()
	select {
	case <-h.entered:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The caller retains direct evidence independently of the staging queue.
	var outstanding []Confirmation
	for seq := int64(2); seq <= 97; seq++ {
		a := start
		a.AttemptID = fmt.Sprint(seq)
		if seq == 97 {
			a = stop
		} else {
			a.WorkloadID = a.AttemptID
		}
		a.Sequence = seq
		w, err := o.Witness(a)
		if err != nil {
			t.Fatalf("direct witness %d: %v", seq, err)
		}
		outstanding = append(outstanding, w)
	}
	close(h.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, w := range outstanding {
		if err := o.Confirm(ctx, w); err != nil {
			t.Fatalf("direct confirmation %d: %v", w.Sequence, err)
		}
	}
	got, err := o.Confirmation(ctx, cfg.BootID, 97)
	if err != nil || got != outstanding[len(outstanding)-1] {
		t.Fatal("direct stop was restamped", got, err)
	}
}
