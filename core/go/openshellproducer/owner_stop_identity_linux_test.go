package openshellproducer

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestLiveStopIdentityCorrection(t *testing.T) {
	t.Parallel()
	for _, member := range []string{"session", "workload"} {
		for _, field := range []string{"workload", "placement", "workspace", "realm", "epoch", "attempt", "session"} {
			if member == "workload" && field == "session" {
				continue
			}
			t.Run(member+"/"+field, func(t *testing.T) {
				t.Parallel()
				o, f, _, _, _, opening := dispatchFixture(t)
				if err := o.Stage(opening); err != nil {
					t.Fatal(err)
				}
				if err := o.Confirm(t.Context(), opening); err != nil {
					t.Fatal(err)
				}
				original := [2]Confirmation{f.log[2], f.log[5]}
				for i := range original {
					original[i].Sequence = int64(3 + i)
					original[i].MonotonicMS, original[i].UnixMS = 0, 0
				}
				bad := 0
				if member == "workload" {
					bad = 1
				}
				inputs := original
				a := &inputs[bad]
				switch field {
				case "workload":
					a.WorkloadID = "wrong"
				case "placement":
					a.PlacementID = "wrong"
				case "workspace":
					a.WorkspaceID = "wrong"
				case "realm":
					a.Realm = "wrong"
				case "epoch":
					a.Epoch++
				case "attempt":
					a.AttemptID = "wrong"
				case "session":
					a.SessionID = "wrong"
				}
				var stamps [2]Confirmation
				for i, raw := range inputs {
					var err error
					stamps[i], err = o.WitnessForStage(raw)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := o.StageStops(stamps[0], stamps[1]); !errors.Is(err, errInvalid) {
					t.Fatal("accepted invalid stop pair", err)
				}
				if pending, err := o.Staged(); err != nil || len(pending) != 0 {
					t.Fatal("published only part of the pair", pending, err)
				}
				if member == "workload" {
					if _, err := o.WitnessForStage(original[0]); !errors.Is(err, errInvalid) {
						t.Fatal("released the valid session stamp", err)
					}
				}
				time.Sleep(10 * time.Millisecond)
				fixed, err := o.WitnessForStage(original[bad])
				if err != nil {
					t.Fatal("could not correct the rejected stop", err)
				}
				if field == "placement" {
					// Never infer a clock across placement boundaries.
					if fixed.MonotonicMS <= stamps[bad].MonotonicMS {
						t.Fatal("copied a different placement's clock")
					}
					if bad == 0 {
						// The independent workload stamp was preserved. Only
						// its own ordering failure can now require reissue.
						if !errors.Is(o.StageStops(fixed, stamps[1]), errInvalid) {
							t.Fatal("accepted a workload end before its session end")
						}
						stamps[1], err = o.WitnessForStage(original[1])
						if err != nil {
							t.Fatal(err)
						}
					}
				} else if fixed.MonotonicMS != stamps[bad].MonotonicMS || fixed.UnixMS != stamps[bad].UnixMS {
					t.Fatal("correction changed the observed stop time", stamps[bad], fixed)
				}
				stamps[bad] = fixed
				if err := o.StageStops(stamps[0], stamps[1]); err != nil {
					t.Fatal("atomic correction failed", err)
				}
				for _, stamp := range stamps {
					if err := o.Confirm(t.Context(), stamp); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestLiveUnrelatedStopPair(t *testing.T) {
	t.Parallel()
	o, f, _, _, _, session := dispatchFixture(t)
	if err := o.Stage(session); err != nil {
		t.Fatal(err)
	}
	witness := func(a Confirmation, seq int64) Confirmation {
		t.Helper()
		a.MonotonicMS, a.UnixMS, a.Sequence = 0, 0, seq
		w, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	other := f.log[0]
	other.WorkloadID, other.AttemptID = "another", "other"
	if err := o.Stage(witness(other, 3)); err != nil {
		t.Fatal(err)
	}
	a := witness(f.log[2], 4)
	other.Kind = f.log[5].Kind
	b := witness(other, 5)
	before, err := o.Staged()
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := loadPrivate(o.root, ledgerHead)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.StageStops(a, b); !errors.Is(err, errInvalid) {
		t.Fatal("mixed separate jobs", err)
	}
	if pending, err := o.Staged(); err != nil || !slices.Equal(pending, before) {
		t.Fatal("rejection changed pending observations", pending, err)
	}
	if saved, err := loadPrivate(o.root, ledgerHead); err != nil || !bytes.Equal(saved, checkpoint) {
		t.Fatal("rejection changed the durable checkpoint", err)
	}
	for _, stamp := range []Confirmation{a, b} {
		if err := o.Stage(stamp); err != nil {
			t.Fatal("discarded a valid independent witness", err)
		}
	}
}

func TestLiveStopCorrectionRejectsUnrelated(t *testing.T) {
	t.Parallel()
	o, f, _, _, _, session := dispatchFixture(t)
	if err := o.Stage(session); err != nil {
		t.Fatal(err)
	}
	issue := func(a Confirmation) Confirmation {
		t.Helper()
		w, err := o.WitnessForStage(a)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	peer := f.log[0]
	peer.MonotonicMS, peer.UnixMS, peer.Sequence = 0, 0, 3
	peer.WorkloadID, peer.AttemptID = "peer", "peer-attempt"
	if err := o.Stage(issue(peer)); err != nil {
		t.Fatal(err)
	}
	s, w := f.log[2], f.log[5]
	s.MonotonicMS, s.UnixMS, s.Sequence = 0, 0, 4
	w.MonotonicMS, w.UnixMS, w.Sequence = 0, 0, 5
	first := issue(s)
	if err := o.Stage(first); err != nil {
		t.Fatal(err)
	}
	typo := w
	typo.WorkloadID = "typo"
	wrong := issue(typo)
	if err := o.StageStops(first, wrong); !errors.Is(err, errInvalid) {
		t.Fatal(err)
	}
	peer.Kind, peer.Sequence = w.Kind, w.Sequence
	if _, err := o.WitnessForStage(peer); !errors.Is(err, errInvalid) {
		t.Fatal("unrelated work consumed the correction clock", err)
	}
	// A fresh clock sample must differ from the retained observation.
	time.Sleep(10 * time.Millisecond)
	corrected := issue(w)
	if corrected.MonotonicMS != wrong.MonotonicMS || corrected.UnixMS != wrong.UnixMS {
		t.Fatal("lost observation while correcting against a retained session")
	}
	if err := o.StageStops(first, corrected); err != nil {
		t.Fatal(err)
	}
}
