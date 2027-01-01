//go:build darwin || linux

package openshellproducer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func deliverySender(t *testing.T, h http.HandlerFunc) *Sender {
	t.Helper()
	ca, server, cert, pin := testCredentials(t)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{server}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	sender, err := NewSender("node", ca, cert, pin)
	if err != nil {
		t.Fatal(err)
	}
	testDial(sender, srv.Listener.Addr().String())
	t.Cleanup(sender.Close)
	return sender
}

func TestFlushWhileAppendingAndClosing(t *testing.T) {
	t.Parallel()
	hold := make(chan struct{})
	entered := make(chan struct{})
	seen := make(chan int64, 4)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var rows []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil || len(rows) != 1 {
			t.Error("invalid request")
			return
		}
		seen <- rows[0].Sequence
		select {
		case <-entered:
		default:
			close(entered)
			<-hold
		}
		w.WriteHeader(204)
	})
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	}()
	if err := j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal(err)
	}
	active := make(chan error, 1)
	go func() { _, err := j.Flush(t.Context(), sender); active <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never arrived")
	}
	waiting := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	go func() { _, err := j.Flush(ctx, sender); waiting <- err }()
	select {
	case err := <-waiting:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting caller: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting flush ignored deadline")
	}
	appended := make(chan error, 1)
	go func() {
		if err := j.Append([]usage.Event{observation(2)}); err != nil {
			appended <- err
			return
		}
		appended <- j.Close()
	}()
	select {
	case err := <-appended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delivery blocked durable append or close")
	}
	next, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	close(hold)
	if err := <-active; err == nil {
		t.Fatal("closed handle committed a stale acknowledgment")
	}
	if n, err := next.Flush(t.Context(), sender); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if len(seen) != 3 || <-seen != 1 || <-seen != 1 || <-seen != 2 {
		t.Fatal("replay lost order")
	}
}

func TestHandshakeStallDoesNotConsumeOnlyConnection(t *testing.T) {
	t.Parallel()
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	if limit := sender.transport.TLSHandshakeTimeout; limit <= 0 || limit > 5*time.Second {
		t.Fatal("a stalled handshake can hold the connection for", limit)
	}
	sender.transport.TLSHandshakeTimeout = 500 * time.Millisecond
	healthy := sender.transport.DialContext
	client, blackhole := net.Pipe()
	defer blackhole.Close()
	var dials atomic.Int32
	sender.transport.DialContext = func(ctx context.Context, network, dst string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return client, nil
		}
		return healthy(ctx, network, dst)
	}
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal(err)
	}
	attempt, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if n, err := j.Flush(attempt, sender); !errors.Is(err, context.DeadlineExceeded) || n != 0 {
		t.Fatal(n, err)
	}
	retry, stop := context.WithTimeout(t.Context(), 7*time.Second)
	defer stop()
	if n, err := j.Flush(retry, sender); err != nil || n != 1 || dials.Load() != 2 {
		t.Fatal("stalled handshake wedged retry", n, err)
	}
}

func TestForwardRecoversSpaceWithoutLosingNewBatch(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var rows []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil || len(rows) != 1 {
			t.Error("invalid request")
			return
		}
		n := attempts.Add(1)
		want := n
		if n > 2 {
			want--
		}
		if rows[0].Sequence != want {
			t.Errorf("got %d want %d", rows[0].Sequence, want)
		}
		if n == 2 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 128; i++ {
		if err := j.Append([]usage.Event{observation(i)}); err != nil {
			t.Fatal(err)
		}
	}
	next := []usage.Event{observation(129)}
	if n, err := j.Forward(t.Context(), sender, next); n != 1 || err == nil {
		t.Fatal("expected partial drain", n, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}

	// Sequence 129 must already be durable despite the interrupted second POST.
	if err := j.Append([]usage.Event{observation(130)}); !errors.Is(err, ErrFull) {
		t.Fatal("new batch was lost", err)
	}
	if n, err := j.Forward(t.Context(), sender, next); n != 128 || err != nil || attempts.Load() != 130 {
		t.Fatal(n, err, attempts.Load())
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Append([]usage.Event{observation(1)}); !errors.Is(err, ErrRetryExpired) {
		t.Fatal("missing history boundary", err)
	}
	if err := reopened.Append([]usage.Event{observation(2)}); err != nil {
		t.Fatal("lost oldest retained batch", err)
	}
}

func TestForwardStopsAtRequestedCheckpoint(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var rows []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil || len(rows) != 1 {
			t.Error("invalid request")
			return
		}
		n := attempts.Add(1)
		if rows[0].Sequence != min(n, 3) {
			t.Errorf("attempt %d sent sequence %d", n, rows[0].Sequence)
		}
		if n == 3 || n == 4 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	dir := privateDir(t)
	open := func() *Journal {
		t.Helper()
		j, err := Open(dir, "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	j := open()
	defer func() { j.Close() }()
	first, second, third := []usage.Event{observation(1)}, []usage.Event{observation(2)}, []usage.Event{observation(3)}
	for _, batch := range [][]usage.Event{first, second, third} {
		if err := j.Append(batch); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if n, err := j.Forward(ctx, sender, first); err != nil || n != 1 || attempts.Load() != 1 {
		t.Fatal("retry advanced past requested batch", n, err, attempts.Load())
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j = open()
	if n, err := j.Forward(ctx, sender, first); err != nil || n != 0 || attempts.Load() != 1 {
		t.Fatal("lost reply could not be retried", n, err, attempts.Load())
	}
	if n, err := j.Forward(ctx, sender, nil); err == nil || n != 1 || attempts.Load() != 3 {
		t.Fatal("expected partial drain", n, err, attempts.Load())
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j = open()
	if n, err := j.Forward(ctx, sender, second); err != nil || n != 0 || attempts.Load() != 3 {
		t.Fatal("lost checkpoint after partial drain", n, err, attempts.Load())
	}
	if n, err := j.Forward(ctx, sender, third); err == nil || n != 0 || attempts.Load() != 4 {
		t.Fatal("mistook offline append for acknowledgment", n, err, attempts.Load())
	}
	if n, err := j.Forward(ctx, sender, third); err != nil || n != 1 || attempts.Load() != 5 {
		t.Fatal("failed to retry undelivered batch", n, err, attempts.Load())
	}
}

// The delivery select evaluates Done even if its slot is occupied.
type waitingContext struct {
	context.Context
	beforeWait func()
}

func (c waitingContext) Done() <-chan struct{} {
	c.beforeWait()
	return c.Context.Done()
}

func TestForwardFullJournalConcurrentRecovery(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > maxBatches+1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for seq := int64(1); seq <= maxBatches; seq++ {
		if err := j.Append([]usage.Event{observation(seq)}); err != nil {
			t.Fatal(err)
		}
	}
	next := []usage.Event{observation(maxBatches + 1)}
	later := []usage.Event{observation(maxBatches + 2)}
	// Between observing a full queue and acquiring delivery, another caller
	// delivers the same input and queues a batch the server will reject.
	ctx := waitingContext{t.Context(), sync.OnceFunc(func() {
		if n, err := j.Forward(t.Context(), sender, next); n != maxBatches+1 || err != nil {
			t.Fatal(n, err)
		}
		if err := j.Append(later); err != nil {
			t.Fatal(err)
		}
	})}
	if n, err := j.Forward(ctx, sender, next); err != nil || n != 0 || requests.Load() != maxBatches+1 {
		t.Fatal("recovery delivered beyond requested input", n, err, requests.Load())
	}
	if n, err := j.Flush(t.Context(), sender); err == nil || n != 0 || requests.Load() != maxBatches+2 {
		t.Fatal("later rejection lost", n, err, requests.Load())
	}
}

func TestFlushSnapshotPrecedesDeliveryWait(t *testing.T) {
	t.Parallel()
	hold := make(chan struct{})
	started := make(chan struct{})
	var requests atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-hold
		}
		w.WriteHeader(http.StatusNoContent)
	})
	defer func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	}()
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := j.Forward(ctx, sender, []usage.Event{observation(1)}); first <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no active delivery")
	}
	if err := j.Append([]usage.Event{observation(2)}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	waiting := waitingContext{ctx, sync.OnceFunc(func() { close(entered) })}
	count := make(chan int, 1)
	go func() {
		n, err := j.Flush(waiting, sender)
		if err != nil {
			t.Error(err)
		}
		count <- n
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("no waiting flush")
	}
	if err := j.Append([]usage.Event{observation(3)}); err != nil {
		t.Fatal(err)
	}
	close(hold)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if n := <-count; n != 1 || requests.Load() != 2 {
		t.Fatal("waiting flush included a concurrent append", n, requests.Load())
	}
	if n, err := j.Flush(ctx, sender); n != 1 || err != nil || requests.Load() != 3 {
		t.Fatal("next flush lost concurrent append", n, err)
	}
}

func TestForwardTimeoutRetryAfterLaterDrain(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	first := []usage.Event{observation(1), observation(2)}
	second := []usage.Event{observation(3)}
	j.delivery <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if n, err := j.Forward(ctx, sender, first); !errors.Is(err, context.DeadlineExceeded) || n != 0 {
		t.Fatal(n, err)
	}
	<-j.delivery
	if n, err := j.Forward(t.Context(), sender, second); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if n, err := j.Forward(t.Context(), sender, first); n != 0 || err != nil || requests.Load() != 2 {
		t.Fatal("retry lost its durable acknowledgment", n, err, requests.Load())
	}
	if err := j.Append(first[:1]); !errors.Is(err, errInvalid) {
		t.Fatal("accepted changed boundary", err)
	}
	first[0].AttemptID = "changed"
	if err := j.Append(first); !errors.Is(err, errInvalid) {
		t.Fatal("accepted changed observations", err)
	}
}

func TestRestrictiveJournalUmask(t *testing.T) {
	dir := privateDir(t)
	defer syscall.Umask(syscall.Umask(0777))
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyMigrationFailureStopsDelivery(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	batch := []usage.Event{observation(1)}
	if err := j.Append(batch); err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(j.ack.cursor)
	if err := j.save(checkpoint, legacy); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	j.persist = func(name string, body []byte) error {
		if name != checkpoint {
			t.Fatal(name)
		}
		if err := j.root.WriteFile(staging, body[:8], 0600); err != nil {
			t.Fatal(err)
		}
		return syscall.EIO
	}
	if err := j.Append(batch); !errors.Is(err, errStorage) {
		t.Fatal(err)
	}
	j.persist = j.writeAtomic
	var posts atomic.Int32
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { posts.Add(1); w.WriteHeader(204) })
	if n, err := j.Flush(t.Context(), sender); n != 0 || !errors.Is(err, errStorage) || posts.Load() != 0 {
		t.Fatal(n, err, posts.Load())
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if n, err := fresh.Flush(t.Context(), sender); n != 1 || err != nil || posts.Load() != 1 {
		t.Fatal(n, err, posts.Load())
	}
}

func TestSingleAckCheckpointMigration(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	latest := []usage.Event{observation(2)}
	body, err := json.Marshal(latest)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := j.describe(latest, body)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.save(checkpoint, raw); err != nil {
		t.Fatal(err)
	}
	pending := []usage.Event{observation(3)}
	queued, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	next, err := j.describe(pending, queued)
	if err != nil || j.save(next.file(), queued) != nil {
		t.Fatal("stage legacy pending batch", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	// No free blocks or inodes during recovery. An acknowledged retry
	// must remain available without writing a migrated checkpoint.
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lock, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	probe := &Journal{root: root, lock: lock, ack: j.ack, persist: func(string, []byte) error { return syscall.ENOSPC }}
	if err := probe.recover(lock.Sync); err != nil || probe.ack.Last != legacy.Last {
		t.Fatal("legacy recovery requires allocation", err)
	}
	if len(probe.pending) != 1 || probe.appendLocked(latest) != nil || probe.appendLocked(pending) == nil || probe.failed {
		t.Fatal("must retain acknowledged retries and refuse uncommitted legacy tail under disk pressure")
	}
	probe.mu, probe.delivery, probe.advanced = make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	var posts atomic.Int32
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { posts.Add(1); w.WriteHeader(204) })
	if n, err := probe.Flush(t.Context(), sender); n != 0 || !errors.Is(err, ErrFull) || posts.Load() != 0 || probe.failed {
		t.Fatal("legacy delivery without checkpoint capacity", n, err, posts.Load())
	}
	probe.persist = probe.writeAtomic
	if err := probe.appendLocked(pending); err != nil {
		t.Fatal(err)
	}
	stored, err := probe.load(checkpoint)
	var migrated acknowledgment
	if err != nil || json.Unmarshal(stored, &migrated) != nil || migrated.Tail == nil || *migrated.Tail != next {
		t.Fatal("legacy retry did not pin tail", err)
	}
	for i := range 2 {
		reopened, err := Open(dir, "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		if err := reopened.Append([]usage.Event{observation(1)}); !errors.Is(err, ErrRetryExpired) {
			t.Fatal("assumed unknown delivery", err)
		}
		if err := reopened.Append(latest); err != nil {
			t.Fatal("lost legacy acknowledgment", err)
		}
		if i == 0 {
			if n, err := reopened.Forward(t.Context(), sender, []usage.Event{observation(3)}); err != nil || n != 1 || posts.Load() != 1 {
				t.Fatal("checkpoint upgrade", n, err)
			}
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Return a complete HTTP response in the same turn as cancellation. The
// real transport can select either result when the read loop wins the race.
type cancelResponse struct {
	cancel context.CancelFunc
	status int
}

func (r cancelResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Body.Close()
	r.cancel()
	return &http.Response{StatusCode: r.status, Body: http.NoBody, Request: req}, nil
}

func TestResponseRacingCancellation(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusOK, http.StatusNoContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr := &http.Transport{}
			tr.RegisterProtocol("https", cancelResponse{cancel, status})
			sender := &Sender{transport: tr, worker: "node"}
			defer sender.Close()
			j, err := Open(privateDir(t), "node", "boot")
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			n, err := j.Forward(ctx, sender, []usage.Event{observation(1)})
			if status == http.StatusNoContent {
				if n != 1 || err != nil {
					t.Fatal(n, err)
				}
			} else if n != 0 || !errors.Is(err, context.Canceled) {
				t.Fatal(n, err)
			}
			retry := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
			if replayed, err := j.Flush(t.Context(), retry); err != nil || replayed != 1-n {
				t.Fatal(replayed, err)
			}
		})
	}
}

func TestCanceledRoundTripPreservesPendingEvidence(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var requests atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			var rows []usage.Event
			if err := json.NewDecoder(r.Body).Decode(&rows); err != nil {
				t.Error(err)
			}
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("cancellation did not release HTTP connection")
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if n, err := j.Forward(ctx, sender, []usage.Event{observation(1)}); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatal(n, err)
	}
	if n, err := j.Flush(t.Context(), sender); n != 1 || err != nil || requests.Load() != 2 {
		t.Fatal(n, err, requests.Load())
	}
}

func TestRecoveryRejectsMissingTail(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{1, 2} {
		if err := j.Append([]usage.Event{observation(seq)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.root.Remove(j.tail().file()); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open(dir, "node", "boot"); !errors.Is(err, errStorage) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatal("accepted shortened queue", err)
	}
}

func TestFailureWakesDeliveryWaiter(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"close", "append"} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			started, release := make(chan struct{}), make(chan struct{})
			sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { close(started); <-release; w.WriteHeader(204) })
			defer close(release)
			j, err := Open(privateDir(t), "node", "boot")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			go j.Forward(ctx, sender, []usage.Event{observation(1)})
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			entered := make(chan struct{})
			waiting := waitingContext{ctx, sync.OnceFunc(func() { close(entered) })}
			done := make(chan error, 1)
			go func() { _, err := j.Flush(waiting, sender); done <- err }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if cause == "append" {
				defer j.Close()
				j.persist = func(string, []byte) error { return syscall.EIO }
				if err := j.Append([]usage.Event{observation(2)}); !errors.Is(err, errStorage) {
					t.Fatal("append", err)
				}
			} else if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, errStorage) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("failure did not wake waiter")
			}
		})
	}
}

func TestForwardRejectsSenderBeforeAppendAndFailsClosedOnLostBatch(t *testing.T) {
	t.Parallel()
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	first := []usage.Event{observation(1)}
	for _, s := range []*Sender{nil, {worker: "other"}} {
		if _, err := j.Forward(t.Context(), s, first); !errors.Is(err, errInvalid) || j.tail().Last != 0 {
			t.Fatal(err, j.tail())
		}
	}
	if err := j.Append(first); err != nil {
		t.Fatal(err)
	}
	if err := j.root.WriteFile(j.tail().file(), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Flush(t.Context(), &Sender{worker: "node"}); !errors.Is(err, errStorage) {
		t.Fatal(err)
	}
	for _, n := range []int64{1, 2} {
		if err := j.Append([]usage.Event{observation(n)}); !errors.Is(err, errStorage) {
			t.Fatal(err)
		}
	}
}

func TestRetryWakesOnOwnCheckpoint(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, n := range []int64{1, 2} {
		if err := j.Append([]usage.Event{observation(n)}); err != nil {
			t.Fatal(err)
		}
	}
	started, release := make(chan int, 2), make(chan struct{}, 2)
	var posts atomic.Int64
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		started <- int(posts.Add(1))
		select {
		case <-release:
		case <-ctx.Done():
		}
		w.WriteHeader(http.StatusNoContent)
	})
	defer cancel()
	done, retried := make(chan error, 1), make(chan error, 1)
	go func() { _, err := j.Flush(ctx, sender); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	entered := make(chan struct{})
	waiting := waitingContext{ctx, sync.OnceFunc(func() { close(entered) })}
	go func() { _, err := j.Forward(waiting, sender, []usage.Event{observation(1)}); retried <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	release <- struct{}{}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-retried:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("retry blocked on later POST")
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAcknowledgedRetryBypassesBlockedDelivery(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	blocked, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 3 {
			close(blocked)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	})
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	first, second := []usage.Event{observation(1)}, []usage.Event{observation(2)}
	for _, batch := range [][]usage.Event{first, second} {
		if n, err := j.Forward(t.Context(), sender, batch); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	}
	done := make(chan error, 1)
	go func() { _, err := j.Forward(t.Context(), sender, []usage.Event{observation(3)}); done <- err }()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("later POST did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	for _, batch := range [][]usage.Event{first, second} {
		if n, err := j.Forward(ctx, sender, batch); err != nil || n != 0 {
			t.Fatal("durable acknowledgment waited for unrelated POST", n, err)
		}
	}
	if _, err := j.Forward(ctx, &Sender{worker: "other"}, first); !errors.Is(err, errInvalid) {
		t.Fatal("wrong sender", err)
	}
	changed := first[0]
	changed.AttemptID = "changed"
	if _, err := j.Forward(ctx, sender, []usage.Event{changed}); !errors.Is(err, errInvalid) {
		t.Fatal("changed evidence", err)
	}
	resume()
	if err := <-done; err != nil || requests.Load() != 3 {
		t.Fatal(err, requests.Load())
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Forward(t.Context(), sender, first); !errors.Is(err, errStorage) {
		t.Fatal("accepted retry on closed handle", err)
	}
}

func TestEachDeliveryChecksServerExpiry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	s := deliverySender(t, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(204) })
	var expired atomic.Bool
	s.transport.TLSClientConfig.Time = func() time.Time {
		if expired.Load() {
			return time.Now().Add(2 * time.Hour)
		}
		return time.Now()
	}
	if err := s.send(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	expired.Store(true)
	if s.send(t.Context(), nil) == nil || calls.Load() != 1 {
		t.Fatal("reused expired TLS session")
	}
}

func TestCheckpointOnExhaustedVolume(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			var deliveries atomic.Int32
			sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { deliveries.Add(1); w.WriteHeader(204) })
			dir := privateDir(t)
			open := func() *Journal {
				j, err := Open(dir, "node", "boot")
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			j := open()
			if err := j.Append([]usage.Event{observation(1)}); err != nil {
				t.Fatal(err)
			}
			exhausted := false
			j.persist = func(name string, body []byte) error {
				if _, err := j.root.Lstat(reserve); err == nil {
					exhausted = true
					if err := j.root.WriteFile(staging, []byte("partial"), 0600); err != nil {
						t.Fatal(err)
					}
					return &os.PathError{Op: "sync", Path: staging, Err: cause}
				}
				return j.writeAtomic(name, body)
			}
			if n, err := j.Flush(t.Context(), sender); err != nil || n != 1 || !exhausted {
				t.Fatal("drain", n, err, exhausted)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			j = open()
			defer j.Close()
			if n, err := j.Flush(t.Context(), sender); err != nil || n != 0 || deliveries.Load() != 1 {
				t.Fatal("duplicate", n, err)
			}
			if err := j.Append([]usage.Event{observation(2)}); err != nil {
				t.Fatal(err)
			}
			if _, err := j.root.Lstat(reserve); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCancelFlushDuringAppendSync(t *testing.T) {
	t.Parallel()
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	started, resume := make(chan struct{}), make(chan struct{})
	once := sync.OnceFunc(func() { close(started); <-resume })
	j.persist = func(name string, body []byte) error { once(); return j.writeAtomic(name, body) }
	done := make(chan error, 1)
	go func() { done <- j.Append([]usage.Event{observation(1)}) }()
	defer func() {
		close(resume)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("append stalled")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := j.Flush(ctx, nil); result <- err }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("uncancellable flush")
	}
}

func TestForwardRetriesUnpublishedBatch(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		j, err := Open(privateDir(t), "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		if err = j.Append([]usage.Event{observation(1)}); err != nil {
			t.Fatal(err)
		}
		sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
		j.persist = func(name string, body []byte) error {
			if name != checkpoint && j.ack.Last == 0 {
				if err := j.root.WriteFile(staging, []byte("partial"), 0600); err != nil {
					return err
				}
				return cause
			}
			return j.writeAtomic(name, body)
		}
		if n, err := j.Forward(t.Context(), sender, []usage.Event{observation(2)}); err != nil || n != 2 || j.ack.Last != 2 {
			t.Fatal(n, err)
		}
	}
}

func TestFailedSendDoesNotWaitForAppend(t *testing.T) {
	t.Parallel()
	j, err := Open(privateDir(t), "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err = j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal(err)
	}
	entered, blocked, resume := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { close(entered); <-resume; w.WriteHeader(503) })
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := j.Flush(ctx, sender); done <- e }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	once := sync.OnceFunc(func() { close(blocked); <-resume })
	j.persist = func(name string, body []byte) error { once(); return j.writeAtomic(name, body) }
	saved := make(chan error, 1)
	go func() { saved <- j.Append([]usage.Event{observation(2)}) }()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked on journal")
	}
	release()
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointFitsWithoutFullReserve(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			dir := privateDir(t)
			open := func() *Journal {
				j, err := Open(dir, "node", "boot")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if !j.failed {
						j.Close()
					}
				})
				return j
			}
			j := open()
			for i := int64(1); i <= 2; i++ {
				if err := j.Append([]usage.Event{observation(i)}); err != nil {
					t.Fatal(err)
				}
			}
			// An interrupted checkpoint retry consumed the emergency reserve.
			if err := j.root.Remove(reserve); err != nil {
				t.Fatal(err)
			}
			first := j
			var posts atomic.Int32
			sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
				if posts.Add(1) == 1 {
					if err := first.Append([]usage.Event{observation(3)}); !errors.Is(err, ErrFull) {
						t.Error("active checkpoint overwritten", err)
					}
					w.WriteHeader(503)
					return
				}
				w.WriteHeader(204)
			})
			constrain := func(j *Journal, limit int) {
				j.persist = func(name string, body []byte) error {
					if len(body) > limit {
						if err := j.root.WriteFile(staging, []byte("partial"), 0600); err != nil {
							return err
						}
						return cause
					}
					return j.writeAtomic(name, body)
				}
			}
			constrain(j, 0)
			if n, err := j.Flush(t.Context(), sender); !errors.Is(err, ErrFull) || n != 0 || posts.Load() != 0 || j.failed {
				t.Fatal("full device", n, err, posts.Load())
			}
			constrain(j, 4096)
			if n, err := j.Flush(t.Context(), sender); err == nil || n != 0 || posts.Load() != 1 || j.ack.Last != 0 {
				t.Fatal("interrupted delivery", n, err, posts.Load())
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			j = open()
			constrain(j, 4096)
			if n, err := j.Flush(t.Context(), sender); err != nil || n != 2 || posts.Load() != 3 {
				t.Fatal("reopened drain", n, err, posts.Load())
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			j = open()
			if n, err := j.Flush(t.Context(), sender); err != nil || n != 0 || posts.Load() != 3 || j.ack.Last != 2 {
				t.Fatal("duplicate delivery", n, err, posts.Load())
			}
		})
	}
}
