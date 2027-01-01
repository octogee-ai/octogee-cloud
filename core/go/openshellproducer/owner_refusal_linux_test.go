package openshellproducer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveAdmissionClockWithdrawal(t *testing.T) {
	t.Parallel()
	// Both clock phases require the same dedicated journal owner.
	if !ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires dedicated UID")
	}
	dir := privateDir(t)
	var cfg LifecycleConfig
	var f *lifecycleFixture
	var stamp Confirmation
	synctest.Test(t, func(t *testing.T) {
		var start Confirmation
		f, cfg, start, _ = ownerEdges(t)
		o, err := OpenOwner(t.Context(), cfg, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		defer o.Close()
		stamp, err = o.WitnessForStage(start)
		if err != nil {
			t.Fatal(err)
		}
		entered := false
		_, failure := o.StageDispatch(stamp, func() error {
			time.Sleep(2 * time.Second)
			return nil
		}, func(Confirmation) error { entered = true; return nil })
		if entered || !errors.Is(failure, ErrClockOffset) {
			t.Fatal("clock changed before admission", entered, failure)
		}
		if _, err := o.Status(); !errors.Is(err, ErrClockOffset) {
			t.Fatal("clock failure did not stop owner", err)
		}
	})
	// A fresh bubble restores the original UTC offset relative to
	// Linux CLOCK_BOOTTIME without changing the host clock.
	synctest.Test(t, func(t *testing.T) {
		o, err := OpenOwner(t.Context(), cfg, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		defer o.Close()
		if pending, err := o.Staged(); err != nil || len(pending) != 0 {
			t.Fatal("clock refusal stranded an intent", pending, err)
		}
		if o.Confirm(t.Context(), stamp) == nil {
			t.Fatal("confirmed withdrawn reservation")
		}
		fresh := f.log[0]
		fresh.UnixMS, fresh.MonotonicMS = 0, 0
		w, err := o.WitnessForStage(fresh)
		if err != nil {
			t.Fatal("admission remained blocked", err)
		}
		if err := o.Stage(w); err != nil {
			t.Fatal(err)
		}
	})
}

func TestLiveWithdrawalFailureCauses(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"refusal", "clock"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				o, _, _, dir, _, a := dispatchFixture(t)
				refusal := errors.New("refused")
				rejection, failure := o.StageDispatch(a, func() error {
					if err := os.WriteFile(filepath.Join(dir, ledgerScratch), []byte("occupied"), 0600); err != nil {
						return err
					}
					if mode == "clock" {
						time.Sleep(2 * time.Second)
						return nil
					}
					return refusal
				}, func(Confirmation) error { return errors.New("unexpected acceptance") })
				if mode == "clock" {
					refusal = ErrClockOffset
				}
				if !errors.Is(rejection, refusal) || !errors.Is(failure, errStorage) {
					t.Fatal("lost failure during withdrawal", rejection, failure)
				}
			})
		})
	}
}

func TestLiveOrphanStopRecovery(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no session", "wrong workload", "duplicate", "pending duplicate"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, cfg, _, _ := ownerEdges(t)
			o, err := OpenOwner(t.Context(), cfg, privateDir(t), f)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			if err := o.Confirm(t.Context(), f.log[0]); err != nil {
				t.Fatal(err)
			}
			seq := int64(2)
			witness := func(a Confirmation, seq int64) Confirmation {
				t.Helper()
				a.Sequence, a.UnixMS, a.MonotonicMS = seq, 0, 0
				w, err := o.WitnessForStage(a)
				if err != nil {
					t.Fatal(err)
				}
				return w
			}
			if mode == "duplicate" || mode == "pending duplicate" {
				for i := 1; i <= 2; i++ {
					w := witness(f.log[i], seq)
					if err := o.Stage(w); err != nil {
						t.Fatal(err)
					}
					if mode == "duplicate" {
						if err := o.Confirm(t.Context(), w); err != nil {
							t.Fatal(err)
						}
					}
					seq++
				}
			}
			unmatched := f.log[2]
			if mode == "wrong workload" {
				unmatched.WorkloadID = "other"
			}
			orphan := witness(unmatched, seq)
			time.Sleep(10 * time.Millisecond)
			work := witness(f.log[5], seq+1)
			if !errors.Is(o.StageStops(orphan, work), errInvalid) {
				t.Fatal("accepted unmatched session stop")
			}
			time.Sleep(10 * time.Millisecond)
			fixed := witness(f.log[5], seq)
			if fixed.MonotonicMS != work.MonotonicMS || fixed.UnixMS != work.UnixMS {
				t.Fatal("workload observation retimed", work, fixed)
			}
			if err := o.Stage(fixed); err != nil {
				t.Fatal(err)
			}
			pending, err := o.Staged()
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range pending {
				if err := o.Confirm(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
			next := f.log[0]
			next.AttemptID = "next"
			if err := o.Stage(witness(next, seq+1)); err != nil {
				t.Fatal("workload retained the vacated ordinal", err)
			}
		})
	}
}

func TestLiveImpossibleStopCorrection(t *testing.T) {
	t.Parallel()
	o, f, _, _, _, session := dispatchFixture(t)
	if err := o.Stage(session); err != nil {
		t.Fatal(err)
	}
	witness := func(a Confirmation, seq int64) Confirmation {
		t.Helper()
		a.Sequence, a.UnixMS, a.MonotonicMS = seq, 0, 0
		w, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	first := witness(f.log[2], 3)
	bad := f.log[5]
	bad.WorkloadID, bad.AttemptID = "wrong", "wrong"
	last := witness(bad, 4)
	if !errors.Is(o.StageStops(first, last), errInvalid) {
		t.Fatal("accepted an unrelated workload")
	}
	time.Sleep(10 * time.Millisecond)
	fresh := witness(f.log[5], 4)
	if fresh.MonotonicMS <= last.MonotonicMS {
		t.Fatal("assigned unrelated stop's observation time")
	}
	if err := o.StageStops(first, fresh); err != nil {
		t.Fatal("lost valid earlier sibling", err)
	}
}
