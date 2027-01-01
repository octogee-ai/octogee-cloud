package store

import (
	"testing"
	"testing/synctest"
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

func TestIdleWaiterPollsWithoutANotification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		connected bool
		timeout   time.Duration
		want      time.Duration
	}{
		{"listening", true, -1, 10 * time.Second},
		{"disconnected", false, -1, 2 * time.Second},
		{"caller deadline first", true, time.Second, time.Second},
		{"caller deadline later", true, time.Minute, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := NewChangeNotifier(nil, nil)
				n.connected = tc.connected
				started := time.Now()
				n.WaitSince(t.Context(), n.Epoch(), tc.timeout, "")
				if waited := time.Since(started); waited != tc.want {
					t.Fatalf("waited %s, want %s", waited, tc.want)
				}
			})
		})
	}
}
