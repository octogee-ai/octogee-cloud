package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUncertainCreateSurvivesRestart(t *testing.T) {
	cfg := testConfig(t)
	path := filepath.Join(cfg.stateDir, "pending.json")
	tr := newFakeDockerTransport()
	calls := 0
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			if err := checkReservation(cfg.stateDir); err != nil {
				t.Fatalf("reported in-flight create as stale: %v", err)
			}
			var got pending
			b, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(b, &got) != nil || got != (pending{builder, "first"}) {
				t.Fatalf("missing identity before create: %v %s", err, b)
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	// Reconstruct the quota handler for every request.
	run := func(r *http.Request, status int) {
		t.Helper()
		expectResult(t, newHandler(upstream, func() error { return nil }, tr, cfg), r, status)
	}
	run(createRequest(builderName, driverLabels(builder, "first")), 502)
	run(createRequest(sharedName, driverLabels(shared, "second")), 503)
	run(createRequest(builderName+"-supervisor", helperLabels("supervisor")), 201)
	run(httptest.NewRequest("DELETE", "/containers/first", nil), 201)
	run(createRequest(sharedName, driverLabels(shared, "second")), 503)
	if calls != 3 {
		t.Fatal("unexpected calls", calls)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run(createRequest(sharedName, driverLabels(shared, "second")), 201)
	if err := checkReservation(cfg.stateDir); err != nil {
		t.Fatalf("healthy after reconciliation: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("completed reservation remained")
	}
}

func TestReservationFailures(t *testing.T) {
	cfg := testConfig(t)
	run := func(status int) {
		t.Helper()
		h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status == 503 {
				t.Fatal("forwarded create without a reservation")
			}
			w.WriteHeader(status)
		}), func() error { return nil }, newFakeDockerTransport(), cfg)
		expectResult(t, h, createRequest(builderName, driverLabels(builder, "new")), status)
	}
	for _, status := range []int{400, 404, 409, 201} {
		run(status)
	}
	if err := os.WriteFile(filepath.Join(cfg.stateDir, "pending.json"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run(503)
	cfg.stateDir = filepath.Join(cfg.stateDir, "absent")
	run(503)
}

func TestCreateCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		cancel()
		if r.Context().Err() != nil {
			t.Fatal("client canceled outstanding Docker request")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("missing Docker timeout")
		}
		w.WriteHeader(201)
	}), func() error { return nil }, newFakeDockerTransport(), testConfig(t))
	makeRequest := func() *http.Request { return createRequest(builderName, driverLabels(builder, "new")) }
	expectResult(t, h, makeRequest().WithContext(ctx), 201)
	h.ServeHTTP(httptest.NewRecorder(), makeRequest().WithContext(ctx))
	if calls != 1 {
		t.Fatal("forwarded a canceled request")
	}
	expectResult(t, h, makeRequest(), 201)
}

func TestAmbiguousDockerRepliesAlert(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		want int
	}{
		{"docker500", 500, 500}, {"docker502", 502, 502}, {"response timeout", 0, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			var logs bytes.Buffer
			logger := reservationLog
			original := logger.Writer()
			logger.SetOutput(&logs)
			defer logger.SetOutput(original)

			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				if tc.code == 0 {
					<-release
					return
				}
				w.WriteHeader(tc.code)
			}))
			defer server.Close()
			defer close(release)
			target, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(target)
			proxy.ErrorLog = log.New(io.Discard, "", 0)
			if tc.code == 0 {
				proxy.Transport = &http.Transport{ResponseHeaderTimeout: 100 * time.Millisecond}
			}
			tr := newFakeDockerTransport()
			h := newHandler(proxy, func() error { return nil }, tr, cfg)
			expectResult(t, h, createRequest(builderName, driverLabels(builder, "uncertain")), tc.want)
			if !strings.Contains(logs.String(), "<3>openshell_quota_reservation") || !strings.Contains(logs.String(), fmt.Sprintf("HTTP %d", tc.want)) {
				t.Fatalf("missing journal alert: %q", logs.String())
			}
			if err := checkReservation(cfg.stateDir); err == nil {
				t.Fatal("health check missed unresolved reservation")
			}
			logs.Reset()
			expectResult(t, h, createRequest(sharedName, driverLabels(shared, "other")), 503)
			if !strings.HasPrefix(logs.String(), "<3>openshell_quota_reservation") || !strings.Contains(logs.String(), "pending.json") {
				t.Fatalf("missing stale reservation alert: %q", logs.String())
			}
		})
	}
}

func TestReconcileReservationClearsOrphanAndPreservesActive(t *testing.T) {
	t.Run("clears orphan when no matching container exists", func(t *testing.T) {
		cfg := testConfig(t)
		marker, err := beginCreate(cfg.stateDir, pending{Workspace: shared, Sandbox: "sbx-gone"})
		if err != nil {
			t.Fatal(err)
		}
		marker.parent.Close()

		tr := newFakeDockerTransport()
		// A different workspace's pending marker must not be cleared by scoped purge.
		cleared, err := reconcileReservation(tr, cfg.stateDir, "ocw-0123456789abcde")
		if err != nil || cleared {
			t.Fatalf("scoped reconcile touched wrong workspace: cleared=%v err=%v", cleared, err)
		}
		if err := checkReservation(cfg.stateDir); err == nil {
			t.Fatal("expected pending reservation for other workspace to remain")
		}

		// Matching workspace with no container clears cleanly.
		cleared, err = reconcileReservation(tr, cfg.stateDir, shared)
		if err != nil || !cleared {
			t.Fatalf("expected orphaned reservation to clear: cleared=%v err=%v", cleared, err)
		}
		if err := checkReservation(cfg.stateDir); err != nil {
			t.Fatalf("expected clean state after reconcile: %v", err)
		}
	})

	t.Run("keeps reservation while matching container exists in Docker", func(t *testing.T) {
		cfg := testConfig(t)
		marker, err := beginCreate(cfg.stateDir, pending{Workspace: shared, Sandbox: "sbx-live"})
		if err != nil {
			t.Fatal(err)
		}
		marker.parent.Close()

		tr := newFakeDockerTransport()
		tr.containers["live"] = &fakeContainer{
			id: "live", name: sharedName, state: "created", cgroupParent: slice,
			labels: driverLabels(shared, "sbx-live"),
		}
		cleared, err := reconcileReservation(tr, cfg.stateDir, "")
		if err == nil || cleared {
			t.Fatalf("expected reservation to stay while container exists: cleared=%v err=%v", cleared, err)
		}
		if err := checkReservation(cfg.stateDir); err == nil {
			t.Fatal("expected pending marker to remain while container exists")
		}
	})

	t.Run("never clears while exclusive lock is held by an in-flight create", func(t *testing.T) {
		cfg := testConfig(t)
		marker, err := beginCreate(cfg.stateDir, pending{Workspace: shared, Sandbox: "sbx-inflight"})
		if err != nil {
			t.Fatal(err)
		}
		defer marker.parent.Close()

		cleared, err := reconcileReservation(newFakeDockerTransport(), cfg.stateDir, "")
		if err != nil || cleared {
			t.Fatalf("expected locked reservation to be left untouched: cleared=%v err=%v", cleared, err)
		}
	})

	t.Run("purge-all clears corrupt marker only when slice is empty", func(t *testing.T) {
		cfg := testConfig(t)
		if err := os.WriteFile(filepath.Join(cfg.stateDir, markerName), nil, 0600); err != nil {
			t.Fatal(err)
		}
		tr := newFakeDockerTransport()
		tr.containers["c1"] = &fakeContainer{
			id: "c1", name: sharedName, state: "running", cgroupParent: slice,
			labels: driverLabels(shared, "sbx-1"),
		}
		if cleared, err := reconcileReservation(tr, cfg.stateDir, ""); err == nil || cleared {
			t.Fatalf("expected corrupt marker to remain while slice container exists: cleared=%v err=%v", cleared, err)
		}
		delete(tr.containers, "c1")
		if cleared, err := reconcileReservation(tr, cfg.stateDir, shared); err != nil || cleared {
			t.Fatalf("scoped reconcile must not clear corrupt marker: cleared=%v err=%v", cleared, err)
		}
		if cleared, err := reconcileReservation(tr, cfg.stateDir, ""); err != nil || !cleared {
			t.Fatalf("expected purge-all reconcile to clear corrupt marker on empty slice: cleared=%v err=%v", cleared, err)
		}
		if err := checkReservation(cfg.stateDir); err != nil {
			t.Fatalf("expected healthy state after corrupt marker cleared: %v", err)
		}
	})

	t.Run("strips leading slash from container name when inspecting for corrupt marker", func(t *testing.T) {
		cfg := testConfig(t)
		if err := os.WriteFile(filepath.Join(cfg.stateDir, markerName), nil, 0600); err != nil {
			t.Fatal(err)
		}
		tr := newFakeDockerTransport()
		tr.containers["host"] = &fakeContainer{
			id: "", name: "host-gw", state: "running", cgroupParent: "system.slice",
		}
		cleared, err := reconcileReservation(tr, cfg.stateDir, "")
		if err != nil || !cleared {
			t.Fatalf("expected leading-slash container name to be inspected cleanly: cleared=%v err=%v", cleared, err)
		}
	})
}
