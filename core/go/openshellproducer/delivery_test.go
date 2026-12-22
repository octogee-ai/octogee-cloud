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
	"sync/atomic"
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
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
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
	if n, err := j.Flush(attempt, sender); err == nil || n != 0 {
		t.Fatal(n, err)
	}
	retry, stop := context.WithTimeout(t.Context(), 7*time.Second)
	defer stop()
	if n, err := j.Flush(retry, sender); err != nil || n != 1 || dials.Load() != 2 {
		t.Fatal("stalled handshake wedged retry", n, err)
	}
}

func TestForwardRecoversSpaceWithoutLosingNewBatch(t *testing.T) {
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
	defer j.Close()
	// Sequence 129 must already be durable despite the interrupted second POST.
	if err := j.Append([]usage.Event{observation(130)}); !errors.Is(err, ErrFull) {
		t.Fatal("new batch was lost", err)
	}
	if n, err := j.Forward(t.Context(), sender, next); n != 128 || err != nil || attempts.Load() != 130 {
		t.Fatal(n, err, attempts.Load())
	}
}

func TestForwardStopsAtRequestedCheckpoint(t *testing.T) {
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
