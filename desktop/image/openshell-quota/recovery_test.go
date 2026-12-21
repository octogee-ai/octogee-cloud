package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestUncertainCreateSurvivesRestart(t *testing.T) {
	cfg := testConfig(t)
	path := filepath.Join(cfg.stateDir, "pending.json")
	tr := newFakeDockerTransport()
	calls := 0
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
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
