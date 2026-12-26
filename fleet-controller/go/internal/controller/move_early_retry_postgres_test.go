package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSharedMoveRetriesEarlyCopyFailures(t *testing.T) {
	t.Parallel()
	target := isolatedPod("dst", "10.0.0.2")
	type fixture struct {
		*isolatedActivation
		d        *deploymentReconciler
		refusals map[string]int
		refused  int
	}
	setup := func(t *testing.T, n int, refusals map[string]int) *fixture {
		db, closeStore := openWakeTestStore(t)
		t.Cleanup(closeStore)
		suffix := fixtureSuffix()
		from, to := "shared-a"+suffix, "shared-b"+suffix
		seedSharedGateways(t, db, from, to)
		f := &fixture{isolatedActivation: newMoveBetween(t, db, n, from, to), refusals: refusals}
		f.d = &deploymentReconciler{store: db, now: f.now}
		f.client = &surge.SurgeRuntimeClient{PrivateKey: f.client.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			mode := f.runningCopy()
			if !strings.HasPrefix(req.URL.Path, "/prepare-rsync-import/") || f.refusals[mode] == 0 {
				return f.serve(req)
			}
			f.refusals[mode]--
			f.refused++
			if gw, ok := f.served(); !ok || gw != f.from || f.sends["quiesce"] != 0 {
				t.Error("the user was paused while the copy was being retried", gw, f.sends)
			}
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusInternalServerError)
			_, _ = rec.WriteString(`{"error":"prepare-rsync-import failed"}`)
			return rec.Result(), nil
		})}
		return f
	}
	rolledBack := func(t *testing.T, f *fixture) {
		t.Helper()
		op := f.load()
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil {
			t.Fatal("the move did not end in a rollback", op.Status, op.Error, op.Steps)
		}
		if gw, ok := f.served(); !ok || gw != f.from || f.sends["quiesce"] != 0 || f.sends["unmount-"+f.to] != 1 {
			t.Fatal("the user did not stay on the source with the target copy released", gw, f.sends)
		}
	}

	for i, tc := range []struct {
		name     string
		refusals map[string]int
	}{
		{"the key copy", map[string]int{"keys": 2}},
		{"the first data copy", map[string]int{"pre": 2}},
	} {
		t.Run("a move whose target refuses "+tc.name+" twice still finishes", func(t *testing.T) {
			f := setup(t, i+1, tc.refusals)
			f.drive(t, f.d, f.move("fleet", target), time.Hour)
			if op := f.load(); op.Status != "succeeded" || f.refused != 2 {
				t.Fatal("the move did not finish", op.Status, op.Error, f.refused)
			}
			if gw, ok := f.served(); !ok || gw != f.to {
				t.Fatal("the user is not served by the target", gw)
			}
		})
	}

	t.Run("a move whose target keeps refusing stops after four tries", func(t *testing.T) {
		f := setup(t, 3, map[string]int{"pre": 100})
		f.drive(t, f.d, f.move("fleet", target), time.Hour)
		rolledBack(t, f)
		if f.refused != 4 {
			t.Fatal("unexpected number of tries", f.refused)
		}
	})

	t.Run("a move whose target cannot be reached for the retry stops too", func(t *testing.T) {
		f := setup(t, 4, map[string]int{"keys": 1})
		sm := f.move("fleet", target)
		sm.Worker.Recover = func(_ context.Context, _ platformstate.MigrationTransferTask, _ surge.SurgePod) error {
			return errors.New("target health unavailable")
		}
		f.drive(t, f.d, sm, time.Hour)
		rolledBack(t, f)
	})
}

func (a *isolatedActivation) runningCopy() string {
	op := a.load()
	switch last := op.Steps[len(op.Steps)-1].(map[string]any); last["name"] {
	case "keys-sync-state":
		return "keys"
	case "pre-sync-state":
		return "pre"
	default:
		return ""
	}
}
