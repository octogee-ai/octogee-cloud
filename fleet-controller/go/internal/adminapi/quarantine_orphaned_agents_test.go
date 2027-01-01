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
		Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil),
		Now:      func() time.Time { return time.UnixMilli(1000) },
	}).Handler()

	send := func(path, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/admin"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture")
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
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 5000}
	db := f.db

	const shared, iso, uid, slug, vmID = "shared-qorphsrc", "qorph-m-89a8471b", "u-admin-qorph", "qorph", "9942001"
	f.root(shared, nil)
	f.user(uid, slug, shared, nil)
	f.isolated(iso, uid, slug, nil)
	f.check(f.db.FleetRegistry.Create(ctx, placementRow{"gatewayId": iso, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "provisioning", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": placementRow{}, "vm": placementRow{"status": "RUNNING", "instanceId": vmID, "internalIp": "10.0.0.5"}}))

	var lastReq QuarantineOrphanedAgentsRequest
	var rpcErr error
	var rpcReply map[string]any
	srv := NewServer(ServerDeps{
		Store:    db,
		Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil),
		Now:      func() time.Time { return time.UnixMilli(5000) },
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
		req.Header.Set("Authorization", "Bearer fixture")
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
	if !lastReq.DryRun || lastReq.TargetPodUID != "octogee-gateway-qorph-m-89a8471b-vm-9942001" || lastReq.OperationID != "op-q-1" || out["dryRun"] != true {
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
	f.check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"id": "m1"}, "absent"))
	send("", `{"operationId":"op-q-4"}`, http.StatusConflict)
	f.check(db.Users.SetFence(ctx, uid, "migration", platformstate.Clear, nil))

	// Active assignment on isolated gateway blocks with 409.
	f.assignment(iso, uid, slug, "serving", 2)
	send("", `{"operationId":"op-q-5"}`, http.StatusConflict)
}
