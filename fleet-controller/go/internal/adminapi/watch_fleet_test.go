package adminapi

import (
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
