package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type retiringGateway struct {
	mockKubeTransport
	helm.LoggingRunner
	upsert            func()
	gateway           string
	attempts, removed int
	broken            bool
}

func (r *retiringGateway) UpsertInstance(context.Context, helm.UpsertInstanceOpts) error {
	r.upsert()
	return nil
}

func (r *retiringGateway) RemoveInstance(_ context.Context, ns, id string) error {
	if ns != "fixture" || id != valueOr(r.gateway, "shared-retire") {
		return errors.New("incorrect retirement scope")
	}
	r.attempts++
	if r.attempts == 1 || r.broken {
		return errors.New("temporary uninstall interruption")
	}
	return nil
}
func (r *retiringGateway) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	gwID := valueOr(r.gateway, "shared-retire")
	if strings.Contains(req.Path, "/pods") {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"resourceVersion":"11"},"items":[]}`)}, nil
	}
	if req.Method == http.MethodGet && strings.HasSuffix(req.Path, "/secrets") && strings.Contains(req.Query["labelSelector"], gwID) {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"items":[]}`)}, nil
	}
	if !strings.Contains(req.Path, gwID) {
		return nil, errors.New("resource scope changed")
	}
	if req.Method == http.MethodGet {
		if r.gateway != "" && strings.Contains(req.Path, "/persistentvolumeclaims/") {
			// VM homes are attached disks, never Kubernetes PVCs.
			return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
		}
		if strings.HasSuffix(req.Path, "/secrets/"+kube.DefaultGatewayTurnCapabilitySecretName(gwID)) {
			body, _ := json.Marshal(map[string]any{
				"metadata": map[string]any{
					"name":            kube.DefaultGatewayTurnCapabilitySecretName(gwID),
					"namespace":       "fixture",
					"uid":             "test",
					"resourceVersion": "11",
					"labels": map[string]string{
						"octogee.io/gateway-id": gwID,
					},
				},
			})
			return &kube.HTTPResponse{Status: 200, Body: body}, nil
		}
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
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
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
	// Interleave admission and a worker poll after the last write fence
	// but before Helm returns. The pending retirement must wait for that write.
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	d.cache = kube.NewFleetInformerCache(d.k8s, d.now)
	d.beforeWrite, d.record = d.checkWrite, d.recordDeployment
	var opID string
	transport.upsert = func() {
		opID = retire(202)
		pending, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		check(d.operationTick(ctx))
		after, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		if after.Revision != pending.Revision || transport.attempts != 0 {
			t.Fatalf("retirement raced in-flight upsert: status %s, uninstalls %d", after.Status, transport.attempts)
		}
	}
	if _, err := d.convergeGateway(ctx, *root, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "superseded release") {
		t.Fatalf("stale deployment recorded after retirement claim: %v", err)
	}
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
	// The cloud controller uses Secret Manager. No cloud calls may occur
	// before uninstall succeeds, or after a failed retirement loses custody.
	d.env["SECRET_STORE_BACKEND"] = "unknown"
	advance("failed")
	if transport.attempts != 0 || retire(202) != opID {
		t.Fatal("unsupported secret backend did not fail closed")
	}
	d.env["SECRET_STORE_BACKEND"] = "secret-manager"
	d.env["GCP_PROJECT_ID"], d.env["GOOGLE_CLOUD_PROJECT"] = "fixture", "other"
	advance("failed")
	if transport.attempts != 0 || retire(202) != opID {
		t.Fatal("inconsistent project binding did not fail closed")
	}
	d.env["GCP_PROJECT_ID"], d.env["GOOGLE_CLOUD_PROJECT"] = "fixture", "fixture"
	d.env["GOOGLE_OAUTH_ACCESS_TOKEN"] = "fixture"
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	deleted := 0
	http.DefaultTransport = registryTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "secretmanager.googleapis.com" || transport.attempts < 2 {
			t.Fatal("unexpected external call")
		}
		code := http.StatusNotFound
		switch req.Method + " " + req.URL.Path {
		case "GET /v1/projects/fixture/secrets/gateway-model-key-shared-retire":
			// Shared gateways have no model key.
		case "DELETE /v1/projects/fixture/secrets/gateway-auth-token-shared-retire":
			deleted++
			if deleted == 1 {
				code = http.StatusServiceUnavailable
			}
		default:
			t.Fatal("unexpected retirement resource")
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	advance("failed")
	if transport.attempts != 1 || transport.removed != 0 {
		t.Fatal("teardown crossed failed uninstall")
	}
	retire(202)
	advance("failed")
	preview := httptest.NewRequest("DELETE", "/api/admin/gateways/"+id+"?dryRun=true", nil)
	preview.Header.Set("X-Internal-Service-Key", "fixture")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, preview)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), opID) {
		t.Fatalf("missing failed operation in dry run: %d", rec.Code)
	}
	if deleted != 1 || retire(202) != opID {
		t.Fatal("external store failure lost the retirement claim")
	}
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
	if deleted != 2 {
		t.Fatal("missing idempotent source cleanup")
	}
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

	if transport.removed != 5 {
		t.Fatalf("missing resource teardown: %d", transport.removed)
	}
}

type retireAfterReturn struct {
	mockKubeTransport
	helm.LoggingRunner
	id, scenario           string
	checks, homes, removed int
	onUninstall            func() error
	onTerminating          func() error
}

func (k *retireAfterReturn) RemoveInstance(ctx context.Context, ns, id string) error {
	if id != k.id || ns != "fixture" {
		return errors.New("uninstall scope changed")
	}
	k.removed++
	if k.onUninstall != nil {
		return k.onUninstall()
	}
	return nil
}
func (k *retireAfterReturn) Request(ctx context.Context, r kube.HTTPRequest) (*kube.HTTPResponse, error) {
	respond := func(body any) (*kube.HTTPResponse, error) {
		b, err := json.Marshal(body)
		return &kube.HTTPResponse{Status: 200, Body: b}, err
	}
	if strings.HasSuffix(r.Path, "/pods") {
		if k.onUninstall != nil && k.removed == 0 {
			return respond(map[string]any{"metadata": map[string]any{"resourceVersion": "19"}, "items": []any{map[string]any{"metadata": map[string]any{"name": "terminating", "uid": "retiring-pod", "labels": map[string]string{"gateway-id": k.id}}}}})
		}
		k.checks++
		if k.checks == 1 && k.onTerminating != nil {
			if err := k.onTerminating(); err != nil {
				return nil, err
			}
		}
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
	for _, scenario := range []string{"paused", "live", "claim-changed", "replaced", "replaced-during-uninstall", "stuck"} {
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
				uid := "retiring-pod"
				if scenario == "replaced-during-uninstall" {
					uid = "prior-pod"
				}
				if scenario == "paused" {
					uid = ""
				}
				err := d.awaitRetirementPods(t.Context(), k.id, uid, check)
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
	// The broker writes both preStop observations to the claimed gateway
	// root, including on PVC-backed pods which have no ephemeral writer.
	record := func(db *platformstate.Store, phase string) error {
		root, err := db.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		event := map[string]any{"reason": "prestop", "phase": phase, "at": time.Now().UnixMilli(), "gatewayClass": "isolated"}
		if phase == "completed" {
			event["result"] = map[string]any{"ok": true, "durationMs": 1, "steps": []any{}}
		}
		return db.Gateways.PatchRoot(ctx, id, map[string]any{"lastPreStopFlush": event}, &platformstate.GatewayRootFence{Revision: root.Revision})
	}

	k.onTerminating = func() error { return record(db, "completed") }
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
	k.onUninstall = func() error {
		// Check races in independent rolled-back transactions while the
		// actual operation is running. Only the preStop event can advance.
		for _, scenario := range []string{"before-uninstall", "new-work", "new-runtime", "root-drift", "journal-drift"} {
			rollback := errors.New("expected refusal")
			err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.retirement-fences"}, func(tx *platformstate.Store) error {
				running, err := tx.Journal.GetOperation(ctx, op.ID)
				if err != nil {
					return err
				}
				var state retirement
				if err := state.check(ctx, tx, *running); err != nil {
					return err
				}
				if scenario != "before-uninstall" {
					uid := "retiring-pod"
					state.removedPod = kube.GatewayPodDiagnostic{Name: "terminating", UID: &uid}
				}
				if err := record(tx, "started"); err != nil {
					return err
				}
				switch scenario {
				case "new-work":
					err = tx.Journal.CreateOperation(ctx, map[string]any{"id": "competing-roll", "kind": "rollout", "status": "pending", "createdAt": 1, "gatewayId": id, "input": map[string]any{"gatewayId": id}, "steps": []any{}})
				case "new-runtime":
					err = tx.FleetRegistry.RecordHeartbeat(ctx, id, map[string]any{"version": "build", "openclawVersion": "1", "startedAt": 124, "mountedCustomers": []string{}})
				case "root-drift":
					err = tx.Gateways.PatchRoot(ctx, id, map[string]any{"updatedBy": "other"}, nil)
				case "journal-drift":
					err = tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"lastProgressAt": 1}, opFence(*running))
				}
				if err != nil {
					return err
				}
				if err := state.check(ctx, tx, *running); err == nil {
					return errors.New("retirement accepted drift")
				}
				return rollback
			})
			if !errors.Is(err, rollback) {
				return errors.Join(errors.New(scenario), err)
			}
		}
		return record(db, "started")
	}
	check(d.advanceOperation(ctx, *op))
	op, err = db.Journal.GetOperation(ctx, result.OperationID)
	check(err)
	if op.Status != "succeeded" || k.homes != 1 || k.removed != 1 {
		t.Fatalf("stalled retirement: %s %s (%d pod checks, %d homes deleted)", op.Status, value(op.Error), k.checks, k.homes)
	}
}

func TestRetirementPreStopScope(t *testing.T) {
	uid, owner, runtime, size := "pod-1", "user-1", "cluster", 10
	previous := platformstate.GatewayRoot{
		GatewayClass: "isolated", OwnerUID: &owner, Revision: "claimed",
		RetirementClaim: map[string]any{"claimedAt": 100, "operationId": "retire"},
		Allocation:      &platformstate.IsolatedGatewayAllocation{EphemeralHomeGiB: &size},
		EphemeralWriter: map[string]any{"podUid": uid, "podName": "original"},
	}
	state := retirement{root: &previous, rt: &platformstate.FleetRegistryRecord{Runtime: &runtime},
		removedPod: kube.GatewayPodDiagnostic{UID: &uid, Name: "original"}}
	current := previous
	current.Revision = "observed"
	event := map[string]any{"gatewayClass": "isolated", "reason": "prestop", "phase": "started", "at": 101, "podName": "original", "podUid": uid}
	current.LastPreStopFlush = event
	if !state.observedPreStop(&current) {
		t.Fatal("matching writer refused")
	}
	for key, invalid := range map[string]any{"podUid": "replacement", "podName": "other", "at": 99, "phase": "unknown", "gatewayClass": "shared"} {
		saved := event[key]
		event[key] = invalid
		if state.observedPreStop(&current) {
			t.Fatalf("accepted invalid %s", key)
		}
		event[key] = saved
	}
	changed := current
	changed.OwnerUID = nil
	if state.observedPreStop(&changed) {
		t.Fatal("accepted ownership drift")
	}
	changed = current
	changed.RetirementClaim = map[string]any{"claimedAt": 100, "operationId": "replacement"}
	if state.observedPreStop(&changed) {
		t.Fatal("accepted another claim")
	}
	runtime = "gce-vm"
	if state.observedPreStop(&current) {
		t.Fatal("accepted a VM observation")
	}
}

type retirePausedTransport struct {
	mockKubeTransport
	helm.LoggingRunner
	id          string
	podCount    int
	uninstalled int
	podChecks   int
}

func (k *retirePausedTransport) RemoveInstance(_ context.Context, ns, id string) error {
	if ns != "fixture" || id != k.id {
		return errors.New("uninstall scope changed")
	}
	k.uninstalled++
	return nil
}

func (k *retirePausedTransport) Request(_ context.Context, r kube.HTTPRequest) (*kube.HTTPResponse, error) {
	respond := func(body any) (*kube.HTTPResponse, error) {
		b, err := json.Marshal(body)
		return &kube.HTTPResponse{Status: 200, Body: b}, err
	}
	if strings.HasSuffix(r.Path, "/pods") {
		k.podChecks++
		items := []any{}
		if k.uninstalled == 0 {
			for i := 0; i < k.podCount; i++ {
				items = append(items, map[string]any{
					"metadata": map[string]any{
						"name":   fmt.Sprintf("%s-%d", k.id, i),
						"uid":    fmt.Sprintf("crash-pod-%d", i+1),
						"labels": map[string]string{"gateway-id": k.id},
					},
					"status": map[string]any{
						"phase": "Running",
						"containerStatuses": []any{map[string]any{
							"name":  "gateway",
							"ready": false,
							"state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}},
						}},
					},
				})
			}
		} else if k.podChecks == 2 {
			items = append(items, map[string]any{
				"metadata": map[string]any{
					"name":              k.id + "-0",
					"uid":               "crash-pod-1",
					"deletionTimestamp": "2026-12-21T00:00:00Z",
					"labels":            map[string]string{"gateway-id": k.id},
				},
				"status": map[string]any{"phase": "Running"},
			})
		}
		return respond(map[string]any{"metadata": map[string]any{"resourceVersion": "30"}, "items": items})
	}
	if r.Method == http.MethodGet {
		if strings.Contains(r.Path, "/persistentvolumeclaims/") {
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte("{}")}, nil
		}
		return respond(map[string]any{"metadata": map[string]any{"uid": "res-uid", "resourceVersion": "10"}})
	}
	return respond(map[string]any{})
}

type retirePausedVM struct {
	compute.VmClient
	state compute.VmDescription
	disks compute.GuestDisks
}

func (v *retirePausedVM) Get(context.Context, string, string) (*compute.VmDescription, error) {
	d := v.state
	return &d, nil
}

func (v *retirePausedVM) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return v.disks, nil
}

func TestPostgresRetirePausedClusterIsolatedGatewayWithSinglePod(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-retire-paused-test")
	check(err)
	defer pool.Close()

	for _, tc := range []struct {
		name         string
		gatewayClass string
		runtime      string
		podCount     int
		wantSuccess  bool
		wantErr      string
	}{
		{"paused-isolated-cluster-one-crashloop-pod-succeeds", "isolated", "cluster", 1, true, ""},
		{"paused-isolated-cluster-two-pods-refused", "isolated", "cluster", 2, false, "ambiguous gateway pods before retirement"},
		{"paused-shared-cluster-one-pod-refused", "shared", "cluster", 1, false, "ambiguous gateway pods before retirement"},
		{"paused-isolated-gce-vm-one-pod-refused", "isolated", "gce-vm", 1, false, "ambiguous gateway pods before retirement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := fmt.Sprintf("go_retire_p_%s_%d", strings.ReplaceAll(tc.name, "-", "_"), time.Now().UnixNano())
			_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
			check(err)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
			})
			db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
			now := time.Now().UnixMilli()
			id := "gw-iso-diskless"
			if tc.gatewayClass == "shared" {
				id = "shared-paused"
			}
			const uid, slug = "u-doc", "docincredible"
			artifact := guestArtifact()
			rootDoc := recoveryMap{
				"gatewayId": id, "createdAt": now - 10000, "createdBy": "fixture",
				"updatedAt": now - 1000, "updatedBy": "builder-return-" + id + "-g2",
				"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1,
				"desiredStatus": "paused", "configSchemaVersion": 1,
				"gatewayClass": tc.gatewayClass, "imageProfile": "standard",
			}
			var vmClient compute.VmClient
			if tc.gatewayClass == "isolated" {
				rootDoc["ownerUid"], rootDoc["builderSlug"] = uid, slug
				rootDoc["sizingTier"], rootDoc["sizingProfile"] = "s", "small"
				rootDoc["imageProfile"] = "isolated"
				alloc := recoveryMap{"leaseId": "lease-1", "generation": 2, "claimedByUid": uid}
				if tc.runtime == "cluster" {
					alloc["kind"], alloc["ephemeralHomeGiB"] = "disposable-builder", 10
					rootDoc["ephemeralWriter"] = recoveryMap{
						"podUid": "old-dead-pod", "podName": id + "-old",
						"exclusion": recoveryMap{"method": "terminal-pod", "at": now - 2000},
					}
				}
				rootDoc["allocation"] = alloc
				check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: now - 10000}))
				check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Doc"}, CreatedAt: now - 10000, ProvisioningStartedAt: now - 10000}))
				check(db.Users.Patch(ctx, uid, recoveryMap{
					"openclaw": recoveryMap{"status": "complete"},
					"home":     recoveryMap{"homeDisk": recoveryMap{"id": "111222333", "source": "projects/p/zones/z/disks/d"}},
				}, nil))
			}
			check(db.Gateways.CreateRoot(ctx, rootDoc))
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
				GatewayID: id, Release: 1, CreatedAt: now - 10000, CreatedBy: "fixture",
				Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact),
			}))
			rtDoc := recoveryMap{
				"gatewayId": id, "lifecycle": "serving", "runtime": tc.runtime, "release": 1,
				"createdAt": now - 10000, "helm": recoveryMap{}, "lastError": recoveryMap{},
				"heartbeat": recoveryMap{"mountedCustomers": []any{}, "migratingIn": []any{}},
			}
			if tc.runtime == "gce-vm" {
				const instID, instName, zone = "9876543210", "octogee-computer-u-doc", "us-central1-a"
				rtDoc["vm"] = recoveryMap{"instanceId": instID, "instanceName": instName, "zone": zone, "status": "SUSPENDED", "updatedAt": now - 2000}
				rtDoc["vmInstance"] = recoveryMap{"ownerUid": uid, "builderSlug": slug, "gatewayId": id, "replicas": 0}
				rtDoc["vmHome"] = recoveryMap{}
				vmClient = &retirePausedVM{
					state: compute.VmDescription{
						ID: instID, Name: instName, Zone: zone, Status: "SUSPENDED",
						Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid},
						Labels:   map[string]string{"octogee-owner-uid": strings.ToLower(uid)},
					},
					disks: compute.GuestDisks{
						BootDiskID: "111", BootImageID: "222",
						Home: map[string]any{"id": "111222333", "source": "projects/p/zones/z/disks/d"},
					},
				}
			}
			check(db.FleetRegistry.Create(ctx, rtDoc))

			k := &retirePausedTransport{id: id, podCount: tc.podCount}
			d := &deploymentReconciler{
				store: db, vm: vmClient, now: func() time.Time { return time.UnixMilli(now) },
				namespace: "fixture", runner: k, k8s: kube.NewClient("fixture", k),
				env: map[string]string{
					"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn,
					"OPENCLAW_AGENT_STORE_DSN":       dsn,
					"GKE_WORKLOAD_IDENTITY_PROJECT":  "none",
				},
			}
			h := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
			req := httptest.NewRequest("DELETE", "/api/admin/gateways/"+id, nil)
			req.Header.Set("X-Internal-Service-Key", "fixture")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 202 {
				t.Fatalf("retirement admission %d: %s", rec.Code, rec.Body.String())
			}
			var result struct{ OperationID string }
			check(json.Unmarshal(rec.Body.Bytes(), &result))
			op, err := db.Journal.GetOperation(ctx, result.OperationID)
			check(err)
			check(d.advanceOperation(ctx, *op))
			done, err := db.Journal.GetOperation(ctx, result.OperationID)
			check(err)
			if tc.wantSuccess {
				if done.Status != "succeeded" || k.uninstalled != 1 {
					t.Fatalf("expected retirement succeeded with 1 uninstall, got status=%s err=%q uninstalls=%d", done.Status, value(done.Error), k.uninstalled)
				}
				rt, err := db.FleetRegistry.Get(ctx, id)
				check(err)
				if rt != nil {
					t.Fatalf("expected fleet_registry entry deleted after retirement")
				}
			} else {
				if done.Status != "failed" || value(done.Error) != tc.wantErr || k.uninstalled != 0 {
					t.Fatalf("expected failed (%q) with 0 uninstalls, got status=%s err=%q uninstalls=%d", tc.wantErr, done.Status, value(done.Error), k.uninstalled)
				}
			}
		})
	}
}

func TestDeleteRetiredResourcesCustomTurnCapabilitySecretOwnership(t *testing.T) {
	const (
		ns           = "fixture"
		gatewayID    = "gw-retire-custom"
		customSecret = "custom-turn-signing-key"
	)
	customPath := "/api/v1/namespaces/" + ns + "/secrets/" + customSecret
	defaultPath := "/api/v1/namespaces/" + ns + "/secrets/" + kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)

	t.Run("deletes gateway-owned default and custom signing Secrets", func(t *testing.T) {
		tr := &vmTurnSecretRaceTransport{
			secrets: map[string]map[string]any{
				customPath: {
					"apiVersion": "v1",
					"kind":       "Secret",
					"metadata": map[string]any{
						"name":            customSecret,
						"namespace":       ns,
						"uid":             "custom-uid-1",
						"resourceVersion": "42",
						"labels": map[string]any{
							"octogee.io/gateway-id": gatewayID,
						},
					},
				},
				defaultPath: {
					"apiVersion": "v1",
					"kind":       "Secret",
					"metadata": map[string]any{
						"name":            kube.DefaultGatewayTurnCapabilitySecretName(gatewayID),
						"namespace":       ns,
						"uid":             "default-uid-1",
						"resourceVersion": "43",
						"labels": map[string]any{
							"octogee.io/gateway-id": gatewayID,
						},
					},
				},
			},
		}
		d := &deploymentReconciler{
			k8s:       kube.NewClient(ns, tr),
			namespace: ns,
			env:       map[string]string{"TURN_CAPABILITY_SECRET_NAME": customSecret},
		}
		op := platformstate.OperationRecord{}
		resolved := d.effectiveCustomTurnCapabilitySecretName(op, gatewayID)
		if resolved != customSecret {
			t.Fatalf("effectiveCustomTurnCapabilitySecretName = %q, want %q", resolved, customSecret)
		}
		resources := [][2]string{
			{"OwnedSecret", kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)},
			{"OwnedSecret", resolved},
		}
		if err := d.deleteRetiredResources(t.Context(), gatewayID, true, resources, nil, nil); err != nil {
			t.Fatalf("deleteRetiredResources err = %v", err)
		}
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if _, exists := tr.secrets[customPath]; exists {
			t.Fatal("expected gateway-owned custom signing Secret to be deleted")
		}
		if _, exists := tr.secrets[defaultPath]; exists {
			t.Fatal("expected gateway-owned default signing Secret to be deleted")
		}
	})

	t.Run("preserves unowned or foreign Secret occupying the default signing Secret name", func(t *testing.T) {
		for labelCase, labels := range map[string]map[string]any{
			"unlabeled":     {},
			"other gateway": {"octogee.io/gateway-id": "gw-other"},
		} {
			t.Run(labelCase, func(t *testing.T) {
				tr := &vmTurnSecretRaceTransport{
					secrets: map[string]map[string]any{
						defaultPath: {
							"apiVersion": "v1",
							"kind":       "Secret",
							"metadata": map[string]any{
								"name":            kube.DefaultGatewayTurnCapabilitySecretName(gatewayID),
								"namespace":       ns,
								"uid":             "unowned-default-uid",
								"resourceVersion": "77",
								"labels":          labels,
							},
						},
					},
				}
				d := &deploymentReconciler{
					k8s:       kube.NewClient(ns, tr),
					namespace: ns,
				}
				resources := [][2]string{
					{"OwnedSecret", kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)},
				}
				if err := d.deleteRetiredResources(t.Context(), gatewayID, true, resources, nil, nil); err != nil {
					t.Fatalf("deleteRetiredResources err = %v", err)
				}
				tr.mu.Lock()
				defer tr.mu.Unlock()
				if _, exists := tr.secrets[defaultPath]; !exists {
					t.Fatalf("%s Secret occupying default signing Secret name must not be deleted", labelCase)
				}
				if len(tr.deletePreconds) != 0 {
					t.Fatalf("expected zero DELETE requests for %s default Secret, got %v", labelCase, tr.deletePreconds)
				}
			})
		}
	})

	t.Run("discovers and deletes gateway-owned custom signing Secret by label selector without op input or env vars", func(t *testing.T) {
		tr := &vmTurnSecretRaceTransport{
			secrets: map[string]map[string]any{
				customPath: {
					"apiVersion": "v1",
					"kind":       "Secret",
					"metadata": map[string]any{
						"name":            customSecret,
						"namespace":       ns,
						"uid":             "labeled-custom-uid",
						"resourceVersion": "55",
						"labels": map[string]any{
							"octogee.io/gateway-id":  gatewayID,
							"octogee.io/secret-role": "turn-capability",
						},
					},
				},
				"/api/v1/namespaces/" + ns + "/secrets/other-gw-custom-turn": {
					"apiVersion": "v1",
					"kind":       "Secret",
					"metadata": map[string]any{
						"name":            "other-gw-custom-turn",
						"namespace":       ns,
						"uid":             "other-gw-uid",
						"resourceVersion": "56",
						"labels": map[string]any{
							"octogee.io/gateway-id":  "gw-other",
							"octogee.io/secret-role": "turn-capability",
						},
					},
				},
			},
		}
		d := &deploymentReconciler{
			k8s:       kube.NewClient(ns, tr),
			namespace: ns,
		}
		// Empty op.Input and unset env vars: only default OwnedSecret is passed explicitly.
		resources := [][2]string{
			{"OwnedSecret", kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)},
		}
		if err := d.deleteRetiredResources(t.Context(), gatewayID, true, resources, nil, nil); err != nil {
			t.Fatalf("deleteRetiredResources err = %v", err)
		}
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if _, exists := tr.secrets[customPath]; exists {
			t.Fatal("expected label-discovered gateway-owned custom signing Secret to be deleted")
		}
		if _, exists := tr.secrets["/api/v1/namespaces/"+ns+"/secrets/other-gw-custom-turn"]; !exists {
			t.Fatal("other gateway's custom signing Secret must not be deleted")
		}
	})

	t.Run("preserves custom signing Secret owned by a different gateway or unlabeled", func(t *testing.T) {
		for labelCase, labels := range map[string]map[string]any{
			"other gateway": {"octogee.io/gateway-id": "gw-other"},
			"unlabeled":     {},
		} {
			t.Run(labelCase, func(t *testing.T) {
				tr := &vmTurnSecretRaceTransport{
					secrets: map[string]map[string]any{
						customPath: {
							"apiVersion": "v1",
							"kind":       "Secret",
							"metadata": map[string]any{
								"name":            customSecret,
								"namespace":       ns,
								"uid":             "foreign-uid-1",
								"resourceVersion": "99",
								"labels":          labels,
							},
						},
					},
				}
				d := &deploymentReconciler{
					k8s:       kube.NewClient(ns, tr),
					namespace: ns,
					env:       map[string]string{"TURN_CAPABILITY_SECRET_NAME": customSecret},
				}
				resources := [][2]string{{"OwnedSecret", customSecret}}
				if err := d.deleteRetiredResources(t.Context(), gatewayID, true, resources, nil, nil); err != nil {
					t.Fatalf("deleteRetiredResources err = %v", err)
				}
				tr.mu.Lock()
				defer tr.mu.Unlock()
				if _, exists := tr.secrets[customPath]; !exists {
					t.Fatalf("%s custom signing Secret must not be deleted", labelCase)
				}
				if len(tr.deletePreconds) != 0 {
					t.Fatalf("expected zero DELETE requests for %s Secret, got %v", labelCase, tr.deletePreconds)
				}
			})
		}
	})
}

func TestRetirementFailureLogIncludesErrorAndRetirementVMStage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	logger := servicelogger.New("glm-controller", servicelogger.WithWriters(&stdout, &stderr), servicelogger.WithLevel(servicelogger.LevelInfo))
	emit := controllerLog(logger)

	d := &deploymentReconciler{emit: emit}
	ownerUID := "u-owner"
	vmRuntime := "gce-vm"
	r := retirement{
		root: &platformstate.GatewayRoot{GatewayID: "gw-retire", OwnerUID: &ownerUID},
		rt:   &platformstate.FleetRegistryRecord{GatewayID: "gw-retire", Runtime: &vmRuntime, VM: map[string]any{"instanceName": "vm-1"}},
	}
	stage := "authority"
	_, err := d.verifyRetirementVM(t.Context(), r, &stage)
	if err == nil {
		t.Fatal("expected verifyRetirementVM to fail for unverified parked guest")
	}
	if stage != "retirement-vm" {
		t.Fatalf("stage = %q, want %q", stage, "retirement-vm")
	}

	op := platformstate.OperationRecord{
		ID:    "op-retire-1",
		Input: map[string]any{"gatewayId": "gw-retire"},
	}
	emitRetirementFailed(d.emit, op, stage, err)

	if stdout.Len() != 0 {
		t.Fatalf("expected ERROR log on stderr only, got stdout=%q", stdout.String())
	}
	var row map[string]any
	if uerr := json.Unmarshal(stderr.Bytes(), &row); uerr != nil {
		t.Fatalf("unmarshal retirement_failed log: %v (raw=%q)", uerr, stderr.String())
	}
	if row["schema"] != "octogee.retirement.v1" ||
		row["recordType"] != "retirement_failed" ||
		row["severity"] != "ERROR" ||
		row["stage"] != "retirement-vm" ||
		row["message"] != "[retire-gateway] retirement-vm failed" ||
		row["gatewayId"] != "gw-retire" ||
		row["operationId"] != "op-retire-1" ||
		row["error"] != err.Error() {
		t.Fatalf("unexpected retirement_failed log row: %+v", row)
	}
}
