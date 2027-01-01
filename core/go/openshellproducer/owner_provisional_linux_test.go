package openshellproducer

import (
	"errors"
	"testing"
)

func TestLiveProvisionalConfirmBeforeDispatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		strip bool
	}{
		{"issued", false},
		{"missing stage ID", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cfg, start, _ := ownerEdges(t)
			dir := privateDir(t)
			o, err := OpenOwner(t.Context(), cfg, dir, f)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			stamp, err := o.WitnessForStage(start)
			if err != nil {
				t.Fatal(err)
			}
			early := stamp
			if tc.strip {
				early.StageID = ""
			}
			// The lookup would complete immediately. It must not win the
			// ordinal ahead of the still-unperformed admission check.
			premature := o.Confirm(t.Context(), early)
			refused := errors.New("admission refused")
			called := false
			rejection, failure := o.StageDispatch(stamp, func() error {
				called = true
				return refused
			}, func(Confirmation) error { return errors.New("unexpected dispatch") })
			if !errors.Is(premature, errInvalid) || !called || rejection != refused || failure != nil {
				t.Fatal("speculative confirmation bypassed admission", premature, called, rejection, failure)
			}
			if err := o.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenOwner(t.Context(), cfg, dir, f)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if reopened.Confirm(t.Context(), early) == nil {
				t.Fatal("restart promoted an unadmitted stamp")
			}
			next, err := reopened.WitnessForStage(start)
			if err != nil {
				t.Fatal(err)
			}
			if err := reopened.Stage(next); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Confirm(t.Context(), next); err != nil {
				t.Fatal("retained evidence denied", err)
			}
		})
	}
}
