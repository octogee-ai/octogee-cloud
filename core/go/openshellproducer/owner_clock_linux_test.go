package openshellproducer

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveUnconfirmedBootClock(t *testing.T) {
	t.Parallel()
	// Advance only the UTC sample. Linux CLOCK_BOOTTIME continues to
	// measure the actual elapsed time between the two observations.
	synctest.Test(t, func(t *testing.T) {
		f, cfg, start, stop := ownerEdges(t)
		ctx := t.Context()
		dir := privateDir(t)
		open := func() *Owner {
			o, err := OpenOwner(ctx, cfg, dir, f)
			if err != nil {
				t.Fatal(err)
			}
			return o
		}
		before := open()
		first, err := before.Witness(start)
		if err != nil {
			t.Fatal(err)
		}
		if err := before.Close(); err != nil {
			t.Fatal(err)
		}
		// The backend retained the first acknowledgment but the owner
		// died before Confirm. A small wall adjustment is within tolerance.
		time.Sleep(250 * time.Millisecond)
		after := open()
		defer after.Close()
		second, err := after.Witness(stop)
		if err != nil {
			t.Fatal(err)
		}
		if first.UnixMS-first.MonotonicMS != second.UnixMS-second.MonotonicMS {
			t.Fatal("restart changed offset before the first commit")
		}
		if err := after.Confirm(ctx, first); err != nil {
			t.Fatal(err)
		}
		if err := after.Confirm(ctx, second); err != nil {
			t.Fatal(err)
		}
		if got, err := after.Confirmation(ctx, cfg.BootID, 2); err != nil || got != second {
			t.Fatal("restamped stop", got, err)
		}
	})
}
