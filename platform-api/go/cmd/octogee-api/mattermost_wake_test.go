package main

import (
	"testing"
	"time"
)

func TestMattermostWakeClockDelay(t *testing.T) {
	for _, before := range []bool{false, true} {
		clock := time.UnixMilli(400)
		observed := clock
		clock = clock.Add(40 * time.Millisecond)
		calls := 0
		at, err := wakeTime(observed, func() time.Time { return clock }, func() (int64, error) {
			calls++
			if calls == 1 && before {
				clock = clock.Add(time.Second)
			}
			sample := clock.UnixMilli() + 1000
			if calls == 1 && !before {
				clock = clock.Add(time.Second)
			}
			return sample, nil
		})
		if err != nil || at != 1400 || calls != 2 {
			t.Fatalf("delay before sample=%v: at=%d calls=%d err=%v", before, at, calls, err)
		}
	}
}

func TestMattermostWakeFailedScheduleNeedsDurableReceipt(t *testing.T) {
	store := newTransferStore(t)
	adapter := &mmProxyStoreAdapter{store: store}
	ctx := t.Context()
	// Leave clock sampling and receipt storage available, but fail the
	// schedule update in this test's private schema.
	if _, err := store.Pool().Exec(ctx, "ALTER TABLE "+store.Schema()+".gateway_sleep_state RENAME TO unavailable_sleep_state"); err != nil {
		t.Fatal(err)
	}
	observed := time.Now()
	if at, err := adapter.RecordMattermostWake(ctx, transferGateway, observed); err == nil || at != 0 {
		t.Fatalf("unrecorded proxy wake: at=%d err=%v", at, err)
	}
	if at, err := adapter.RecordMattermostWebhook(ctx, transferGateway, observed, [32]byte{1}); err == nil || at <= 0 {
		t.Fatalf("pinned webhook wake: at=%d err=%v", at, err)
	}
}
