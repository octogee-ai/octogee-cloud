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
