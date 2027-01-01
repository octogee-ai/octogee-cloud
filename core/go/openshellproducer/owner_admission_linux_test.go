package openshellproducer

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLiveAdmissionLookupRollback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		prefix, rejectAtAccept bool
	}{
		{"rejected check", false, false},
		{"rejected handoff", false, true},
		{"earlier pending head", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cfg, start, _ := ownerEdges(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			h := delayedPlacement{f, make(chan struct{}), make(chan struct{})}
			o, err := OpenOwner(ctx, cfg, privateDir(t), h)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			witness := o.Witness
			if tc.prefix {
				witness = o.WitnessForStage
			}
			first, err := witness(start)
			if err != nil {
				t.Fatal(err)
			}
			if tc.prefix {
				if err := o.Stage(first); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- o.Confirm(ctx, first) }()
			select {
			case <-h.entered:
			case err := <-done:
				t.Fatal("lookup was not delayed", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if tc.prefix {
				start = f.log[1]
				start.MonotonicMS, start.UnixMS = 0, 0
			}
			reservation, err := o.WitnessForStage(start)
			if err != nil {
				t.Fatal(err)
			}
			refused := errors.New("admission refused")
			rejection, failure := o.StageDispatch(reservation, func() error {
				if tc.rejectAtAccept {
					return nil
				}
				return refused
			}, func(Confirmation) error { return refused })
			if rejection != refused || failure != nil {
				t.Fatal(rejection, failure)
			}
			close(h.resume)
			lookup := <-done
			status, err := o.Status()
			if err != nil {
				t.Fatal(err)
			}
			if tc.prefix {
				if lookup != nil || status.Confirmed != 1 {
					t.Fatal("tail withdrawal interfered with earlier confirmation", lookup, status)
				}
			} else if !errors.Is(lookup, errInvalid) || status.Confirmed != 0 {
				t.Fatal("lookup committed a withdrawn reservation", lookup, status)
			}
		})
	}
}

func TestLiveAdmissionWorkloadClock(t *testing.T) {
	t.Parallel()
	f, cfg, start, _ := ownerEdges(t)
	o, err := OpenOwner(t.Context(), cfg, privateDir(t), f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	reservation, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	var admitted int64
	var effective Confirmation
	rejection, failure := o.StageDispatch(reservation, func() error {
		time.Sleep(25 * time.Millisecond)
		var err error
		admitted, _, err = clockReader(linuxClock).sample()
		return err
	}, func(a Confirmation) error {
		effective = a
		return nil
	})
	if rejection != nil || failure != nil {
		t.Fatal(rejection, failure)
	}
	if effective.MonotonicMS < admitted || effective.MonotonicMS <= reservation.MonotonicMS ||
		effective.UnixMS-reservation.UnixMS != effective.MonotonicMS-reservation.MonotonicMS {
		t.Fatal("workload includes admission delay", reservation, admitted, effective)
	}
	if o.Confirm(t.Context(), reservation) == nil {
		t.Fatal("promoted speculative workload time")
	}
	if err := o.Confirm(t.Context(), effective); err != nil {
		t.Fatal(err)
	}
	got, err := o.Confirmation(t.Context(), cfg.BootID, 1)
	if err != nil || got != effective {
		t.Fatal(got, err)
	}
}
