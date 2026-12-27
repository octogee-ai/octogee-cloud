package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCleanupBarrierOnRetry(t *testing.T) {
	h := &delayedCleanup{start: make(chan struct{}), release: make(chan struct{}), settled: make(chan struct{})}
	close(h.release)
	expired, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer cancel()
	for _, n := range []int64{1, 4} {
		if _, err := h.Placement(expired, "p", 1, n); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("expected lookup timeout", err)
		}
		if _, err := h.Placement(t.Context(), "p", 1, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, ch := range []chan struct{}{h.start, h.settled} {
		select {
		case <-ch:
		default:
			t.Fatal("missed lookup notification")
		}
	}
}
