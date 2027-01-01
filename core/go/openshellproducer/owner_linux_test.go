package openshellproducer

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// The runtime witness and historical placement authority are independent.
// The latter must not be consulted again for an already committed ordinal.
func TestLiveOwnerEvidence(t *testing.T) {
	t.Parallel()
	if !ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires dedicated UID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	f := ownerLog(t)
	cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID, JournalDir: privateDir(t), Socket: filepath.Join(privateDir(t), "socket"), MeterUID: 65532}
	dir := privateDir(t)
	open := func() *Owner {
		t.Helper()
		o, err := OpenOwner(ctx, cfg, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := open()
	defer func() { o.Close() }()
	if other, err := OpenOwner(ctx, cfg, dir, f); err == nil {
		other.Close()
		t.Fatal("multiple occupancy")
	}
	expect := func(a Confirmation, ok bool) {
		t.Helper()
		if err := o.Confirm(ctx, a); (err == nil) != ok {
			t.Fatalf("unexpected %s %d result: %v", a.Kind, a.Sequence, err)
		}
	}
	first := f.log[0]
	expect(f.log[1], false)
	for _, mutate := range []func(*Confirmation){
		func(a *Confirmation) { a.Kind = usage.SessionStart; a.SessionID = "shell" },
		func(a *Confirmation) { a.Kind = usage.AllocationStart; a.WorkloadID = "" },
		func(a *Confirmation) { a.Kind = usage.WorkloadStop },
		func(a *Confirmation) { a.Realm = "other" },
		func(a *Confirmation) { a.Epoch++ },
		func(a *Confirmation) { a.MonotonicMS += 60000; a.UnixMS += 60000 },
		func(a *Confirmation) { a.UnixMS += 12000 },
	} {
		bad := first
		mutate(&bad)
		expect(bad, false)
	}
	expect(first, true)
	expect(f.log[1], true)
	before, err := o.Status()
	if err != nil || before.Confirmed != 2 || before.OpenSessions != 1 || before.RunningWorkloads != 1 || before.AvailableStarts != 49998 {
		t.Fatal(before, err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open()
	if got, err := o.Status(); err != nil || got != before {
		t.Fatal("restart lost stop reservations", got, err)
	}
	bad := f.log[2]
	bad.AttemptID = "not-started"
	expect(bad, false)
	bad = f.log[5]
	bad.Sequence = 3
	expect(bad, false)
	bad = f.log[2]
	bad.SessionID = "other"
	expect(bad, false)
	old := f.placement
	f.placement.BuilderID = "another"
	expect(f.log[2], false)
	f.placement = old
	expect(f.log[2], true)
	bad = f.log[3]
	bad.AttemptID = "initial"
	expect(bad, false)
	expect(f.log[3], true)
	f.placement.Phase = "fenced"
	f.placement.FencedAt = time.UnixMilli(f.log[4].UnixMS)
	expect(f.log[4], true)
	expect(f.log[5], true)
	if got, err := o.Status(); err != nil || got.Confirmed != 6 || got.OpenSessions != 0 || got.RunningWorkloads != 0 || got.AvailableStarts != 49997 {
		t.Fatal(got, err)
	}
	expect(first, true)
	bad = first
	bad.WorkloadID = "changed"
	expect(bad, false)
	bad = first
	bad.Sequence = 7
	bad.AttemptID = "new"
	bad.MonotonicMS = f.log[5].MonotonicMS
	bad.UnixMS = f.log[5].UnixMS
	expect(bad, false)
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open()
	if p, err := o.Placement(ctx, first.PlacementID, first.Epoch, 1); err != nil || p.Phase != "active" || p.BuilderID != "builder" {
		t.Fatal(p, err)
	}
	if p, err := o.Placement(ctx, first.PlacementID, first.Epoch, 6); err != nil || p.Phase != "fenced" {
		t.Fatal(p, err)
	}
	if _, err := o.Placement(ctx, first.PlacementID, first.Epoch+1, 1); err == nil {
		t.Fatal("substituted epoch")
	}
	var facts []usage.Event
	for i := int64(1); i <= 6; i++ {
		row, err := cfg.observation(ctx, o, i)
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, row)
	}
	report, err := usage.Project(facts, usage.Query{Environment: "test", TenantID: "owner", BuilderID: "builder", FromMS: first.UnixMS, ToMS: f.log[5].UnixMS + 1})
	if err != nil || report.BuilderMS != 1000 || report.SessionMS != 1000 || report.RunningMS != 2500 || report.AllocatedMS != 0 || report.Pending != 0 {
		t.Fatal(report, err)
	}
	if _, err := o.Confirmation(ctx, cfg.BootID, 8); err == nil {
		t.Fatal("skipped ordinal")
	}
	c, stop := context.WithCancel(ctx)
	stop()
	if _, err := o.Confirmation(c, cfg.BootID, 7); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestLiveOwnerTail(t *testing.T) {
	t.Parallel()
	if !ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires dedicated UID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f := ownerLog(t)
	cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID}
	dir := privateDir(t)
	o, err := OpenOwner(ctx, cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	reply := make(chan Confirmation, 1)
	go func() { a, _ := o.Confirmation(ctx, cfg.BootID, 1); reply <- a }()
	stamp := f.log[0]
	stamp.MonotonicMS, stamp.UnixMS = 0, 0
	event, err := o.Witness(stamp)
	if err != nil || event.MonotonicMS <= f.log[0].MonotonicMS || event.UnixMS > time.Now().UnixMilli()+10 {
		t.Fatal(event, err)
	}
	if err := o.Confirm(ctx, event); err != nil {
		t.Fatal(err)
	}
	stop := event
	stop.MonotonicMS, stop.UnixMS = 0, 0
	stop.Kind, stop.Sequence = usage.WorkloadStop, 2
	stop, err = o.Witness(stop)
	if err != nil || o.Confirm(ctx, stop) != nil {
		t.Fatal("stop confirmation failed", err)
	}
	if got := <-reply; got != event {
		t.Fatal(got)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "events"), 0); err != nil {
		t.Fatal(err)
	}
	if other, err := OpenOwner(ctx, cfg, dir, f); err == nil {
		other.Close()
		t.Fatal("truncated ledger accepted")
	}
}

func TestLiveOwnerReconciliation(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())
	if !ValidPeerUID(uid) {
		t.Skip("requires dedicated UID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f := ownerLog(t)
	cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID, MeterUID: 65532, JournalDir: privateDir(t), Socket: filepath.Join(privateDir(t), "sock")}
	if uid == cfg.MeterUID {
		cfg.MeterUID = 59244
	}
	dir := privateDir(t)
	// Missing ledger may not be mistaken for a new callback while
	// reconciling a receipt from the previous process.
	prefix := *f
	prefix.log = prefix.log[:1]
	if err := RunLifecycle(ctx, cfg, &prefix); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if err := RunOwner(ctx, cfg, dir, f, func(context.Context, *Owner) error {
		t.Error("accepted callbacks before reconciling missing evidence")
		return nil
	}); err == nil || ctx.Err() != nil {
		t.Fatal("missing evidence failed to stop intake", err)
	}
	if _, err := os.Lstat(cfg.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published socket on missing history")
	}
}

func TestLiveOwnerRecovery(t *testing.T) {
	t.Parallel()
	if !ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires dedicated UID")
	}
	f := ownerLog(t)
	ctx := t.Context()
	dir := privateDir(t)
	cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID}
	if o, err := OpenOwner(ctx, cfg, dir, nil); err == nil {
		o.Close()
		t.Fatal("recovery initialized an absent log")
	}
	write := func(a Confirmation) {
		t.Helper()
		o, err := OpenOwner(ctx, cfg, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		defer o.Close()
		if err = o.Confirm(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	write(f.log[0])
	write(f.log[1])
	checkpoint := filepath.Join(dir, "head")
	durable, err := os.ReadFile(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	write(f.log[2])
	// A crash can leave the previous head appended before the next
	// atomic rename. Only that exact duplicate (or its prefix) is safe.
	if err = os.WriteFile(checkpoint, durable, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := OpenOwner(ctx, cfg, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Placement(ctx, "p", 3, 3); err == nil {
		t.Fatal("invented an uncommitted endpoint")
	}
	if err := r.Confirm(ctx, f.log[2]); err == nil {
		t.Fatal("recovery accepted activity")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	write(f.log[2])
	events := filepath.Join(dir, "events")
	body, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	body[0] ^= 1
	if err := os.WriteFile(events, body, 0600); err != nil {
		t.Fatal(err)
	}
	if o, err := OpenOwner(ctx, cfg, dir, nil); err == nil {
		o.Close()
		t.Fatal("accepted damaged raw evidence")
	}
}
