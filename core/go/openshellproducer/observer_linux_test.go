package openshellproducer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func sourceSocket(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	path := filepath.Join(privateDir(t), "observations")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	return listener, path
}

func TestLiveReplay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	uid := uint32(os.Geteuid())
	sourceDir, queue := privateDir(t), privateDir(t)
	source, err := OpenSource(sourceDir, "node")
	if err != nil {
		t.Fatal(err)
	}
	fact := Transition{TenantID: "owner", BuilderID: "builder", PlacementID: "lease", Epoch: 2, WorkloadID: "workload", SessionID: "session", AttemptID: "attempt", Kind: usage.SessionStart}
	first, err := source.Record(fact)
	if err != nil || first.Sequence != 1 || first.BootID == "" || first.WorkerID != "node" || first.UnixMS <= 0 {
		t.Fatal(first, err)
	}
	listener, path := sourceSocket(t)
	done := make(chan error, 1)
	deliver := func(src *Source) {
		go func() {
			conn, err := listener.AcceptUnix()
			if err == nil {
				defer conn.Close()
				err = src.Deliver(ctx, conn, uid)
			}
			done <- err
		}()
	}
	// Crash after the meter durably accepts, but before a source acknowledgment.
	deliver(source)
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	// The isolated coverage collector runs as nobody. Its kernel peer
	// identity is ambiguous and must never be authorized, even if pinned.
	if !ValidPeerUID(uid) {
		defer source.Close()
		defer conn.Close()
		if err := <-done; err != errInvalid {
			t.Fatalf("reserved peer accepted by source: %v", err)
		}
		return
	}
	var batch []usage.Event
	if err := json.NewDecoder(conn).Decode(&batch); err != nil || len(batch) != 1 || batch[0] != first {
		t.Fatal(err, batch)
	}
	meter, err := Open(queue, "node", first.BootID)
	if err != nil {
		t.Fatal(err)
	}
	if err := meter.Append(batch); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := <-done; err == nil {
		t.Fatal("lost reply accepted")
	}
	meter.Close()
	source.Close()
	source, err = OpenSource(sourceDir, "node")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	conflict := first
	conflict.TenantID = "unrelated"
	conflict.UnixMS -= 5000
	if source.Retry(conflict) != errInvalid || source.Retry(first) != nil {
		t.Fatal("lost the original retry identity")
	}
	fact.Kind = usage.SessionStop
	second, err := source.Record(fact)
	if err != nil || second.Sequence != 2 || second.UnixMS-first.UnixMS != second.MonotonicMS-first.MonotonicMS {
		t.Fatal(second, err)
	}
	meter, err = Open(queue, "node", first.BootID)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	posted := make(chan usage.Event, 4)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var events []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&events); err != nil || len(events) != 1 {
			t.Error("body")
			w.WriteHeader(400)
			return
		}
		posted <- events[0]
		w.WriteHeader(204)
	})
	deliver(source)
	observed := make(chan error, 1)
	go func() { observed <- meter.Observe(ctx, sender, path, uid) }()
	for _, want := range []usage.Event{first, second} {
		select {
		case got := <-posted:
			if got != want {
				t.Fatal(got, want)
			}
		case err := <-observed:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	<-observed
	<-done
}

func TestLiveRejectsFalseEvidence(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())
	source, err := OpenSource(privateDir(t), "node")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	tr := Transition{TenantID: "owner", BuilderID: "builder", PlacementID: "lease", Epoch: 1, AttemptID: "a", Kind: usage.AllocationStart}
	if _, err = source.Record(tr); err == nil {
		t.Fatal("accepted an allocation")
	}
	tr.WorkloadID, tr.Kind = "x", usage.WorkloadStart
	e, err := source.Record(tr)
	if err != nil || e.Sequence != 1 {
		t.Fatal(e, err)
	}
	ln, path := sourceSocket(t)
	peerConn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()
	client, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := source.Deliver(t.Context(), client, uid+1); err != errInvalid {
		t.Fatal("unexpected peer authorization", err)
	}
	if !ValidPeerUID(uid) {
		meter, err := Open(privateDir(t), "node", e.BootID)
		if err != nil {
			t.Fatal(err)
		}
		defer meter.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := meter.receive(ctx, path, uid, make(chan struct{}, 1), linuxClock, ""); err != errInvalid || len(meter.pending) != 0 {
			t.Fatalf("reserved peer accepted by meter: %v", err)
		}
		return
	}
	t.Run("worker identity", func(t *testing.T) {
		meter, err := Open(privateDir(t), "node", e.BootID)
		if err != nil {
			t.Fatal(err)
		}
		defer meter.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := meter.Observe(ctx, &Sender{worker: "node"}, filepath.Join(t.TempDir(), "missing"), 59243); err != errInvalid {
			t.Fatal("did not reject gateway identity", err)
		}
	})
	for _, kind := range []string{"uid", "path", "boot", "drift", "allocation", "worker", "malformed", "environment", "gap", "future", "unstable", "valid"} {
		t.Run(kind, func(t *testing.T) {
			row := e
			expected := uid
			clock := linuxClock
			reject := errInvalid
			ln, path := sourceSocket(t)
			switch kind {
			case "unstable":
				clock = func() (clockReading, error) { return clockReading{1, row.MonotonicMS, 100}, nil }
				reject = ErrClockUnstable
			case "uid":
				expected++
			case "path":
				if err := os.Chmod(filepath.Dir(path), 0777); err != nil {
					t.Fatal(err)
				}
			case "boot":
				row.BootID = "cf259ecb-ffad-4339-ad9f-1f22b7a8f9b7"
				row.UnixMS -= int64(time.Hour / time.Millisecond)
			case "drift":
				reject = ErrClockOffset
				row.UnixMS -= 5000
			case "allocation":
				row.WorkloadID = ""
				row.Kind = usage.AllocationStart
			case "worker":
				row.WorkerID = "east"
				row.UnixMS -= 5000
			case "malformed":
				row.TenantID = ""
				row.UnixMS -= 5000
			case "environment":
				row.Environment = "other"
				row.UnixMS -= 5000
			case "gap":
				row.Sequence++
				row.UnixMS -= 5000
			case "future":
				row.UnixMS += 10000
				row.MonotonicMS += 10000
			}
			meter, err := Open(privateDir(t), "node", e.BootID)
			if err != nil {
				t.Fatal(err)
			}
			defer meter.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- meter.receive(ctx, path, expected, make(chan struct{}, 1), clock, "") }()
			if kind == "path" || kind == "uid" {
				if err := <-done; err != errInvalid {
					t.Fatal("unsafe endpoint", err)
				}
				return
			}
			if err := ln.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			c, err := ln.AcceptUnix()
			if err != nil {
				t.Fatal("accept observation", err)
			}
			defer c.Close()
			if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(c).Encode([]usage.Event{row}); err != nil {
				t.Fatal("send observation", err)
			}
			var ack [sha256.Size]byte
			n, err := io.ReadFull(c, ack[:])
			if kind == "valid" {
				body, _ := json.Marshal([]usage.Event{row})
				if err != nil || ack != sha256.Sum256(body) {
					t.Fatal("wrong receipt", err)
				}
				if err := c.CloseWrite(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != io.EOF {
					t.Fatal("expected clean shutdown", err)
				}
			} else {
				if n != 0 || err != io.EOF {
					t.Fatal("expected rejection without receipt", n, err)
				}
				if err := <-done; err != reject {
					t.Fatal("unexpected rejection", err)
				}
			}
			if kind == "valid" && len(meter.pending) != 1 || kind != "valid" && len(meter.pending) != 0 {
				t.Fatalf("unexpected queue length %d", len(meter.pending))
			}
		})
	}
}

func TestLiveClockRecovery(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	source, err := OpenSource(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	fact := Transition{TenantID: "tenant", BuilderID: "builder", PlacementID: "lease", Epoch: 1, WorkloadID: "job", AttemptID: "first", Kind: usage.WorkloadStart}
	// First measurement was descheduled and the second went backwards.
	// Preserve the first boot timestamp and take the UTC offset from the third.
	samples := []clockReading{{1000, 100, 1075}, {1080, 180, 1079}, {1100, 200, 1100}}
	source.clock = func() (clockReading, error) {
		if len(samples) == 0 {
			t.Fatal("unexpected additional sample")
		}
		read := samples[0]
		samples = samples[1:]
		return read, nil
	}
	start, err := source.Record(fact)
	if err != nil || start.Sequence != 1 || start.UnixMS != 1000 || start.MonotonicMS != 100 {
		t.Fatal(start, err)
	}
	calls := 0
	source.clock = func() (clockReading, error) { calls++; return clockReading{1200, 300, 1300}, nil }
	fact.Kind = usage.WorkloadStop
	stop, err := source.Record(fact)
	if err != ErrClockUnstable || calls != 3 || stop.Sequence != 2 || stop.MonotonicMS != 300 {
		t.Fatal(stop, calls, err)
	}
	if err := source.Retry(stop); err != ErrClockUnstable {
		t.Fatal(err)
	}
	source.clock = func() (clockReading, error) { return clockReading{1800, 900, 1800}, nil }
	if err := source.Retry(stop); err != nil {
		t.Fatal(err)
	}
	if source.journal.tail().Elapsed != 300 || source.journal.tail().Last != 2 {
		t.Fatal("restamped observation")
	}
}

func TestLiveClockNoInitialAnchor(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	src, err := OpenSource(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	src.clock = func() (clockReading, error) { return clockReading{1000, 100, 900}, nil }
	first, err := src.Record(Transition{TenantID: "a", BuilderID: "b", PlacementID: "p", Epoch: 1, WorkloadID: "w", AttemptID: "x", Kind: usage.WorkloadStart})
	src.Close()
	if err != ErrClockUnstable || first.Sequence != 1 || first.MonotonicMS != 100 || first.UnixMS != 0 {
		t.Fatal(first, err)
	}
	src, err = OpenSource(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	src.clock = func() (clockReading, error) { return clockReading{1100, 200, 1190}, nil }
	for _, malformed := range []func(*usage.Event){
		func(e *usage.Event) { e.WorkerID = "other" }, func(e *usage.Event) { e.Sequence++ }, func(e *usage.Event) { e.Epoch = 0 }, func(e *usage.Event) { e.MonotonicMS = 9999 },
	} {
		bad := first
		malformed(&bad)
		if err := src.Retry(bad); err != errInvalid {
			t.Fatal("invalid provisional retry", err)
		}
	}
	if err := src.Retry(first); err != ErrClockUnstable {
		t.Fatal(err)
	}
	src.clock = func() (clockReading, error) { return clockReading{1250, 350, 1250}, nil }
	changed := first
	changed.AttemptID = "different"
	if row, err := src.Record(Transition{TenantID: "a", BuilderID: "b", PlacementID: "p", Epoch: 1, WorkloadID: "w", AttemptID: "different", Kind: usage.WorkloadStart}); err != ErrRetryRequired || row.Sequence != 0 {
		t.Fatal("reopened retry lost its reservation", row, err)
	}
	if err := src.Retry(changed); err != errInvalid {
		t.Fatal("replaced provisional first retry", err)
	}
	if err := src.Retry(first); err != nil {
		t.Fatal(err)
	}
	src.clock = func() (clockReading, error) { return clockReading{1300, 401, 1300}, nil }
	if err := src.Retry(first); err != nil {
		t.Fatal(err)
	}
	if tail := src.journal.tail(); tail.Elapsed != 100 || tail.Anchor != 900 || tail.Last != 1 {
		t.Fatal("lost boot anchor across retry")
	}
}

// A rejected stream head cannot cancel an earlier durable collector batch.
func TestLiveDrainAfterRefusal(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())
	if !ValidPeerUID(uid) {
		t.Skip("requires an authorized source UID")
	}
	for _, kind := range []string{"clock", "protocol", "outage", "stalled"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			source, err := OpenSource(privateDir(t), "node")
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			// Record both transitions before a positive five-second wall step.
			if kind == "clock" {
				source.clock = func() (clockReading, error) {
					v, err := linuxClock()
					v.before -= 5000
					v.after -= 5000
					return v, err
				}
			}
			fact := Transition{TenantID: "a", BuilderID: "b", PlacementID: "p", Epoch: 1, WorkloadID: "w", AttemptID: "x", Kind: usage.WorkloadStart}
			first, err := source.Record(fact)
			if err != nil {
				t.Fatal(err)
			}
			fact.Kind = usage.WorkloadStop
			second, err := source.Record(fact)
			if err != nil {
				t.Fatal(err)
			}
			if kind != "clock" {
				second.WorkerID = "wrong"
			}
			meter, err := Open(privateDir(t), "node", first.BootID)
			if err != nil {
				t.Fatal(err)
			}
			defer meter.Close()
			if err := meter.Append([]usage.Event{first}); err != nil {
				t.Fatal(err)
			}
			committed := meter.advanced
			var attempts atomic.Int32
			sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
				var batch []usage.Event
				if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch) != 1 || batch[0] != first {
					t.Error("unexpected delivery", batch, err)
				}
				if kind == "stalled" {
					attempts.Add(1)
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
					}
					return
				}
				if attempts.Add(1) == 1 || kind == "outage" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			ln, path := sourceSocket(t)
			done := make(chan error, 1)
			go func() { done <- meter.Observe(ctx, sender, path, uid) }()
			if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			peer, err := ln.AcceptUnix()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			if err := peer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(peer).Encode([]usage.Event{second}); err != nil {
				t.Fatal(err)
			}
			var one [1]byte
			if n, err := peer.Read(one[:]); n != 0 || err != io.EOF {
				t.Fatal("unexpected source receipt", n, err)
			}
			if kind == "clock" {
				// A transient quarantine must leave intake alive for a fresh connection.
				select {
				case err := <-done:
					t.Fatal("clock shift stopped accepted evidence drain", err)
				case <-committed:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				reconnected, err := ln.AcceptUnix()
				if err != nil {
					select {
					case err := <-done:
						t.Fatal("clock shift stopped accepted evidence drain", err)
					default:
						t.Fatal(err)
					}
				}
				reconnected.Close()
				cancel()
				if err := <-done; err != context.Canceled {
					t.Fatal("clock shift stopped accepted evidence drain", err)
				}
			} else if err := <-done; err != errInvalid {
				t.Fatal("lost terminal error", err)
			}
			if kind == "outage" || kind == "stalled" {
				if ctx.Err() != nil || attempts.Load() < 1 || kind == "outage" && attempts.Load() < 2 {
					t.Fatal("unbounded or missing final drain", ctx.Err(), attempts.Load())
				}
				if meter.ack.Last != 0 || len(meter.pending) != 1 {
					t.Fatal("lost unacknowledged batch")
				}
				return
			}
			if meter.ack.Last != 1 || len(meter.pending) != 0 {
				t.Fatal("accepted evidence was not drained")
			}
		})
	}
}

func TestLiveClockFailureReservesSequence(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"unstable", "offset"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			src, err := OpenSource(privateDir(t), "node")
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			fact := Transition{TenantID: "a", BuilderID: "b", PlacementID: "p", Epoch: 1, WorkloadID: "job", AttemptID: "x", Kind: usage.WorkloadStart}
			src.clock = func() (clockReading, error) { return clockReading{1000, 100, 1000}, nil }
			first, err := src.Record(fact)
			if err != nil {
				t.Fatal(err)
			}
			fact.Kind = usage.WorkloadStop
			next := fact
			next.Kind = usage.WorkloadStart
			next.AttemptID = "y"
			measuring, release := make(chan struct{}), make(chan struct{})
			calls := 0
			src.clock = func() (clockReading, error) {
				calls++
				if calls == 1 {
					close(measuring)
					<-release
				}
				if kind == "offset" && calls == 1 {
					return clockReading{6100, 200, 6100}, nil
				}
				if kind == "unstable" && calls <= 3 {
					return clockReading{1100, 200, 1200}, nil
				}
				return clockReading{1200, 300, 1200}, nil
			}
			type result struct {
				event usage.Event
				err   error
			}
			record := func(f Transition, done chan<- result) {
				e, err := src.Record(f)
				done <- result{e, err}
			}
			assigned, competing := make(chan result, 1), make(chan result, 1)
			go record(fact, assigned)
			<-measuring
			started := make(chan struct{})
			go func() { close(started); record(next, competing) }()
			<-started
			close(release)
			held, later := <-assigned, <-competing
			expected := ErrClockUnstable
			if kind == "offset" {
				expected = ErrClockOffset
			}
			if held.err != expected || held.event.Sequence != 2 || held.event.MonotonicMS != 200 {
				t.Fatal(held)
			}
			if later.err != ErrRetryRequired || later.event.Sequence != 0 {
				t.Fatal("waiting record stole unresolved sequence", later)
			}
			if err := src.Retry(first); err != nil {
				t.Fatal("lost earlier replay", err)
			}
			changed := held.event
			changed.AttemptID = "other"
			if err := src.Retry(changed); err == nil {
				t.Fatal("replaced reservation with conflicting retry")
			}
			if _, err := src.Record(next); err != ErrRetryRequired {
				t.Fatal("reservation lost before exact retry")
			}
			if err := src.Retry(held.event); err != nil {
				t.Fatal(err)
			}
			resumed, err := src.Record(next)
			if err != nil || resumed.Sequence != 3 {
				t.Fatal(resumed, err)
			}
		})
	}
}

func TestLiveReopenedRetryReservesOnFullJournal(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	src, err := OpenSource(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	fact := Transition{TenantID: "owner", BuilderID: "builder", PlacementID: "lease", Epoch: 2, WorkloadID: "job", Kind: usage.WorkloadStart}
	var first usage.Event
	for i := range maxBatches {
		fact.AttemptID = strconv.Itoa(i)
		row, err := src.Record(fact)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = row
		}
	}
	fact.Kind = usage.WorkloadStop
	retained, err := src.Record(fact)
	src.Close()
	if !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	src, err = OpenSource(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.Retry(retained); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	// Even after delivery frees one slot, it belongs to the unresolved stop.
	sender := deliverySender(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if n, err := src.journal.Forward(t.Context(), sender, []usage.Event{first}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	fact.AttemptID = "other"
	if row, err := src.Record(fact); err != ErrRetryRequired || row.Sequence != 0 {
		t.Fatal("stole recovered slot", row, err)
	}
	if err := src.Retry(retained); err != nil {
		t.Fatal(err)
	}
}

func TestLiveObserverSocketPath(t *testing.T) {
	t.Parallel()
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	meter, err := Open(privateDir(t), "node", boot)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	// Configuration checks precede acquiring the journal or starting delivery.
	// A canceled caller distinguishes invalid paths without sleeping or dialing.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	uid := uint32(59244)
	if !ValidPeerUID(uid) {
		uid++
	}
	sender := &Sender{worker: "node"}
	longest := "/" + strings.Repeat("é", 53)
	for _, path := range []string{"/run/observer\x00.sock", longest + "x", "/" + strings.Repeat("a", 107), "", "/", "/run/", "/run/.", "/run/..", "/run/../sock", "//run/socket", "@abstract", "relative"} {
		if err := meter.Observe(ctx, sender, path, uid); err != errInvalid {
			t.Fatalf("invalid socket reached delivery for %q: %v", path, err)
		}
	}
	if err := meter.Observe(ctx, sender, longest, uid); err != context.Canceled {
		t.Fatal("rejected representable 107-byte path", err)
	}
}

// The source may have discarded its copy once the meter accepted the
// observation. Exercise the CLI's empty-input batch path after a reboot.
func TestLivePreviousBootBatchDrain(t *testing.T) {
	t.Parallel()
	current, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	previous := "0" + current[1:]
	if previous == current {
		previous = "1" + current[1:]
	}
	event := observation(1)
	event.BootID = previous
	event.Kind, event.WorkloadID, event.SessionID = usage.SessionStop, "workload", "session"
	dir := privateDir(t)
	meter, err := Open(dir, event.WorkerID, previous)
	if err != nil {
		t.Fatal(err)
	}
	// Append is the durability boundary immediately before the source receipt.
	if err := meter.Append([]usage.Event{event}); err != nil {
		t.Fatal(err)
	}
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	if wrong, err := Open(dir, event.WorkerID, current); err == nil {
		wrong.Close()
		t.Fatal("new boot took over previous queue")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var posts atomic.Int32
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var got []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != 1 || got[0] != event {
			t.Error("changed previous boot evidence", got, err)
		}
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// First drain is unconfirmed. Reopen with the original binding, deliver
	// exactly the same payload, then prove the checkpoint survived another exit.
	for attempt, want := range []int{0, 1, 0} {
		j, err := Open(dir, event.WorkerID, previous)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 0 {
			uid := uint32(59244)
			if !ValidPeerUID(uid) {
				uid++
			}
			if err := j.Observe(ctx, sender, "/run/observer/events.sock", uid); err != errInvalid || posts.Load() != 0 {
				t.Fatal("old boot permitted live intake or delivery", err)
			}
		}
		n, err := j.Forward(ctx, sender, nil)
		if closeErr := j.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if n != want || (err != nil) != (attempt == 0) {
			t.Fatal("empty-input drain", attempt, n, err)
		}
	}
	if posts.Load() != 2 {
		t.Fatal("unexpected replay count", posts.Load())
	}
}
