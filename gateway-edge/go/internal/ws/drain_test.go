package ws

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestConnTrackerDrainsWithGoingAwayAndPreservesOnClose(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	srv := NewConn(c1, true, 1024)
	cli := NewConn(c2, false, 1024)

	var userOnCloseCalls atomic.Int32
	var userCloseCode atomic.Uint32
	srv.OnClose(func(code uint16, _ string) {
		userOnCloseCalls.Add(1)
		userCloseCode.Store(uint32(code))
	})

	tracker := NewConnTracker()
	tracker.Track(srv)
	if tracker.Active() != 1 {
		t.Fatalf("expected 1 active connection, got %d", tracker.Active())
	}

	clientErr := make(chan error, 1)
	go func() {
		_, _, err := cli.ReadMessage()
		clientErr <- err
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	drained := tracker.Drain(ctx, "server shutting down")
	if drained != 1 {
		t.Fatalf("expected Drain to notify 1 connection, got %d", drained)
	}

	var ce *CloseError
	select {
	case err := <-clientErr:
		if !errors.As(err, &ce) || ce.Code != CloseGoingAway {
			t.Fatalf("expected client CloseGoingAway (1001), got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client close frame")
	}

	if tracker.Active() != 0 {
		t.Fatalf("expected 0 active connections after drain, got %d", tracker.Active())
	}
	if userOnCloseCalls.Load() != 1 || uint16(userCloseCode.Load()) != CloseGoingAway {
		t.Fatalf("expected user OnClose callback with 1001, calls=%d code=%d", userOnCloseCalls.Load(), userCloseCode.Load())
	}
}
