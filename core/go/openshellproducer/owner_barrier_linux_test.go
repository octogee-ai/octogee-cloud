package openshellproducer

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLiveWithdrawalDirectWitness(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"queued", "retried", "restart"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, cfg, start, _ := ownerEdges(t)
			dir := privateDir(t)
			open := func() *Owner {
				t.Helper()
				o, err := OpenOwner(t.Context(), cfg, dir, f)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { o.Close() })
				return o
			}
			o := open()
			direct, err := o.Witness(start)
			if err != nil {
				t.Fatal(err)
			}
			staged, err := o.WitnessForStage(start)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			check := &enteringConfirm{Context: ctx, entered: make(chan struct{})}
			done := make(chan error, 1)
			refused := errors.New("refused")
			rejection, failure := o.StageDispatch(staged, func() error {
				if mode == "queued" {
					go func() { done <- o.Confirm(check, direct) }()
					select {
					case <-check.entered:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return refused
			}, func(Confirmation) error { return nil })
			if rejection != refused || failure != nil {
				t.Fatal(rejection, failure)
			}
			if mode == "queued" {
				if err := <-done; !errors.Is(err, errInvalid) {
					t.Fatal("queued direct witness crossed withdrawal", err)
				}
			}
			if mode == "restart" {
				if err := o.Close(); err != nil {
					t.Fatal(err)
				}
				o = open()
			}
			if err := o.Confirm(ctx, direct); !errors.Is(err, errInvalid) {
				t.Fatal("old direct witness crossed withdrawal", err)
			}
			fresh, err := o.Witness(start)
			if err != nil {
				t.Fatal(err)
			}
			if err := o.Confirm(ctx, direct); !errors.Is(err, errInvalid) {
				t.Fatal("fresh issuance revived stale witness", err)
			}
			if err := o.Confirm(ctx, fresh); err != nil {
				t.Fatal("fresh direct observation denied", err)
			}
		})
	}
}

func TestLiveWithdrawalPendingPrefix(t *testing.T) {
	t.Parallel()
	f, cfg, start, _ := ownerEdges(t)
	dir := privateDir(t)
	o, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	first, err := o.WitnessForStage(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Stage(first); err != nil {
		t.Fatal(err)
	}
	session := f.log[1]
	session.MonotonicMS, session.UnixMS = 0, 0
	old, err := o.Witness(session)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := o.WitnessForStage(session)
	if err != nil {
		t.Fatal(err)
	}
	rejection, failure := o.StageDispatch(staged, func() error { return context.Canceled }, func(Confirmation) error { return nil })
	if rejection != context.Canceled || failure != nil {
		t.Fatal(rejection, failure)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOwner(t.Context(), cfg, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Confirm(t.Context(), first); err != nil {
		t.Fatal("withdrawal invalidated an earlier fact", err)
	}
	if err := reopened.Confirm(t.Context(), old); !errors.Is(err, errInvalid) {
		t.Fatal("prefix confirmation cleared a later withdrawal", err)
	}
	fresh, err := reopened.WitnessForStage(session)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Stage(fresh); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Confirm(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}
}
