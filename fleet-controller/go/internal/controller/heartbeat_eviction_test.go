package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// Reuse the actual return transaction, then simulate a stale mounted marker.
func testDepartedOwner(t *testing.T, db *platformstate.Store, a platformstate.GatewayAssignment, from, opID string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	probes, calls := 0, 0
	var incoming []string
	client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		var out map[string]any
		switch req.URL.Path {
		case "/health":
			out = map[string]any{"status": "ready", "podUid": "pod"}
		case "/surge-ready":
			out = map[string]any{"openclawUp": true, "handoffReleased": true}
		case heartbeat.FleetStatePath + "/" + from:
			probes++
			out = map[string]any{"gatewayId": from, "podUid": "pod", "status": "ready", "version": "v1", "customers": []string{a.Slug}, "migratingIn": incoming}
		case "/unmount/" + from:
			calls++
			if req.Header.Get(heartbeat.SignatureHeader) == "" || json.NewDecoder(req.Body).Decode(&out) != nil || len(out) != 2 || out["migrationId"] != "mig-"+opID || out["slug"] != a.Slug {
				t.Error("expected only signed source migration ID and departing slug")
				return nil, errors.New("invalid request")
			}
			out["unmounted"] = true
		default:
			return nil, errors.New("unexpected request")
		}
		rec := httptest.NewRecorder()
		err := json.NewEncoder(rec).Encode(out)
		return rec.Result(), err
	})}
	d := deploymentReconciler{store: db, namespace: "fixture", now: time.Now, k8s: kube.NewClient("fixture", &sharedCleanupPod{gatewayID: from}), surge: client}
	deps := d.heartbeatDeps(nil)
	list := deps.ListGatewayIDs
	deps.ListGatewayIDs = func(ctx context.Context) ([]string, error) {
		ids, err := list(ctx)
		if err != nil || !slices.Contains(ids, from) {
			return nil, errors.New("fixture source unavailable")
		}
		return []string{from}, nil
	}
	deps.FetchFleetState = func(context.Context, string) (*heartbeat.GatewayFleetState, error) {
		return &heartbeat.GatewayFleetState{Status: "ready", Users: []string{a.Slug}}, nil
	}
	p := heartbeat.NewPoller(deps)
	poll := func() { check(p.PollOnce(ctx)); p.WaitBackgroundEvictions() }
	poll()
	if owned, err := deps.OwnsEviction(ctx, a.GatewayID); err != nil || owned || probes != 0 {
		t.Fatal("shared ownership or premature eviction")
	}
	incoming = []string{a.Slug}
	poll()
	if probes != 1 || calls != 0 {
		t.Fatalf("inbound migration must block eviction: probes=%d calls=%d", probes, calls)
	}
	incoming = nil
	// A newly started target migration or reassignment between observation
	// and dispatch must suppress the old source unmount.
	pending, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 500, "createdBy": "fixture", "gatewayId": from, "inputUid": a.UID, "input": map[string]any{"uid": a.UID, "userSlug": a.Slug, "fromGatewayId": a.GatewayID, "toGatewayId": from}, "steps": []any{}})
	check(err)
	poll()
	poll()
	if probes != 1 {
		t.Fatal("live target migration queried for eviction")
	}
	check(deps.EvictSlug(ctx, from, a.Slug))
	if calls != 0 {
		t.Fatal("live migration allowed eviction")
	}
	check(db.Journal.PatchOperation(ctx, pending, map[string]any{"status": "failed", "completedAt": 501}, nil))
	move := func(old, next string) error {
		return db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.reassign"}, func(tx *platformstate.Store) error {
			b := a
			b.GatewayID = next
			if err := tx.Gateways.DeleteAssignment(ctx, old, a.UID, nil); err != nil {
				return err
			}
			if err := tx.Gateways.CreateAssignment(ctx, b); err != nil {
				return err
			}
			return tx.Users.Patch(ctx, a.UID, map[string]any{"gateway": map[string]any{"gatewayId": next}}, nil)
		})
	}
	check(move(a.GatewayID, from))
	check(deps.EvictSlug(ctx, from, a.Slug))
	check(move(from, a.GatewayID))
	check(db.Gateways.PatchAssignment(ctx, a.GatewayID, a.UID, map[string]any{"epoch": a.Epoch + 1}, nil))
	check(deps.EvictSlug(ctx, from, a.Slug))
	check(db.Gateways.PatchAssignment(ctx, a.GatewayID, a.UID, map[string]any{"epoch": a.Epoch}, nil))
	check(db.Gateways.PatchAssignment(ctx, a.GatewayID, a.UID, map[string]any{"state": "quiescing"}, nil))
	check(deps.EvictSlug(ctx, from, a.Slug))
	check(db.Gateways.PatchAssignment(ctx, a.GatewayID, a.UID, map[string]any{"state": "serving"}, nil))
	poll()
	if calls != 0 {
		t.Fatal("stale or incomplete evidence triggered eviction")
	}
	poll()
	if calls != 1 {
		t.Fatalf("expected one guarded unmount, got %d", calls)
	}
}
