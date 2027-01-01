package openshellproducer

import (
	"os"
	"testing"
	"time"
)

func dispatchFixture(t *testing.T) (*Owner, *lifecycleFixture, LifecycleConfig, string, Confirmation, Confirmation) {
	t.Helper()
	f, cfg, start, _ := ownerEdges(t)
	dir := privateDir(t)
	o, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { o.Close() })
	first, err := o.Witness(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Confirm(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	a := f.log[1]
	a.UnixMS, a.MonotonicMS = 0, 0
	session, err := o.WitnessForStage(a)
	if err != nil {
		t.Fatal(err)
	}
	return o, f, cfg, dir, first, session
}

func TestLiveDispatchNoWriteAfterAdmission(t *testing.T) {
	t.Parallel()
	o, f, cfg, dir, _, session := dispatchFixture(t)
	var effective Confirmation
	var admitted int64
	var reservation *os.File
	rejected, failure := o.StageDispatch(session, func() error {
		var err error
		reservation, err = o.root.Open(ledgerHead)
		if err != nil {
			return err
		}
		t.Cleanup(func() { reservation.Close() })
		time.Sleep(20 * time.Millisecond)
		admitted, _, err = clockReader(linuxClock).sample()
		return err
	}, func(a Confirmation) error {
		effective = a
		return nil
	})
	if rejected != nil || failure != nil || effective.MonotonicMS < admitted || effective.MonotonicMS <= session.MonotonicMS {
		t.Fatal("dispatch included reservation latency", effective, admitted, session, rejected, failure)
	}
	// A checkpoint rename here would charge its entire sync delay to
	// work which cannot start until StageDispatch returns. Test the
	// persistence boundary directly, independent of filesystem speed.
	before, err := reservation.Stat()
	if err != nil {
		t.Fatal(err)
	}
	after, err := o.root.Stat(ledgerHead)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("durable write between effective timestamp and dispatch", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Confirm(t.Context(), effective); err != nil {
		t.Fatal("graceful close lost the effective timestamp", err)
	}
}

func TestLiveDispatchRecoveredIntent(t *testing.T) {
	t.Parallel()
	o, f, cfg, dir, first, session := dispatchFixture(t)
	var intent []byte
	rejected, failure := o.StageDispatch(session, func() error {
		var err error
		intent, err = loadPrivate(o.root, ledgerHead)
		return err
	}, func(Confirmation) error { return nil })
	if rejected != nil || failure != nil {
		t.Fatal(rejected, failure)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate power loss before the in-memory dispatch clock was
	// published. Restore exactly the checkpoint seen at admission.
	if err := writeDispatchCheckpoint(dir, intent); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.Confirmation(t.Context(), cfg.BootID, 1)
	if err != nil || got != first {
		t.Fatal("lost committed prefix", got, err)
	}
	pending, err := reopened.Staged()
	if err != nil || len(pending) != 1 || pending[0] != session {
		t.Fatal("lost reservation", pending, err)
	}
	if reopened.Confirm(t.Context(), session) == nil {
		t.Fatal("promoted a speculative session timestamp")
	}
}

func writeDispatchCheckpoint(dir string, body []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := root.Open(".")
	if err != nil {
		return err
	}
	defer lock.Close()
	return writePrivate(root, lock, ledgerScratch, ledgerHead, body)
}

func TestLiveDispatchNextStage(t *testing.T) {
	t.Parallel()
	o, f, cfg, dir, _, session := dispatchFixture(t)
	var effective Confirmation
	rejected, failure := o.StageDispatch(session, func() error {
		time.Sleep(20 * time.Millisecond)
		return nil
	}, func(a Confirmation) error {
		effective = a
		return nil
	})
	if rejected != nil || failure != nil || effective.MonotonicMS <= session.MonotonicMS {
		t.Fatal(rejected, failure, effective)
	}
	stop := f.log[2]
	stop.UnixMS, stop.MonotonicMS = 0, 0
	last, err := o.WitnessForStage(stop)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(last); err != nil {
		t.Fatal(err)
	}
	// The checkpoint must already contain both observations before close.
	raw, err := loadPrivate(o.root, ledgerHead)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeDispatchCheckpoint(dir, raw); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Confirm(t.Context(), session) == nil {
		t.Fatal("promoted the reservation after staging a stop")
	}
	for _, a := range []Confirmation{effective, last} {
		if err := reopened.Confirm(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
}
