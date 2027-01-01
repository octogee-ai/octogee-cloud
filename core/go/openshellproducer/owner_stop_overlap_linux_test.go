package openshellproducer

import (
	"errors"
	"testing"
)

func TestLiveStopPairOverlappingSessions(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"issued", "pending", "committed"} {
		for _, typo := range []string{"workload", "session", "session-workload", "neither"} {
			badSession := typo == "session" || typo == "session-workload"
			if badSession && state != "issued" {
				continue // only a valid session can already be retained
			}
			t.Run(state+"/"+typo, func(t *testing.T) {
				t.Parallel()
				o, log, witness := stopScopeFixture(t)
				otherStart, otherEnd := log[3], log[4]
				otherStart.SessionID, otherEnd.SessionID = "other", "other"
				retain := func(a Confirmation, commit bool) {
					t.Helper()
					if err := o.Stage(a); err != nil {
						t.Fatal(err)
					}
					if commit {
						if err := o.Confirm(t.Context(), a); err != nil {
							t.Fatal(err)
						}
					}
				}
				for i, a := range []Confirmation{log[0], log[1], otherStart} {
					retain(witness(a, int64(i+1)), state == "committed" || i < 2 && state == "issued")
				}
				session, workload := log[2], log[5]
				switch typo {
				case "workload":
					workload.WorkspaceID = "wrong"
				case "session":
					session.WorkspaceID = "wrong"
				case "session-workload":
					session.WorkloadID = "wrong"
				}
				first := witness(session, 4)
				if state != "issued" {
					retain(first, state == "committed")
				}
				if err := o.StageStops(first, witness(workload, 5)); !errors.Is(err, errInvalid) {
					t.Fatal("accepted workload stop before its final session", err)
				}
				if badSession {
					first = witness(log[2], 4)
				}
				if state == "issued" {
					retain(first, false)
				}
				last := witness(otherEnd, 5)
				if err := o.StageStops(last, witness(log[5], 6)); err != nil {
					t.Fatal("blocked the real final session and workload stops", err)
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
				if status, err := o.Status(); err != nil || status.Confirmed != 6 ||
					status.OpenSessions != 0 || status.RunningWorkloads != 0 {
					t.Fatal("unfinished cleanup", status, err)
				}
			})
		}
	}
}
