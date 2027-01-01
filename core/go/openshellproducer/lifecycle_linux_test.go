package openshellproducer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type lifecycleFixture struct {
	placement pool.Placement
	log       []Confirmation
	end       error
	read      func(int64)
}

func (f *lifecycleFixture) Confirmation(ctx context.Context, _ string, seq int64) (Confirmation, error) {
	if f.read != nil {
		f.read(seq)
	}
	if seq < 1 {
		return Confirmation{}, errInvalid
	}
	if seq <= int64(len(f.log)) {
		return f.log[seq-1], nil
	}
	if f.end != nil {
		return Confirmation{}, f.end
	}
	<-ctx.Done()
	return Confirmation{}, ctx.Err()
}
func (f *lifecycleFixture) Placement(context.Context, string, uint64, int64) (pool.Placement, error) {
	return f.placement, nil
}

func ownerLog(t *testing.T) *lifecycleFixture {
	t.Helper()
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	ms, offset, err := clockReader(linuxClock).sample()
	if err != nil || ms < 5000 {
		t.Fatal(err)
	}
	p := pool.Placement{WorkerID: "node", PlacementID: "p", Epoch: 3, TenantID: "owner", BuilderID: "builder", Realm: "test-node", WorkspaceID: "w", Phase: "active", ConfirmedAt: time.UnixMilli(ms + offset - 5000), ExpiresAt: time.UnixMilli(ms + offset + 60000)}
	f := &lifecycleFixture{placement: p, end: io.EOF}
	for i, kind := range []string{usage.WorkloadStart, usage.SessionStart, usage.SessionStop, usage.SessionStart, usage.SessionStop, usage.WorkloadStop} {
		c := Confirmation{BootID: boot, Sequence: int64(i + 1), WorkerID: "node", Realm: p.Realm, PlacementID: "p", WorkspaceID: "w", Epoch: 3, WorkloadID: "sandbox", AttemptID: "running", Kind: kind, MonotonicMS: ms - 4000 + int64(i*500)}
		c.UnixMS = offset + c.MonotonicMS
		if i > 0 && i < 5 {
			c.SessionID = "session"
			c.AttemptID = "initial"
			if i >= 3 {
				c.AttemptID = "resumed"
			}
		}
		f.log = append(f.log, c)
	}
	return f
}

func TestLiveLifecycleReconcile(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	uid := uint32(os.Geteuid())
	if !ValidPeerUID(uid) {
		t.Skip("requires a dedicated eligible non-root UID for peer authentication")
	}
	f := ownerLog(t)
	cfg := LifecycleConfig{WorkerID: "node", BootID: f.log[0].BootID, JournalDir: privateDir(t), Socket: filepath.Join(privateDir(t), "socket"), MeterUID: 65532}
	if uid == cfg.MeterUID {
		cfg.MeterUID = 59244
	}
	if err := RunLifecycle(ctx, cfg, f); err == nil {
		t.Fatal("default admitted")
	}
	cfg.Enabled = true
	cfg.BootID = "wrong"
	if err := RunLifecycle(ctx, cfg, f); err == nil {
		t.Fatal("wrong boot admitted")
	}
	cfg.BootID = f.log[0].BootID
	other := cfg
	cfg.MeterUID = uid
	if err := RunLifecycle(ctx, cfg, f); err == nil {
		t.Fatal("same UID admitted")
	}
	// Exercise recovery with the actual kernel identity of this isolated runner.
	head := *f
	head.log = head.log[:2]
	if err := RunLifecycle(ctx, other, &head); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	// A changed authoritative record must prevent even pending delivery.
	source, err := OpenSource(cfg.JournalDir, cfg.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if source != nil {
			source.Close()
		}
	}()
	f.log[0].AttemptID = "tamper"
	if err := source.runLifecycle(ctx, cfg, f); !errors.Is(err, errInvalid) {
		t.Fatalf("accepted substituted suffix %v", err)
	}
	f.log[0].AttemptID = "running"
	// A restart can find an old published socket and a staging socket
	// that was bound under a restrictive umask before chmod.
	for path, mode := range map[string]os.FileMode{cfg.Socket: 0660, filepath.Join(filepath.Dir(cfg.Socket), ".n"): 0000} {
		stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		stale.SetUnlinkOnClose(false)
		stale.Close()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	f.end = nil
	meter, err := Open(privateDir(t), "node", cfg.BootID)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	posted := make(chan usage.Event, 10)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var batch []usage.Event
		if r.URL.Path != "/v1/collect" || json.NewDecoder(r.Body).Decode(&batch) != nil || len(batch) != 1 {
			t.Error("invalid collector request")
			w.WriteHeader(400)
			return
		}
		posted <- batch[0]
		w.WriteHeader(204)
	})
	ownerDone, meterDone := make(chan error, 1), make(chan error, 1)
	go func() { ownerDone <- source.runLifecycle(ctx, cfg, f) }()
	go func() { meterDone <- meter.Observe(ctx, sender, cfg.Socket, uid) }()
	var got []usage.Event
	for _, want := range f.log {
		select {
		case row := <-posted:
			if row.Sequence != want.Sequence || row.UnixMS != want.UnixMS || row.MonotonicMS != want.MonotonicMS || row.Kind != want.Kind || row.AttemptID != want.AttemptID {
				t.Fatal(row)
			}
			got = append(got, row)
		case err := <-ownerDone:
			t.Fatal(err)
		case err := <-meterDone:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	if err := <-ownerDone; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := <-meterDone; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	report, err := usage.Project(got, usage.Query{Environment: "test", TenantID: "owner", BuilderID: "builder", FromMS: f.log[0].UnixMS, ToMS: f.log[5].UnixMS + 1})
	if err != nil || report.BuilderMS != 1000 || report.SessionMS != 1000 || report.RunningMS != 2500 || report.AllocatedMS != 0 || report.Pending != 0 {
		t.Fatal(report, err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	source = nil

	// The sixth frame could only be sent after the first five receipts.
	// Shutdown can race the last receipt, so learn the durable boundary
	// through the first read on the next owner startup.
	var receipt, tail int64
	f.end = io.EOF
	f.read = func(seq int64) {
		if receipt == 0 {
			receipt = seq
			if _, err := os.Lstat(cfg.Socket); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("socket published before reconciliation", err)
			}
		}
		tail = seq
	}
	if err := RunLifecycle(t.Context(), other, f); !errors.Is(err, io.EOF) || receipt < 5 || receipt > 6 || tail != 7 {
		t.Fatal("failed to resume from the receipt through the log tail", receipt, tail, err)
	}
	// No meter was connected during this second restart. The receipt
	// boundary is unchanged. A rewrite there must prevent publication.
	f.log[receipt-1].AttemptID = "rewritten"
	receipt, tail = 0, 0
	if err := RunLifecycle(t.Context(), other, f); !errors.Is(err, errInvalid) || receipt < 5 || tail != receipt {
		t.Fatal("accepted a rewritten receipt", receipt, tail, err)
	}
}

func TestLiveLifecycleRejectsInvalidAuthority(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())
	if !ValidPeerUID(uid) {
		t.Skip("requires a dedicated eligible non-root UID for peer authentication")
	}
	f := ownerLog(t)
	cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID, JournalDir: privateDir(t), Socket: filepath.Join(privateDir(t), "socket"), MeterUID: uid}
	source, err := OpenSource(cfg.JournalDir, cfg.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	for name, mutate := range map[string]func(*lifecycleFixture){
		"different boot":      func(f *lifecycleFixture) { f.log[0].BootID = "previous" },
		"ordinal gap":         func(f *lifecycleFixture) { f.log[0].Sequence = 2 },
		"different worker":    func(f *lifecycleFixture) { f.placement.WorkerID = "other" },
		"wrong realm":         func(f *lifecycleFixture) { f.placement.Realm = "other" },
		"different workspace": func(f *lifecycleFixture) { f.log[0].WorkspaceID = "another" },
		"unknown phase":       func(f *lifecycleFixture) { f.placement.Phase = "reserved" },
		"stale epoch":         func(f *lifecycleFixture) { f.placement.Epoch++ },
		"unprovisioned":       func(f *lifecycleFixture) { f.placement.ConfirmedAt = time.Time{} },
		"after fence":         func(f *lifecycleFixture) { f.placement.FencedAt = f.placement.ConfirmedAt },
		"allocation":          func(f *lifecycleFixture) { f.log[0].Kind = usage.AllocationStart; f.log[0].WorkloadID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := ownerLog(t)
			mutate(bad)
			if err := source.runLifecycle(t.Context(), cfg, bad); !errors.Is(err, errInvalid) {
				t.Fatal(err)
			}
		})
	}
	// No invalid record should occupy the first sequence.
	if err := source.runLifecycle(t.Context(), cfg, f); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Socket, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := source.runLifecycle(t.Context(), cfg, f); err == nil || errors.Is(err, io.EOF) {
		t.Fatal("replaced regular file")
	}
	if content, _ := os.ReadFile(cfg.Socket); string(content) != "preserve" {
		t.Fatal("destroyed unrelated file")
	}
}

// A replacement must stay unready while its owner is reconciling, even
// when the previous meter left an empty directory on disk.
func TestLiveDelayedReconciliation(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())
	if !ValidPeerUID(uid) {
		t.Skip("requires an eligible non-root UID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	f := ownerLog(t)
	cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID, JournalDir: privateDir(t), Socket: filepath.Join(privateDir(t), "events.sock"), MeterUID: uid}
	status := privateDir(t)
	src, err := OpenSource(cfg.JournalDir, cfg.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	first, err := cfg.observation(ctx, f, 1)
	if err != nil || src.Retry(first) != nil {
		t.Fatal("seed pending evidence", err)
	}
	meter, err := Open(privateDir(t), "node", cfg.BootID)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	delivered := make(chan struct{}, 1)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case delivered <- struct{}{}:
		default:
		}
		w.WriteHeader(204)
	})
	meterDone := make(chan error, 1)
	go func() { meterDone <- meter.ObserveWithReadiness(ctx, sender, cfg.Socket, uid, status) }()
	waiting, release := make(chan struct{}), make(chan struct{})
	f.read = func(seq int64) {
		if seq == 1 {
			close(waiting)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	f.log[0].AttemptID = "replacement"
	ownerDone := make(chan error, 1)
	go func() { ownerDone <- src.runLifecycle(ctx, cfg, f) }()
	select {
	case <-waiting:
	case err := <-ownerDone:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if IntakeReady(status) {
		t.Fatal("pod became ready during reconciliation")
	}
	close(release)
	if err := <-ownerDone; !errors.Is(err, errInvalid) || IntakeReady(status) {
		t.Fatal("ready after failure", err)
	}
	f.log[0].AttemptID = "running"
	f.read = nil
	f.log = f.log[:1]
	f.end = nil
	ownerCtx, stopOwner := context.WithCancel(ctx)
	defer stopOwner()
	go func() { ownerDone <- src.runLifecycle(ownerCtx, cfg, f) }()
	select {
	case <-delivered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for !IntakeReady(status) {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	stopOwner()
	<-ownerDone
	for IntakeReady(status) {
		select {
		case <-ctx.Done():
			t.Fatal("ready after disconnection")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-meterDone
}

// Run twice in the same isolated Linux fixture with the two chart identities.
// The owner has no sender credentials. The meter cannot edit the socket directory.
func TestCollectionPair(t *testing.T) {
	t.Parallel()
	if os.Getenv("OPENSHELL_UID_FIXTURE") != "1" {
		t.Skip("requires the private dual-UID fixture")
	}
	if os.Getegid() != 65532 {
		t.Fatal("unexpected observer group")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const socket = "/tmp/observe/events.sock"
	const complete = "/tmp/delivered"
	const ready = "/run/meter-ready"
	switch os.Geteuid() {
	case 59244:
		if err := os.Mkdir(filepath.Dir(socket), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(socket), 0750); err != nil {
			t.Fatal(err)
		}
		f := ownerLog(t)
		f.end = nil
		cfg := LifecycleConfig{Enabled: true, WorkerID: "node", BootID: f.log[0].BootID, JournalDir: privateDir(t), Socket: socket, MeterUID: 65532}
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(complete); err == nil {
					cancel()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		// Couple real owner storage, kernel timestamps, the private socket,
		// and mTLS delivery. Reopen with a live session, then pause, resume
		// with a new attempt and close both activities.
		evidence := privateDir(t)
		writer, err := OpenOwner(ctx, cfg, evidence, f)
		if err != nil {
			t.Fatal(err)
		}
		confirm := func(o *Owner, a Confirmation) error {
			a.MonotonicMS, a.UnixMS = 0, 0
			row, err := o.Witness(a)
			if err != nil {
				return err
			}
			return o.Confirm(ctx, row)
		}
		for _, a := range f.log[:2] {
			if err := confirm(writer, a); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := RunOwner(ctx, cfg, evidence, f, func(live context.Context, o *Owner) error {
			// After replay starts, the same connection must acknowledge a fresh
			// keepalive before the owner can dispatch additional work.
			for !IntakeReady(ready) {
				select {
				case <-live.Done():
					return live.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
			if !ProbeMeter(live, ready) {
				return errors.New("meter did not confirm the current owner")
			}
			for _, a := range f.log[2:] {
				if err := confirm(o, a); err != nil {
					return err
				}
			}
			<-live.Done()
			return live.Err()
		}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case 65532:
		boot, err := bootID()
		if err != nil {
			t.Fatal(err)
		}
		meter, err := Open(privateDir(t), "node", boot)
		if err != nil {
			t.Fatal(err)
		}
		defer meter.Close()
		delivered := make(chan int64, 8)
		sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
			var rows []usage.Event
			if json.NewDecoder(r.Body).Decode(&rows) != nil || len(rows) != 1 || rows[0].BuilderID != "builder" {
				t.Error("unexpected confirmation")
				w.WriteHeader(400)
				return
			}
			delivered <- rows[0].Sequence
			w.WriteHeader(204)
		})
		done := make(chan error, 1)
		go func() { done <- meter.ObserveWithReadiness(ctx, sender, socket, 59244, ready) }()
		for seq := 1; seq <= 6; seq++ {
			select {
			case got := <-delivered:
				if got != int64(seq) {
					t.Fatal(got)
				}
			case err := <-done:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		st, err := os.Stat(socket)
		if err != nil || st.Mode().Perm() != 0660 || !IntakeReady(ready) {
			t.Fatal("private intake not ready", err)
		}
		if err = os.WriteFile("/tmp/observe/bypass", nil, 0600); !errors.Is(err, os.ErrPermission) {
			t.Fatal("meter can write owner directory", err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || IntakeReady(ready) {
			t.Fatal("failed to withdraw readiness", err)
		}
		if err = os.WriteFile(complete, nil, 0600); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unexpected UID")
	}
}

// Let the reader, not the watcher, initiate shutdown. A failed checkpoint
// wakes the tail immediately and may win the race to cancel the dispatcher.
func TestLiveLifecycleWatcherCause(t *testing.T) {
	t.Parallel()
	for _, shutdown := range []error{nil, context.Canceled, errors.New("controller ownership lost")} {
		f, cfg, start, _ := ownerEdges(t)
		cfg.JournalDir = privateDir(t)
		cfg.Socket = filepath.Join(privateDir(t), "socket")
		cfg.MeterUID = 65532
		if os.Geteuid() == 65532 {
			cfg.MeterUID = 59244
		}
		evidence := privateDir(t)
		limit, end := context.WithTimeout(t.Context(), 5*time.Second)
		ctx, stop := context.WithCancelCause(limit)
		want := shutdown
		if want == nil {
			want = errStorage
		}
		var observed error
		err := RunOwner(ctx, cfg, evidence, f, func(live context.Context, o *Owner) error {
			if shutdown != nil {
				stop(shutdown)
			} else {
				event, err := o.Witness(start)
				if err != nil {
					return err
				}
				if err := os.Mkdir(filepath.Join(evidence, ledgerScratch), 0700); err != nil {
					return err
				}
				if err := o.Confirm(live, event); !errors.Is(err, errStorage) {
					return errors.New("checkpoint failure not observed")
				}
			}
			<-live.Done()
			observed = context.Cause(live)
			return observed
		})
		stop(nil)
		end()
		if !errors.Is(err, want) || !errors.Is(observed, want) {
			t.Fatalf("shutdown=%v: watcher saw %v, owner returned %v, want %v", shutdown, observed, err, want)
		}
	}
}
