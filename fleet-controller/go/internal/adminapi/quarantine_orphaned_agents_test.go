package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestHandleQuarantineOrphanedAgentsValidationAndUnavailable(t *testing.T) {
	srv := NewServer(ServerDeps{
		InternalServiceKey: "fixture",
		Now:                func() time.Time { return time.UnixMilli(1000) },
	}).Handler()

	send := func(path, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/admin"+path, strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: status %d want %d: %s", path, body, rec.Code, want, rec.Body.String())
		}
	}

	send("/isolated-gateways/gw-iso/quarantine-orphaned-agents", `{"unexpected":true}`, http.StatusBadRequest)
	send("/isolated-gateways/gw-iso/quarantine-orphaned-agents", `{"operationId":123}`, http.StatusBadRequest)
	send("/isolated-gateways/gw-iso/quarantine-orphaned-agents", `{"operationId":"bad/id"}`, http.StatusBadRequest)
	send("/isolated-gateways/gw-iso/quarantine-orphaned-agents", `{}`, http.StatusServiceUnavailable)
}

func TestPostgresQuarantineOrphanedAgents(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	const shared, iso, uid, slug = "shared-qorph-src", "qorph-m-89a8471b", "u-admin-qorph", "qorph"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": shared, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: shared, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": shared, "gatewayAssignedAt": 2}}, nil))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": iso, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug}))
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": iso, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "provisioning", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{}, "vm": map[string]any{"status": "RUNNING", "instanceId": "42", "internalIp": "10.0.0.5"}}))

	var lastReq QuarantineOrphanedAgentsRequest
	var rpcErr error
	var rpcReply map[string]any
	srv := NewServer(ServerDeps{
		Store:              db,
		InternalServiceKey: "fixture",
		Now:                func() time.Time { return time.UnixMilli(5000) },
		QuarantineOrphanedAgentsRPC: func(_ context.Context, req QuarantineOrphanedAgentsRequest) (map[string]any, error) {
			lastReq = req
			if rpcErr != nil {
				return nil, rpcErr
			}
			return rpcReply, nil
		},
	}).Handler()

	send := func(suffix, body string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/admin/isolated-gateways/"+iso+"/quarantine-orphaned-agents"+suffix, strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: status %d want %d: %s", suffix, body, rec.Code, want, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	// Dry-run dispatches with DryRun=true and includes wouldQuarantine in the plan.
	rpcReply = map[string]any{"dryRun": true, "wouldQuarantine": []string{"octogee-qorph-coach"}}
	out := send("?dryRun=true", `{"operationId":"op-q-1"}`, http.StatusOK)
	if !lastReq.DryRun || lastReq.TargetPodUID != "octogee-gateway-qorph-m-89a8471b-vm-42" || lastReq.OperationID != "op-q-1" || out["dryRun"] != true {
		t.Fatalf("unexpected dry-run request/response: req=%+v out=%v", lastReq, out)
	}

	// Apply dispatches with DryRun=false and returns quarantined result.
	rpcReply = map[string]any{"quarantined": []string{"octogee-qorph-coach"}, "quarantineDir": ".migration-publications/qorph/quarantined-orphaned-agents-op-q-2"}
	out = send("", `{"operationId":"op-q-2"}`, http.StatusOK)
	if lastReq.DryRun || out["gatewayId"] != iso || out["operationId"] != "op-q-2" {
		t.Fatalf("unexpected apply request/response: req=%+v out=%v", lastReq, out)
	}

	// RPC failure maps to 409.
	rpcErr = errors.New("prelaunch anchors directory still exists")
	send("", `{"operationId":"op-q-3"}`, http.StatusConflict)
	rpcErr = nil

	// Active fence blocks with 409.
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"id": "m1"}, "absent"))
	send("", `{"operationId":"op-q-4"}`, http.StatusConflict)
	check(db.Users.SetFence(ctx, uid, "migration", platformstate.Clear, nil))

	// Active assignment on isolated gateway blocks with 409.
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: iso, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 1, UpdatedAt: 1}))
	send("", `{"operationId":"op-q-5"}`, http.StatusConflict)
}
