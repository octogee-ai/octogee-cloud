package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSharedReadinessChartDiffAndSafety(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-pods-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_pods_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	const gw = "shared-a"
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	edgeTag := "876d077@sha256:" + strings.Repeat("3", 64)
	payload := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tag,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": edgeTag},
	}
	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": gw, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: gw, Release: 1, CreatedAt: 100, CreatedBy: "fixture",
		Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload),
	}))
	nowMs := int64(2_000_000)
	check(db.FleetRegistry.Create(ctx, map[string]any{
		"gatewayId": gw, "runtime": "cluster", "createdAt": 100, "release": 1, "lifecycle": "serving",
		"helm": map[string]any{}, "lastError": map[string]any{},
		"heartbeat": map[string]any{"lastHeartbeatAt": float64(10_000)},
	}))
	root, err := db.Gateways.GetRoot(ctx, gw)
	check(err)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	rawKey, err := x509.MarshalPKCS8PrivateKey(priv)
	check(err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}))

	dep := sharedFixtureDeployment(gw, "dep-uid", "2", 2, 2)
	rs1 := sharedFixtureRS(gw, "rs-1", "rs-1-uid", "dep-uid", "1", "hash-1")
	rs2 := sharedFixtureRS(gw, "rs-2", "rs-2-uid", "dep-uid", "2", "hash-2")
	pod1 := sharedFixturePod(gw, "pod-1", "uid-1", "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, false)
	pod2 := sharedFixturePod(gw, "pod-2", "uid-2", "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
	tr := &sharedTopologyTransport{dep: &dep, rss: []kube.K8sObject{rs1, rs2}, pods: []kube.K8sObject{pod1, pod2}}
	k8s := kube.NewClient("ns", tr)
	cache := kube.NewFleetInformerCache(k8s, func() time.Time { return time.UnixMilli(nowMs) })
	check(cache.SyncOnce(ctx))

	var handoffs []string
	var rollDuringCheck bool
	surgeClient := &surge.SurgeRuntimeClient{
		PrivateKey: privPEM,
		Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			podUID := "uid-1"
			if req.URL.Host == "10.0.0.2:3003" {
				podUID = "uid-2"
			}
			w := httptest.NewRecorder()
			switch req.URL.Path {
			case "/health":
				w.WriteString(fmt.Sprintf(`{"podUid":%q,"status":"ready"}`, podUID))
			case "/surge-ready":
				if rollDuringCheck {
					rollDuringCheck = false
					nextDep := sharedFixtureDeployment(gw, "dep-uid", "3", 3, 3)
					tr.dep = &nextDep
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				w.WriteString(`{"handoffReleased":false,"openclawUp":true}`)
			case "/fleet-state/" + gw:
				b, _ := json.Marshal(map[string]any{
					"gatewayId": gw, "podUid": podUID, "startedAt": 20_000, "status": "ready",
					"version": "876d077-oc2026.12.16", "customers": []string{}, "migratingIn": []string{},
				})
				w.Write(b)
			case "/complete-surge-handoff/" + gw:
				handoffs = append(handoffs, req.URL.Host)
				w.WriteString(`{"ok":true}`)
			default:
				t.Fatalf("unexpected surge path %s", req.URL.Path)
			}
			res := w.Result()
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			res.Body = io.NopCloser(strings.NewReader(string(body)))
			return res, nil
		}),
	}
	d := &deploymentReconciler{
		store: db, k8s: k8s, cache: cache, surge: surgeClient, namespace: "ns",
		now: func() time.Time { return time.UnixMilli(nowMs) },
	}

	// 1. Concurrent roll to rev 3 inside check(ctx) aborts before handoff.
	rollDuringCheck = true
	if err := d.sharedReadiness(ctx, *root, payload); err == nil || len(handoffs) != 0 {
		t.Fatalf("expected concurrent roll abort with 0 handoffs, got handoffs=%v err=%v", handoffs, err)
	}

	// 2. Empty shared gateway with 2 unready pods (rev 1 + rev 2, same images) hands off to rev-2 pod only.
	depReset := sharedFixtureDeployment(gw, "dep-uid", "2", 2, 2)
	tr.dep = &depReset
	check(d.sharedReadiness(ctx, *root, payload))
	if len(handoffs) != 1 || handoffs[0] != "10.0.0.2:3003" {
		t.Fatalf("expected handoff to rev-2 pod 10.0.0.2:3003, got %v", handoffs)
	}

	// 3. Assigned gateway with 2 unready pods and expired serving heartbeat refuses dual-writer rebuild.
	handoffs = nil
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u-1", CreatedAt: 1}))
	check(db.Users.Admit(ctx, "u-1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: "u-1", Slug: "alice", Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 10, UpdatedAt: 10}))
	check(db.Users.Patch(ctx, "u-1", map[string]any{"gateway": map[string]any{"gatewayId": gw, "gatewayAssignedAt": 10}}, nil))
	if err := d.sharedReadiness(ctx, *root, payload); err == nil || !strings.Contains(err.Error(), "source pod unavailable") || len(handoffs) != 0 {
		t.Fatalf("expected refusal when assignments exist with 2 unready pods, got handoffs=%v err=%v", handoffs, err)
	}

	// 4. Once superseded pod is gone (1 unready pod remains), sole-pod rebuild succeeds after heartbeat expiry.
	tr.pods = []kube.K8sObject{pod2}
	check(cache.SyncOnce(ctx))
	check(d.sharedReadiness(ctx, *root, payload))
	if len(handoffs) != 1 || handoffs[0] != "10.0.0.2:3003" {
		t.Fatalf("expected sole-pod rebuild handoff after rev-1 removal, got %v", handoffs)
	}
}
