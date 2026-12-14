package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type retiringGateway struct {
	mockKubeTransport
	helm.LoggingRunner
	attempts, removed int
}

func (r *retiringGateway) RemoveInstance(_ context.Context, ns, id string) error {
	if ns != "fixture" || id != "shared-retire" {
		return errors.New("incorrect retirement scope")
	}
	r.attempts++
	if r.attempts == 1 {
		return errors.New("temporary uninstall interruption")
	}
	return nil
}
func (r *retiringGateway) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if strings.Contains(req.Path, "/pods") {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"resourceVersion":"11"},"items":[]}`)}, nil
	}
	if !strings.Contains(req.Path, "shared-retire") {
		return nil, errors.New("resource scope changed")
	}
	if req.Method == http.MethodGet {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"uid":"test","resourceVersion":"11"}}`)}, nil
	}
	var body struct {
		Preconditions struct{ UID, ResourceVersion string }
	}
	if req.Method != http.MethodDelete || json.Unmarshal(req.Body, &body) != nil || body.Preconditions.UID != "test" || body.Preconditions.ResourceVersion != "11" {
		return nil, errors.New("missing teardown preconditions")
	}
	r.removed++
	return &kube.HTTPResponse{Status: 200, Body: []byte("{}")}, nil
}

func testRetirement(t *testing.T, db *platformstate.Store) {
	t.Run("store-erasure", func(t *testing.T) { testStoreErasure(t, db) })
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id = "shared-retire"
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "draining", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: map[string]any{"imageTag": "test"}, PayloadHash: helm.CanonicalFingerprint(map[string]any{"imageTag": "test"})}))
	transport := &retiringGateway{}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	d := deploymentReconciler{store: db, now: time.Now, namespace: "fixture", runner: transport, k8s: kube.NewClient("fixture", transport), env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"}}
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	replicas := 1
	opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "reg/gateway", Replicas: &replicas}
	check(d.recordDeployment(ctx, *root, opts, true))
	h := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
	retire := func(want int) string {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/api/admin/gateways/"+id, nil)
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("retirement admission %d want %d: %s", rec.Code, want, rec.Body.String())
		}
		var result struct{ OperationID string }
		check(json.Unmarshal(rec.Body.Bytes(), &result))
		return result.OperationID
	}
	heartbeat := func(mounted ...string) {
		check(db.FleetRegistry.RecordHeartbeat(ctx, id, map[string]any{"version": "build", "startedAt": 123, "openclawVersion": "1", "mountedCustomers": append([]string{}, mounted...)}))
	}
	heartbeat("in-use")
	retire(409)
	heartbeat()
	opID := retire(202)
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	if opID == "" || root.RetirementClaim["operationId"] != opID || number(root.RetirementClaim["version"]) != 1 {
		t.Fatal("retirement claim not recorded")
	}
	advance := func(status string) {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		check(d.advanceOperation(ctx, *op))
		op, err = db.Journal.GetOperation(ctx, opID)
		check(err)
		if op.Status != status {
			t.Fatalf("operation expected %s got %s %s", status, op.Status, value(op.Error))
		}
		rt, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if (rt == nil) != (status == "succeeded") {
			t.Fatal("registry cleanup and terminal status diverged")
		}
	}
	heartbeat("arrived")
	advance("failed")
	if transport.attempts != 0 {
		t.Fatal("uninstalled with mounted user")
	}
	heartbeat()
	if retire(202) != opID {
		t.Fatal("lost claim on retry")
	}
	advance("failed")
	if transport.attempts != 1 || transport.removed != 0 {
		t.Fatal("teardown crossed failed uninstall")
	}
	retire(202)
	pointers := []string{id, "gateway-model-key:" + id + ":anthropic", "agent-model-token:" + id + ":neighbor:anthropic:model"}
	for i, key := range pointers {
		hash := strings.Repeat(string(rune('a'+i)), 64)
		name := "gateway-model-key-" + id
		if i == 2 {
			name = "agent-model-token-neighbor"
		}
		check(db.Access.CreateModelBrokerToken(ctx, platformstate.ModelBrokerToken{TokenHash: hash, GatewayID: id, Provider: "anthropic", SecretName: name, Purpose: "model", CreatedAt: 1, RailPolicy: map[string]any{}}))
		check(db.Access.PutModelBrokerGatewayToken(ctx, platformstate.ModelBrokerGatewayToken{PointerKey: key, GatewayID: id, Provider: "anthropic", SecretName: name, TokenHash: hash, UpdatedAt: 1}))
	}
	advance("succeeded")
	for i, key := range pointers {
		hash := strings.Repeat(string(rune('a'+i)), 64)
		grant, err := db.Access.GetModelBrokerToken(ctx, hash)
		check(err)
		pointer, err := db.Access.GetModelBrokerGatewayToken(ctx, key)
		check(err)
		if grant == nil || grant.Revoked != (i < 2) || (pointer == nil) != (i < 2) {
			t.Fatal("incorrect grant retirement", i)
		}
	}

	if transport.removed != 4 {
		t.Fatalf("missing resource teardown: %d", transport.removed)
	}
}
