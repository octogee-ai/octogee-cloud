package adminapi

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestFleetPlacementChangesFromSQLRows(t *testing.T) {
	type row = map[string]any
	clock := time.UnixMilli(1_000_000)
	runtime := func(status string, age int64, mounted ...any) row {
		at := clock.UnixMilli() - age
		return row{"gateway_id": "dst", "heartbeat": row{"lastHeartbeatAt": float64(at), "mountedCustomers": mounted, "status": "ready"}, "kubernetes": row{"status": status, "observedAt": at}}
	}
	gw := func(status string, latest int32) row {
		return row{"gateway_id": "src", "desired_status": status, "latest_release": latest}
	}
	watches := newFakeWatchClient()
	watches.records["gateways"] = []row{gw("running", 1)}
	watches.records["fleetRegistry"] = []row{runtime("ready", 0, "a", "b")}
	watches.records["assignments"] = []row{{"gateway_id": "src", "uid": "u", "state": "serving"}, {"gateway_id": "dst", "uid": "u", "state": "staging"}}
	watches.records["builders"] = []row{{"uid": "u", "provisioning_status": "complete"}}
	h := NewFleetEventHub(nil, watches, time.Minute, nil, func() time.Time { return clock })
	events, stop := h.Subscribe()
	defer h.Close()
	defer stop()
	next := func() FleetEvent {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-time.After(2 * time.Second):
			t.Fatal("missing fleet event")
			return FleetEvent{}
		}
	}
	for range 6 {
		if ev := next(); ev.Kind != "placement-reset" {
			t.Fatal(ev)
		}
	}
	change := func(agg, key string, r row, want bool) {
		t.Helper()
		kind := platformstate.WatchChangeModified
		if r == nil {
			kind = platformstate.WatchChangeRemoved
		}
		watches.pushChange(agg, platformstate.WatchChange{Type: kind, Key: key, Record: r})
		ev := next()
		if ev.Kind != "changed" || ev.Placement != want || ev.PlacementOnly != (agg == "assignments") {
			t.Errorf("%s %s want placement=%t, got %+v", agg, key, want, ev)
		}
	}
	change("gateways", "src", gw("running", 1), false)
	change("gateways", "src", gw("draining", 1), true)
	change("gateways", "src", gw("draining", 2), true)
	change("gateways", "src", nil, true)
	change("assignments", "src/u", watches.records["assignments"][0], false)
	change("assignments", "dst/u", nil, true)
	change("assignments", "src/u", nil, true)
	change("builders", "u", row{"uid": "u", "provisioning_status": "complete", "gateway_id": "src"}, true)
	change("builders", "u", row{"uid": "u", "provisioning_status": "complete", "gateway_id": "src", "activation_lease": row{"generation": 1.0, "status": "requested"}}, true)
	for _, status := range []string{"complete", "provisioning", "complete"} {
		change("builders", "u", row{"uid": "u", "provisioning_status": "complete", "gateway_id": "src", "activation_lease": row{"generation": 1.0, "status": "requested"}, "openclaw_status": status}, true)
	}
	change("fleetRegistry", "dst", runtime("ready", 120000, "b", "a"), false)
	change("fleetRegistry", "dst", runtime("ready", 180001, "b", "a"), true)
	change("fleetRegistry", "dst", runtime("ready", 0, "b", "a"), true)
	change("fleetRegistry", "dst", runtime("starting", 0, "b", "a"), true)
	change("fleetRegistry", "dst", runtime("ready", 0, "b", "a"), true)
	change("fleetRegistry", "dst", runtime("ready", 0, "b"), true)
	for _, source := range []string{"continuous-placement-policy", "builder-activation-lease"} {
		move := row{"id": "op", "kind": "migrate-user", "input": row{"source": source}, "status": "running"}
		change("operations", "op", move, true)
		move["source_recovery_requested_at"] = int64(1100)
		change("operations", "op", move, true)
		change("operations", "op", nil, true)
	}
	warm := func(phase string) row {
		return row{"id": "warm", "kind": "prewarm-gateway", "status": "running", "output": row{"prewarmState": phase}}
	}
	change("operations", "warm", warm("booting"), false)
	change("operations", "warm", warm("repairing"), false)
	change("operations", "warm", warm("handoff"), true)
	change("operations", "warm", warm("demand-won"), true)
	change("operations", "warm", warm("handoff"), true)
	change("operations", "warm", nil, true)
}

func TestFleetPlacementChangesOnEphemeralWriterExclusionAndPodLoss(t *testing.T) {
	type row = map[string]any
	clock := time.UnixMilli(2_000_000)
	watches := newFakeWatchClient()
	watches.records["gateways"] = []row{
		{
			"gateway_id":       "gw-ephem",
			"desired_status":   "running",
			"desired_release":  1,
			"live_release":     1,
			"latest_release":   1,
			"ephemeral_writer": row{"podName": "pod-1", "podUid": "uid-1", "node": row{"providerId": "gce://p/z/n", "instanceId": "123"}},
		},
	}
	watches.records["fleetRegistry"] = []row{
		{
			"gateway_id": "gw-ephem",
			"heartbeat":  row{"lastHeartbeatAt": float64(clock.UnixMilli()), "status": "ready"},
			"kubernetes": row{
				"status":     "ready",
				"observedAt": clock.UnixMilli(),
				"pods": []any{
					row{"name": "pod-a", "uid": "uid-a", "phase": "Running", "ready": true},
					row{"name": "pod-b", "uid": "uid-b", "phase": "Running", "ready": true},
				},
			},
		},
	}
	h := NewFleetEventHub(nil, watches, time.Minute, nil, func() time.Time { return clock })
	events, stop := h.Subscribe()
	defer h.Close()
	defer stop()
	next := func() FleetEvent {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-time.After(2 * time.Second):
			t.Fatal("missing fleet event")
			return FleetEvent{}
		}
	}
	for range 6 {
		if ev := next(); ev.Kind != "placement-reset" {
			t.Fatal(ev)
		}
	}
	push := func(agg, key string, rec row, wantPlacement bool) {
		t.Helper()
		watches.pushChange(agg, platformstate.WatchChange{Type: platformstate.WatchChangeModified, Key: key, Record: rec})
		ev := next()
		if ev.Kind != "changed" || ev.Placement != wantPlacement {
			t.Fatalf("%s %s: got %+v, want placement=%t", agg, key, ev, wantPlacement)
		}
	}

	gw := row{
		"gateway_id":       "gw-ephem",
		"desired_status":   "running",
		"desired_release":  1,
		"live_release":     1,
		"latest_release":   1,
		"ephemeral_writer": row{"podName": "pod-1", "podUid": "uid-1", "node": row{"providerId": "gce://p/z/n", "instanceId": "123"}},
	}
	push("gateways", "gw-ephem", gw, false)

	gwExcluded := row{
		"gateway_id":       "gw-ephem",
		"desired_status":   "running",
		"desired_release":  1,
		"live_release":     1,
		"latest_release":   1,
		"ephemeral_writer": row{"podName": "pod-1", "podUid": "uid-1", "node": row{"providerId": "gce://p/z/n", "instanceId": "123"}, "exclusion": row{"at": clock.UnixMilli(), "method": "compute-instance-gone"}},
	}
	push("gateways", "gw-ephem", gwExcluded, true)

	gwFlushed := row{
		"gateway_id":          "gw-ephem",
		"desired_status":      "running",
		"desired_release":     1,
		"live_release":        1,
		"latest_release":      1,
		"ephemeral_writer":    gwExcluded["ephemeral_writer"],
		"last_pre_stop_flush": row{"at": clock.UnixMilli(), "ok": true},
	}
	push("gateways", "gw-ephem", gwFlushed, true)

	push("fleetRegistry", "gw-ephem", row{
		"gateway_id": "gw-ephem",
		"heartbeat":  row{"lastHeartbeatAt": float64(clock.UnixMilli()), "status": "ready"},
		"kubernetes": row{
			"status":     "ready",
			"observedAt": clock.UnixMilli() + 5000,
			"pods": []any{
				row{"name": "pod-b", "uid": "uid-b", "phase": "Running", "ready": true},
				row{"name": "pod-a", "uid": "uid-a", "phase": "Running", "ready": true},
			},
		},
	}, false)

	push("fleetRegistry", "gw-ephem", row{
		"gateway_id": "gw-ephem",
		"heartbeat":  row{"lastHeartbeatAt": float64(clock.UnixMilli()), "status": "ready"},
		"kubernetes": row{
			"status":     "ready",
			"observedAt": clock.UnixMilli() + 6000,
			"pods": []any{
				row{"name": "pod-a", "uid": "uid-a", "phase": "Running", "ready": true},
			},
		},
	}, true)

	push("fleetRegistry", "gw-ephem", row{
		"gateway_id": "gw-ephem",
		"heartbeat":  row{"lastHeartbeatAt": float64(clock.UnixMilli()), "status": "ready"},
		"kubernetes": row{
			"status":     "ready",
			"observedAt": clock.UnixMilli() + 7000,
			"pods": []any{
				row{"name": "pod-a", "uid": "uid-a", "phase": "Failed", "ready": false},
			},
		},
	}, true)
}

func TestFleetEmitDuringClose(t *testing.T) {
	h := NewFleetEventHub(nil, newFakeWatchClient(), time.Minute, nil, nil)
	_, stop := h.Subscribe()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			h.emit(FleetEvent{Kind: "changed"})
		}
	})
	for range 100 {
		_, cancel := h.Subscribe()
		cancel()
	}
	stop()
	h.Close()
	wg.Wait()
}

func TestLoopWakeupMiddlewareRoutesWriteTriggers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		target string
		status int
		want   []string
	}{
		{name: "allocate wakes reconcile and operations", method: http.MethodPost, target: "/users/u1/isolated-gateway/allocate", status: http.StatusOK, want: []string{"convergence-reconcile", "journal-operations"}},
		{name: "placement migration wakes operations", method: http.MethodPost, target: "/users/u1/placement-migrations", status: http.StatusAccepted, want: []string{"journal-operations"}},
		{name: "dryRun does not wake", method: http.MethodPost, target: "/users/u1/placement-migrations?dryRun=true", status: http.StatusOK, want: nil},
		{name: "GET does not wake", method: http.MethodGet, target: "/gateways", status: http.StatusOK, want: nil},
		{name: "conflict does not wake", method: http.MethodPost, target: "/users/u1/isolated-gateway/allocate", status: http.StatusConflict, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var woken []string
			h := withLoopWakeup(func(name string) { woken = append(woken, name) }, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			req := httptest.NewRequest(tc.method, tc.target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if !slices.Equal(woken, tc.want) {
				t.Fatalf("woken=%v want=%v", woken, tc.want)
			}
		})
	}
}
