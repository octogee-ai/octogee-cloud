package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

func TestPostgresWakeCoach(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id, slug = "gw-wake", "alice"
	seedWakeGateway(t, db, id, "isolated", 1, "running")
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u", CreatedAt: 1}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "wake.assign"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: "u", Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, "u", map[string]any{"slug": slug, "gateway": map[string]any{"gatewayId": id}}, nil)
	}))
	seen := make(chan string, 2)
	replies := make(chan any, 1)
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		probe, _ := body["wakeCoachSlug"].(string)
		seen <- probe
		result := map[string]any{"status": "ready", "customers": []string{slug}, "gatewayId": id}
		at := <-replies
		if probe != "" && at != nil {
			result["coachConnectedAt"] = at
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}))
	defer guest.Close()
	now := time.Now()
	start := now.UnixMilli() - 10000
	rt := initialRegistry(id, 1)
	rt["lifecycle"] = "serving"
	rt["runtime"] = "gce-vm"
	rt["vm"] = map[string]any{"instanceName": "name", "internalIp": "127.0.0.1", "status": "RUNNING", "startedAt": start}
	rt["vmInstance"] = map[string]any{"builderSlug": slug, "replicas": 1, "ownerUid": "u"}
	check(db.FleetRegistry.Create(ctx, rt))
	d := deploymentReconciler{store: db, namespace: "fixture", now: func() time.Time { return now }, env: map[string]string{
		"FLEET_CONTROLLER_PRIVATE_KEY": testFleetPrivateKeyPEM(t), "FLEET_CONTROLLER_PORT": strings.TrimPrefix(guest.URL, "http://127.0.0.1:")}}
	deps := d.heartbeatDeps(nil)
	deps.EvictSlug = nil
	poller := heartbeat.NewPoller(deps)
	tick := func(at any, request string, want any) {
		t.Helper()
		replies <- at
		check(poller.PollOnce(ctx))
		select {
		case probe := <-seen:
			if probe != request {
				t.Errorf("got probe %q, want %q", probe, request)
			}
		default:
			t.Fatal("guest was not polled")
		}
		rec, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if rec.Heartbeat["status"] != "ready" || rec.Heartbeat["coachReadyForBoot"] != want {
			t.Errorf("unexpected heartbeat %+v, want boot %v", rec.Heartbeat, want)
		}
	}
	tick(nil, slug, nil) // Old guest.
	tick(0, slug, float64(0))
	tick(start-1, slug, float64(0))
	tick(now.UnixMilli()+15001, slug, float64(0))
	tick("invalid", slug, float64(0))
	tick(start, slug, float64(start))
	tick(nil, "", float64(start))
	// Two polls saw the same confirmed boot. An unmount must revoke the
	// receipt in either completion order, even across a version refresh.
	for _, refreshFirst := range []bool{false, true} {
		overlap := d.heartbeatDeps(nil)
		_, err := overlap.ListGatewayIDs(ctx)
		check(err)
		_, err = deps.ListGatewayIDs(ctx)
		check(err)
		refresh := func() {
			check(overlap.WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{
				Status: "ready", MountedCustomers: []string{slug}, HasAssignment: true, Version: "refreshed"}))
		}
		if refreshFirst {
			refresh()
		}
		check(deps.WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{Status: "ready", HasAssignment: true}))
		if !refreshFirst {
			refresh()
		}
		live, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if live.Heartbeat["coachReadyForBoot"] != float64(0) || len(live.Heartbeat["mountedCustomers"].([]any)) != 0 {
			t.Fatalf("overlapping refresh restored revoked readiness (refreshFirst=%v)", refreshFirst)
		}
		tick(start, slug, float64(start))
	}
	rt["vm"].(map[string]any)["startedAt"] = start + 1
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": rt["vm"]}, nil))
	tick(start, slug, float64(0))
	tick(start+1, slug, float64(start+1))
	// Simulate a delayed report from the old assignment arriving after
	// cutover on a running VM. A newer epoch must probe again.
	check(db.Gateways.PatchAssignment(ctx, id, "u", map[string]any{"epoch": 2}, nil))
	late := start + 1
	check(deps.WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{
		Status: "ready", MountedCustomers: []string{slug}, HasAssignment: true, CoachConnectedAt: &late}))
	tick(0, slug, float64(0))
	tick(start+1, slug, float64(start+1))
	// A return removes the owner. The empty VM must never wait on Coach.
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "wake.return"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.DeleteAssignment(ctx, id, "u", nil); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u", nil, nil)
	}))
	tick(nil, "", nil)
	tick(nil, "", nil)
}
