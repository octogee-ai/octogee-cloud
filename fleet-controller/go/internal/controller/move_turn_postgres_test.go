package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSharedMovesPauseUsersOnlyWhenTheyLeaveNext(t *testing.T) {
	t.Parallel()
	target := isolatedPod("dst", "10.0.0.2")
	type mover struct {
		*isolatedActivation
		sm       migration.SharedMove
		removing chan struct{}
		release  chan struct{}
		done     chan error
		busy     bool
	}
	setup := func(t *testing.T, sources ...string) ([]*mover, *deploymentReconciler, func(time.Duration)) {
		db, closeStore := openWakeTestStore(t)
		t.Cleanup(closeStore)
		suffix := fixtureSuffix()
		seeded := map[string]bool{}
		clock := time.Now()
		var movers []*mover
		for i, source := range sources {
			from, to := "shared-"+source+suffix, "shared-z"+suffix
			for _, id := range []string{from, to} {
				if !seeded[id] {
					seedSharedGateways(t, db, id)
					seeded[id] = true
				}
			}
			f := &mover{isolatedActivation: newMoveBetween(t, db, i+1, from, to), removing: make(chan struct{}), release: make(chan struct{})}
			f.clock = clock
			f.client = &surge.SurgeRuntimeClient{PrivateKey: f.client.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				req.Body = io.NopCloser(strings.NewReader(string(raw)))
				if strings.HasPrefix(req.URL.Path, "/push-rsync-state/") && strings.Contains(string(raw), `"final"`) {
					close(f.removing)
					<-f.release
				}
				if f.busy && strings.HasPrefix(req.URL.Path, "/quiesce/") {
					rec := httptest.NewRecorder()
					err := json.NewEncoder(rec).Encode(map[string]any{"slug": f.slug, "migrationId": "mig-" + f.id, "drained": false, "runningCount": 1})
					return rec.Result(), err
				}
				return f.serve(req)
			})}
			f.sm = f.move("fleet", target)
			movers = append(movers, f)
		}
		return movers, &deploymentReconciler{store: db, now: func() time.Time { return clock }}, func(d time.Duration) {
			clock = clock.Add(d)
			for _, f := range movers {
				f.clock = clock
			}
		}
	}
	start := func(t *testing.T, d *deploymentReconciler, f *mover) {
		done, ended := make(chan error, 1), make(chan struct{})
		f.done = done
		go func() {
			defer close(ended)
			done <- f.tick(d, f.sm)
		}()
		t.Cleanup(func() {
			select {
			case <-f.release:
			default:
				close(f.release)
			}
			<-ended
		})
	}
	leave := func(t *testing.T, d *deploymentReconciler, f *mover) {
		t.Helper()
		start(t, d, f)
		select {
		case <-f.removing:
		case err := <-f.done:
			t.Fatal("the user was not taken off the source", err, f.load().Steps)
		case <-time.After(30 * time.Second):
			t.Fatal("the user's removal did not start")
		}
	}
	finish := func(t *testing.T, f *mover) {
		t.Helper()
		select {
		case <-f.release:
		default:
			close(f.release)
		}
		f.check(<-f.done)
		if op := f.load(); op.Status != "succeeded" {
			t.Fatal("the move did not finish", op.Status, op.Steps)
		}
		if gw, ok := f.served(); !ok || gw != f.to {
			t.Fatal("the user is not served by the target", gw)
		}
	}
	waits := func(t *testing.T, d *deploymentReconciler, f *mover) {
		t.Helper()
		start(t, d, f)
		select {
		case err := <-f.done:
			f.check(err)
		case <-f.removing:
			t.Fatal("the user was taken off the source too early")
		}
		if gw, ok := f.served(); !ok || gw != f.from || f.sends["quiesce"] != 0 {
			t.Fatal("the user was paused too early", gw, f.sends)
		}
		if op := f.load(); op.Status != "running" || len(op.AttemptHistory) != 0 || op.Output["retryCount"] != nil {
			t.Fatal("waiting counted as a failure", op.Status, op.Output)
		}
	}

	t.Run("one user leaves, one is next and the others keep working", func(t *testing.T) {
		m, d, pass := setup(t, "a", "a", "a", "a")
		leave(t, d, m[0])
		leave(t, d, m[1])
		waits(t, d, m[2])
		pass(time.Second)
		waits(t, d, m[3])
		finish(t, m[0])
		pass(10 * time.Second)
		waits(t, d, m[3])
		leave(t, d, m[2])
		finish(t, m[1])
		pass(10 * time.Second)
		leave(t, d, m[3])
		finish(t, m[2])
		finish(t, m[3])
	})

	t.Run("users keep their turn through a long wait", func(t *testing.T) {
		m, d, pass := setup(t, "a", "a", "a", "a", "a", "a")
		leave(t, d, m[0])
		leave(t, d, m[1])
		for _, f := range m[2:5] {
			waits(t, d, f)
			pass(time.Second)
		}
		pass(3 * time.Minute)
		finish(t, m[0])
		waits(t, d, m[4])
		waits(t, d, m[3])
		leave(t, d, m[2])
		pass(3 * time.Minute)
		finish(t, m[1])
		waits(t, d, m[5])
		waits(t, d, m[4])
		leave(t, d, m[3])
		finish(t, m[2])
		pass(10 * time.Second)
		waits(t, d, m[5])
		leave(t, d, m[4])
		finish(t, m[3])
		finish(t, m[4])
	})

	t.Run("a user on another gateway does not wait", func(t *testing.T) {
		m, d, _ := setup(t, "a", "a", "b")
		leave(t, d, m[0])
		leave(t, d, m[1])
		leave(t, d, m[2])
	})

	t.Run("removals that hang do not hold the others for good", func(t *testing.T) {
		m, d, pass := setup(t, "a", "a", "a")
		leave(t, d, m[0])
		leave(t, d, m[1])
		waits(t, d, m[2])
		pass(6 * time.Minute)
		leave(t, d, m[2])
	})

	t.Run("a user who is still busy does not hold the others", func(t *testing.T) {
		m, d, pass := setup(t, "a", "a")
		m[0].busy = true
		m[0].check(m[0].tick(d, m[0].sm))
		if gw, ok := m[0].served(); !ok || gw != m[0].from {
			t.Fatal("the busy user was interrupted", gw)
		}
		pass(time.Second)
		leave(t, d, m[1])
		finish(t, m[1])
	})

	t.Run("a waiting move can be cancelled", func(t *testing.T) {
		m, d, pass := setup(t, "a", "a", "a")
		leave(t, d, m[0])
		leave(t, d, m[1])
		waits(t, d, m[2])
		m[2].cancel(t, map[string][]string{m[2].from: {"src"}, m[2].to: {"dst"}}, http.StatusAccepted)
		pass(10 * time.Second)
		m[2].check(m[2].tick(d, m[2].sm))
		if gw, ok := m[2].served(); !ok || gw != m[2].from || m[2].load().Status != "failed" {
			t.Fatal("the cancelled user did not stay on the source", gw, m[2].load().Status)
		}
	})
}
