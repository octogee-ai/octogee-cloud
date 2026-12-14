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
	"testing/synctest"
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

type retireAfterReturn struct {
	mockKubeTransport
	helm.LoggingRunner
	id, scenario           string
	checks, homes, removed int
}

func (k *retireAfterReturn) RemoveInstance(ctx context.Context, ns, id string) error {
	if id != k.id || ns != "fixture" {
		return errors.New("uninstall scope changed")
	}
	k.removed++
	return nil
}
func (k *retireAfterReturn) Request(ctx context.Context, r kube.HTTPRequest) (*kube.HTTPResponse, error) {
	respond := func(body any) (*kube.HTTPResponse, error) {
		b, err := json.Marshal(body)
		return &kube.HTTPResponse{Status: 200, Body: b}, err
	}
	if strings.HasSuffix(r.Path, "/pods") {
		k.checks++
		items := []any{}
		if k.checks == 1 || k.scenario == "replaced" || k.scenario == "stuck" {
			pod := map[string]any{"name": "terminating", "uid": "retiring-pod", "deletionTimestamp": "2026-01-01T00:00:00Z", "labels": map[string]string{"gateway-id": k.id}}
			if k.scenario == "live" {
				delete(pod, "deletionTimestamp")
			}
			if k.checks > 1 && k.scenario == "replaced" {
				pod["uid"] = "replacement"
			}
			items = append(items, map[string]any{"metadata": pod})
		}
		return respond(map[string]any{"metadata": map[string]any{"resourceVersion": "20"}, "items": items})
	}
	name := "octogee-gateway-" + k.id + "-data"
	if r.Path != "/api/v1/namespaces/fixture/persistentvolumeclaims/"+name {
		return &kube.HTTPResponse{Status: 404, Body: []byte("{}")}, nil
	}
	if r.Method == http.MethodGet {
		return respond(map[string]any{"metadata": map[string]any{"name": name, "namespace": "fixture", "uid": "home", "resourceVersion": "12", "labels": map[string]string{"octogee.ai/gateway-id": k.id}}})
	}
	var body map[string]any
	if k.checks < 3 || r.Method != http.MethodDelete || json.Unmarshal(r.Body, &body) != nil || nestedMap(body, "preconditions")["uid"] != "home" || nestedMap(body, "preconditions")["resourceVersion"] != "12" {
		return nil, errors.New("unsafe home delete")
	}
	k.homes++
	return respond(map[string]any{})
}

func TestRetirementWaitIsFenced(t *testing.T) {
	for _, scenario := range []string{"paused", "live", "claim-changed", "replaced", "stuck"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := &retireAfterReturn{id: "gw-test", scenario: scenario}
				d := deploymentReconciler{k8s: kube.NewClient("fixture", k)}
				stale := errors.New("stale claim")
				check := func() error {
					if scenario == "claim-changed" {
						return stale
					}
					return nil
				}
				err := d.awaitRetirementPods(t.Context(), k.id, scenario != "paused", check)
				if err == nil || scenario == "claim-changed" && !errors.Is(err, stale) || scenario == "stuck" && !errors.Is(err, context.DeadlineExceeded) ||
					scenario == "replaced" && k.checks != 2 || scenario != "replaced" && scenario != "stuck" && k.checks != 1 {
					t.Fatal("unexpected retirement wait result", err, k.checks)
				}
			})
		})
	}
}

func testRetireAfterReturn(t *testing.T, db *platformstate.Store, id string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	k := &retireAfterReturn{id: id}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	d := &deploymentReconciler{store: db, now: time.Now, namespace: "fixture", runner: k, k8s: kube.NewClient("fixture", k), env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_CLIENT_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"}}
	check(db.FleetRegistry.RecordHeartbeat(ctx, id, map[string]any{"version": "build", "openclawVersion": "1", "startedAt": 123, "mountedCustomers": []string{}, "migratingIn": []string{}}))
	h := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
	req := httptest.NewRequest("DELETE", "/api/admin/gateways/"+id, nil)
	req.Header.Set("X-Internal-Service-Key", "fixture")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("retirement admission %d %s", rec.Code, rec.Body)
	}
	var result struct{ OperationID string }
	check(json.Unmarshal(rec.Body.Bytes(), &result))
	op, err := db.Journal.GetOperation(ctx, result.OperationID)
	check(err)
	check(d.advanceOperation(ctx, *op))
	op, err = db.Journal.GetOperation(ctx, result.OperationID)
	check(err)
	if op.Status != "succeeded" || k.homes != 1 || k.removed != 1 {
		t.Fatalf("stalled retirement: %s %s (%d pod checks, %d homes deleted)", op.Status, value(op.Error), k.checks, k.homes)
	}
}
