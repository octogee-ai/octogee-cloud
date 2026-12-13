package store

import (
	"testing"
	"time"
)

func TestReconnectBackoffBounds(t *testing.T) {
	for _, tc := range []struct {
		failures int
		max      time.Duration
	}{
		{0, 500 * time.Millisecond}, {1, time.Second}, {5, 16 * time.Second}, {6, 30 * time.Second}, {10000, 30 * time.Second},
	} {
		for range 100 {
			if d := reconnectDelay(tc.failures); d < tc.max/2 || d > tc.max {
				t.Fatalf("retry %d delay %s, expected [%s,%s]", tc.failures, d, tc.max/2, tc.max)
			}
		}
	}
}

func TestStopBeforeStartDoesNotOpenAConnection(t *testing.T) {
	n := NewChangeNotifier(nil, nil)
	n.Stop()
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	n.Stop()
}
