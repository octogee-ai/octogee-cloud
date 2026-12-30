package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSharedReadinessChartDiffAndSafety(t *testing.T) {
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

func TestPostgresSharedReadinessDeadSurgeOwnerRecovery(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(t, err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-dead-surge-test")
	check(t, err)
	defer pool.Close()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	rawKey, err := x509.MarshalPKCS8PrivateKey(priv)
	check(t, err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}))

	const gw = "shared-a"
	const deadUID = "uid-dead"
	const deadOwner = "surge-" + gw + "-" + deadUID
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	edgeTag := "876d077@sha256:" + strings.Repeat("3", 64)
	payload := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tag,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": edgeTag},
	}

	type fixture struct {
		db       *platformstate.Store
		root     *platformstate.GatewayRoot
		tr       *sharedTopologyTransport
		cache    *kube.FleetInformerCache
		d        *deploymentReconciler
		handoffs *[]string
		logs     *bytes.Buffer
		nowMs    *int64
		pod1     kube.K8sObject
		pod2     kube.K8sObject
		rs1      kube.K8sObject
		rs2      kube.K8sObject
	}

	newFixture := func(t *testing.T, partialForward bool) fixture {
		t.Helper()
		schema := fmt.Sprintf("go_fleet_dead_surge_%d", time.Now().UnixNano())
		_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
		check(t, err)
		t.Cleanup(func() { _, _ = pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
		db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

		check(t, db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": gw, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(t, db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: gw, Release: 1, CreatedAt: 100, CreatedBy: "fixture",
			Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload),
		}))
		nowMs := int64(2_000_000)
		check(t, db.FleetRegistry.Create(ctx, map[string]any{
			"gatewayId": gw, "runtime": "cluster", "createdAt": 100, "release": 1, "lifecycle": "serving",
			"helm": map[string]any{}, "lastError": map[string]any{},
			"heartbeat": map[string]any{"lastHeartbeatAt": float64(10_000)},
		}))
		for i, item := range []struct{ uid, slug string }{{"u-1", "alice"}, {"u-2", "bob"}} {
			check(t, db.Users.Create(ctx, platformstate.NewUserRecord{UID: item.uid, CreatedAt: 1}))
			check(t, db.Users.Admit(ctx, item.uid, platformstate.AdmitUserInput{Slug: item.slug, Persona: map[string]any{"name": item.slug}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			owner := deadOwner
			var marker map[string]any
			if partialForward && i == 0 {
				marker = map[string]any{"operationId": deadOwner, "targetPodUid": deadUID, "receivingPodUid": deadUID}
			}
			check(t, db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: gw, UID: item.uid, Slug: item.slug, Source: "migrate-user", State: "quiescing",
				Epoch: 1, CreatedAt: 10, UpdatedAt: 5000, UpdatedByOperationID: &owner, SharedSurgeForwardRecovery: marker,
			}))
			check(t, db.Users.Patch(ctx, item.uid, map[string]any{"gateway": map[string]any{"gatewayId": gw, "gatewayAssignedAt": 10}}, nil))
			check(t, db.Users.SetFence(ctx, item.uid, "migration", map[string]any{"operationId": deadOwner, "startedAt": 5000, "state": "moving"}, "absent"))
		}
		root, err := db.Gateways.GetRoot(ctx, gw)
		check(t, err)

		dep := sharedFixtureDeployment(gw, "dep-uid", "2", 2, 2)
		rs1 := sharedFixtureRS(gw, "rs-1", "rs-1-uid", "dep-uid", "1", "hash-1")
		rs2 := sharedFixtureRS(gw, "rs-2", "rs-2-uid", "dep-uid", "2", "hash-2")
		pod1 := sharedFixturePod(gw, "pod-dead", deadUID, "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, false)
		pod2 := sharedFixturePod(gw, "pod-2", "uid-2", "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
		tr := &sharedTopologyTransport{dep: &dep, rss: []kube.K8sObject{rs1, rs2}, pods: []kube.K8sObject{pod2}}
		k8s := kube.NewClient("ns", tr)
		cache := kube.NewFleetInformerCache(k8s, func() time.Time { return time.UnixMilli(nowMs) })
		check(t, cache.SyncOnce(ctx))

		var handoffs []string
		var logs bytes.Buffer
		f := fixture{
			db: db, root: root, tr: tr, cache: cache, handoffs: &handoffs, logs: &logs, nowMs: &nowMs,
			pod1: pod1, pod2: pod2, rs1: rs1, rs2: rs2,
		}
		surgeClient := &surge.SurgeRuntimeClient{
			PrivateKey: privPEM,
			Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				podUID := "uid-2"
				if req.URL.Host == "10.0.0.1:3003" {
					podUID = deadUID
				}
				w := httptest.NewRecorder()
				switch req.URL.Path {
				case "/health":
					w.WriteString(fmt.Sprintf(`{"podUid":%q,"status":"ready"}`, podUID))
				case "/surge-ready":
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
		f.d = &deploymentReconciler{
			store: db, k8s: k8s, cache: cache, surge: surgeClient, namespace: "ns",
			logger: servicelogger.New("fleet-controller-test", servicelogger.WithWriter(&logs)),
			now:    func() time.Time { return time.UnixMilli(nowMs) },
		}
		return f
	}

	assertUnchanged := func(t *testing.T, f fixture, wantMigration map[string]map[string]any, wantStates map[string]string, wantMarkers map[string]map[string]any) {
		t.Helper()
		if len(*f.handoffs) != 0 {
			t.Fatalf("expected 0 handoffs, got %v", *f.handoffs)
		}
		rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
		check(t, err)
		if len(rows) != 2 {
			t.Fatalf("expected 2 assignments, got %d", len(rows))
		}
		for _, a := range rows {
			if a.State != wantStates[a.UID] {
				t.Fatalf("assignment %s state changed: got %q want %q", a.UID, a.State, wantStates[a.UID])
			}
			if !reflect.DeepEqual(a.SharedSurgeForwardRecovery, wantMarkers[a.UID]) {
				t.Fatalf("assignment %s marker changed: got %v want %v", a.UID, a.SharedSurgeForwardRecovery, wantMarkers[a.UID])
			}
			u, err := f.db.Users.Get(ctx, a.UID)
			check(t, err)
			if !reflect.DeepEqual(u.Fences.Migration, wantMigration[a.UID]) {
				t.Fatalf("user %s migration fence changed: got %v want %v", a.UID, u.Fences.Migration, wantMigration[a.UID])
			}
		}
	}

	snapshot := func(t *testing.T, f fixture) (map[string]map[string]any, map[string]string, map[string]map[string]any) {
		t.Helper()
		migs := map[string]map[string]any{}
		states := map[string]string{}
		markers := map[string]map[string]any{}
		rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
		check(t, err)
		for _, a := range rows {
			states[a.UID] = a.State
			markers[a.UID] = a.SharedSurgeForwardRecovery
			u, err := f.db.Users.Get(ctx, a.UID)
			check(t, err)
			migs[a.UID] = u.Fences.Migration
		}
		return migs, states, markers
	}

	for _, tc := range []struct {
		name           string
		partialForward bool
	}{
		{name: "recovers interrupted reserve and releases sole replacement pod", partialForward: false},
		{name: "recovers interrupted partial forward and releases sole replacement pod", partialForward: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.partialForward)
			check(t, f.d.sharedReadiness(ctx, *f.root, payload))
			if len(*f.handoffs) != 1 || (*f.handoffs)[0] != "10.0.0.2:3003" {
				t.Fatalf("expected single handoff to 10.0.0.2:3003, got %v", *f.handoffs)
			}
			rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
			check(t, err)
			for _, a := range rows {
				if a.State != "serving" || a.SharedSurgeForwardRecovery != nil || a.UpdatedAt <= 5000 {
					t.Fatalf("assignment %s not cleanly restored: %+v", a.UID, a)
				}
				u, err := f.db.Users.Get(ctx, a.UID)
				check(t, err)
				if u.Fences.Migration != nil {
					t.Fatalf("user %s migration fence not cleared: %v", a.UID, u.Fences.Migration)
				}
			}
			logText := f.logs.String()
			for _, want := range []string{"recovered dead shared surge reservation", deadOwner, "uid-2"} {
				if !strings.Contains(logText, want) {
					t.Fatalf("expected log %q in %q", want, logText)
				}
			}
		})
	}

	negativeCases := []struct {
		name           string
		partialForward bool
		setup          func(t *testing.T, f *fixture)
	}{
		{
			name: "refuses when dead surge pod still exists in kubernetes",
			setup: func(t *testing.T, f *fixture) {
				f.tr.pods = []kube.K8sObject{f.pod1, f.pod2}
				check(t, f.cache.SyncOnce(ctx))
			},
		},
		{
			name: "refuses when target pod UID matches dead surge owner",
			setup: func(t *testing.T, f *fixture) {
				same := sharedFixturePod(gw, "pod-dead", deadUID, "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
				f.tr.pods = []kube.K8sObject{same}
				check(t, f.cache.SyncOnce(ctx))
			},
		},
		{
			name: "refuses when serving heartbeat is not expired",
			setup: func(t *testing.T, f *fixture) {
				*f.nowMs = 10_000 + surge.GatewayUnreachableAfterMs
			},
		},
		{
			name: "refuses non-surge migrate-user fence",
			setup: func(t *testing.T, f *fixture) {
				nonSurge := "placement-" + gw + "-u1"
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-1", map[string]any{"updatedByOperationId": nonSurge}, nil))
				check(t, f.db.Users.SetFence(ctx, "u-1", "migration", map[string]any{"operationId": nonSurge, "startedAt": 5000, "state": "moving"}, nil))
			},
		},
		{
			name: "refuses when assignment updatedByOperationId mismatches migration fence",
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-1", map[string]any{"updatedByOperationId": "surge-" + gw + "-uid-other"}, nil))
			},
		},
		{
			name:           "refuses when forward recovery marker targets a different pod",
			partialForward: true,
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-1", map[string]any{
					"sharedSurgeForwardRecovery": map[string]any{"operationId": deadOwner, "targetPodUid": "uid-other", "receivingPodUid": "uid-other"},
				}, nil))
			},
		},
		{
			name:           "refuses when forward recovery marker receivingPodUid points to live target",
			partialForward: true,
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-1", map[string]any{
					"sharedSurgeForwardRecovery": map[string]any{"operationId": deadOwner, "targetPodUid": deadUID, "receivingPodUid": "uid-2"},
				}, nil))
			},
		},
		{
			name: "refuses mixed dead surge owners across assignments",
			setup: func(t *testing.T, f *fixture) {
				otherOwner := "surge-" + gw + "-uid-other"
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-2", map[string]any{"updatedByOperationId": otherOwner}, nil))
				check(t, f.db.Users.SetFence(ctx, "u-2", "migration", map[string]any{"operationId": otherOwner, "startedAt": 5000, "state": "moving"}, nil))
			},
		},
		{
			name: "refuses when user holds restoreFence",
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Users.SetFence(ctx, "u-2", "restoreFence", map[string]any{"operationId": "restore-1"}, "absent"))
			},
		},
		{
			name: "refuses when user holds computerRecovery fence",
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Users.SetFence(ctx, "u-2", "computerRecovery", map[string]any{"operationId": "recover-1"}, "absent"))
			},
		},
		{
			name: "refuses when gateway holds runtimeRestartFence",
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Gateways.PatchRoot(ctx, gw, map[string]any{"runtimeRestartFence": map[string]any{"operationId": "restart-1"}}, nil))
				var err error
				f.root, err = f.db.Gateways.GetRoot(ctx, gw)
				check(t, err)
			},
		},
		{
			name: "refuses when gateway holds retirementClaim",
			setup: func(t *testing.T, f *fixture) {
				check(t, f.db.Gateways.PatchRoot(ctx, gw, map[string]any{"retirementClaim": map[string]any{"operationId": "retire-1", "version": 1, "phase": "claimed", "claimedAt": 1000}}, nil))
				var err error
				f.root, err = f.db.Gateways.GetRoot(ctx, gw)
				check(t, err)
			},
		},
		{
			name: "refuses when fresh kubernetes list reveals a second pod before write",
			setup: func(t *testing.T, f *fixture) {
				// Cache still contains only pod2, while fresh ListResources sees both pod1 and pod2.
				f.tr.pods = []kube.K8sObject{f.pod1, f.pod2}
			},
		},
	}

	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.partialForward)
			tc.setup(t, &f)
			wantMigs, wantStates, wantMarkers := snapshot(t, f)
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil {
				t.Fatalf("%s: expected refusal error, got nil", tc.name)
			}
			assertUnchanged(t, f, wantMigs, wantStates, wantMarkers)
		})
	}
}

func TestPostgresSharedReadinessDeadSurgeStandbyReplacement(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(t, err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-dead-surge-standby-test")
	check(t, err)
	defer pool.Close()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	rawKey, err := x509.MarshalPKCS8PrivateKey(priv)
	check(t, err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}))

	gw := fmt.Sprintf("shared-%x", time.Now().UnixNano())
	scope := pool.Config().ConnConfig.Database
	env := map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_CLIENT_DSN": "postgresql://client/" + scope}
	login := storeRole("gateway", scope+":"+gw)
	owner := storeRole("shared", scope+":"+gw)
	_, err = pool.Exec(ctx, "CREATE ROLE "+owner+" NOLOGIN; CREATE ROLE "+login+" LOGIN CONNECTION LIMIT 40 IN ROLE "+owner)
	check(t, err)
	defer func() {
		_, err := pool.Exec(ctx, "DROP ROLE "+login+", "+owner)
		check(t, err)
	}()
	readLimit := func(t *testing.T) int {
		t.Helper()
		var limit int
		check(t, pool.QueryRow(ctx, "SELECT rolconnlimit FROM pg_roles WHERE rolname=$1", login).Scan(&limit))
		return limit
	}
	const sourceUID = "uid-source"
	const deadUID = "uid-dead"
	const targetUID = "uid-target"
	deadOwner := "surge-" + gw + "-" + deadUID
	targetOwner := "surge-" + gw + "-" + targetUID
	const buildSHA = "build-sha-1"
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	edgeTag := "876d077@sha256:" + strings.Repeat("3", 64)
	payload := map[string]any{
		"imageRepository":   "reg/octogee-gateway",
		"imageTag":          tag,
		"openclawSourceSha": buildSHA,
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": edgeTag},
	}

	type quiesceCall struct {
		migrationID string
		slug        string
	}
	type fixture struct {
		db           *platformstate.Store
		root         *platformstate.GatewayRoot
		tr           *sharedTopologyTransport
		cache        *kube.FleetInformerCache
		d            *deploymentReconciler
		handoffs     *[]string
		quiesceCalls *[]quiesceCall
		logs         *bytes.Buffer
		nowMs        *int64
		podSource    kube.K8sObject
		podSourceOff kube.K8sObject
		podDead      kube.K8sObject
		podTarget    kube.K8sObject
		rs1          kube.K8sObject
		rs2          kube.K8sObject
	}

	newFixture := func(t *testing.T, sourceReady, freshHeartbeat, partialForward bool) fixture {
		t.Helper()
		schema := fmt.Sprintf("go_fleet_dead_standby_%d", time.Now().UnixNano())
		_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
		check(t, err)
		t.Cleanup(func() { _, _ = pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
		db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

		check(t, db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": gw, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(t, db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: gw, Release: 1, CreatedAt: 100, CreatedBy: "fixture",
			Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload),
		}))
		nowMs := int64(2_000_000)
		hbAt := float64(10_000)
		if freshHeartbeat {
			hbAt = float64(nowMs - 1_000)
		}
		check(t, db.FleetRegistry.Create(ctx, map[string]any{
			"gatewayId": gw, "runtime": "cluster", "createdAt": 100, "release": 1, "lifecycle": "serving",
			"openclawHealthyBuild": buildSHA,
			"helm":                 map[string]any{}, "lastError": map[string]any{},
			"heartbeat": map[string]any{"lastHeartbeatAt": hbAt},
		}))
		for i, item := range []struct{ uid, slug string }{{"u-1", "alice"}, {"u-2", "bob"}} {
			check(t, db.Users.Create(ctx, platformstate.NewUserRecord{UID: item.uid, CreatedAt: 1}))
			check(t, db.Users.Admit(ctx, item.uid, platformstate.AdmitUserInput{Slug: item.slug, Persona: map[string]any{"name": item.slug}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			owner := deadOwner
			var marker map[string]any
			if partialForward && i == 0 {
				marker = map[string]any{"operationId": deadOwner, "targetPodUid": deadUID, "receivingPodUid": deadUID}
			}
			check(t, db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: gw, UID: item.uid, Slug: item.slug, Source: "migrate-user", State: "quiescing",
				Epoch: 1, CreatedAt: 10, UpdatedAt: 5000, UpdatedByOperationID: &owner, SharedSurgeForwardRecovery: marker,
			}))
			check(t, db.Users.Patch(ctx, item.uid, map[string]any{
				"gateway":  map[string]any{"gatewayId": gw, "gatewayAssignedAt": 10},
				"openclaw": map[string]any{"status": "complete"},
			}, nil))
			check(t, db.Users.SetFence(ctx, item.uid, "migration", map[string]any{"operationId": deadOwner, "startedAt": 5000, "state": "moving"}, "absent"))
		}
		root, err := db.Gateways.GetRoot(ctx, gw)
		check(t, err)

		dep := sharedFixtureDeployment(gw, "dep-uid", "2", 2, 2)
		rs1 := sharedFixtureRS(gw, "rs-1", "rs-1-uid", "dep-uid", "1", "hash-1")
		rs2 := sharedFixtureRS(gw, "rs-2", "rs-2-uid", "dep-uid", "2", "hash-2")
		podSource := sharedFixturePod(gw, "pod-source", sourceUID, "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, sourceReady)
		podSourceOff := sharedFixturePod(gw, "pod-source", sourceUID, "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, false)
		podDead := sharedFixturePod(gw, "pod-dead", deadUID, "10.0.0.3", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
		podTarget := sharedFixturePod(gw, "pod-target", targetUID, "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
		tr := &sharedTopologyTransport{dep: &dep, rss: []kube.K8sObject{rs1, rs2}, pods: []kube.K8sObject{podSource, podTarget}}
		k8s := kube.NewClient("ns", tr)
		cache := kube.NewFleetInformerCache(k8s, func() time.Time { return time.UnixMilli(nowMs) })
		check(t, cache.SyncOnce(ctx))

		var handoffs []string
		var quiesceCalls []quiesceCall
		var logs bytes.Buffer
		surgeClient := &surge.SurgeRuntimeClient{
			PrivateKey: privPEM,
			Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				isSource := req.URL.Host == "10.0.0.1:3003"
				podUID := targetUID
				customers := []string{}
				released := false
				if isSource {
					podUID = sourceUID
					customers = []string{"alice", "bob"}
					released = true
				}
				if req.URL.Host == "10.0.0.3:3003" {
					podUID = deadUID
				}
				w := httptest.NewRecorder()
				switch req.URL.Path {
				case "/health":
					w.WriteString(fmt.Sprintf(`{"podUid":%q,"status":"ready"}`, podUID))
				case "/surge-ready":
					if released {
						w.WriteString(`{"handoffReleased":true,"openclawUp":true}`)
					} else {
						w.WriteHeader(http.StatusServiceUnavailable)
						w.WriteString(`{"handoffReleased":false,"openclawUp":true}`)
					}
				case "/fleet-state/" + gw:
					b, _ := json.Marshal(map[string]any{
						"gatewayId": gw, "podUid": podUID, "startedAt": 20_000, "status": "ready",
						"version": "876d077-oc2026.12.16", "customers": customers, "migratingIn": []string{}, "finishedImports": map[string]string{},
					})
					w.Write(b)
				case "/quiesce/" + gw:
					var body struct {
						MigrationID string `json:"migrationId"`
						Slug        string `json:"slug"`
					}
					_ = json.NewDecoder(req.Body).Decode(&body)
					quiesceCalls = append(quiesceCalls, quiesceCall{migrationID: body.MigrationID, slug: body.Slug})
					w.WriteString(`{"drained":true}`)
				case "/complete-surge-handoff/" + gw:
					handoffs = append(handoffs, req.URL.Host)
					w.WriteString(`{"ok":true}`)
				default:
					w.WriteHeader(http.StatusConflict)
					w.WriteString(`{"error":"fixture-stop","message":"stopped after quiesce"}`)
				}
				res := w.Result()
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				res.Body = io.NopCloser(strings.NewReader(string(body)))
				return res, nil
			}),
		}
		d := &deploymentReconciler{
			store: db, k8s: k8s, cache: cache, surge: surgeClient, namespace: "ns", env: env,
			logger: servicelogger.New("fleet-controller-test", servicelogger.WithWriter(&logs)),
			now:    func() time.Time { return time.UnixMilli(nowMs) },
		}
		return fixture{
			db: db, root: root, tr: tr, cache: cache, d: d, handoffs: &handoffs,
			quiesceCalls: &quiesceCalls, logs: &logs, nowMs: &nowMs,
			podSource: podSource, podSourceOff: podSourceOff, podDead: podDead, podTarget: podTarget,
			rs1: rs1, rs2: rs2,
		}
	}

	snapshot := func(t *testing.T, f fixture) (map[string]map[string]any, map[string]string, map[string]map[string]any, map[string]*string) {
		t.Helper()
		migs := map[string]map[string]any{}
		states := map[string]string{}
		markers := map[string]map[string]any{}
		owners := map[string]*string{}
		rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
		check(t, err)
		for _, a := range rows {
			states[a.UID] = a.State
			markers[a.UID] = a.SharedSurgeForwardRecovery
			owners[a.UID] = a.UpdatedByOperationID
			u, err := f.db.Users.Get(ctx, a.UID)
			check(t, err)
			migs[a.UID] = u.Fences.Migration
		}
		return migs, states, markers, owners
	}

	assertUnchanged := func(t *testing.T, f fixture, wantMigs map[string]map[string]any, wantStates map[string]string, wantMarkers map[string]map[string]any, wantOwners map[string]*string) {
		t.Helper()
		if len(*f.handoffs) != 0 || len(*f.quiesceCalls) != 0 {
			t.Fatalf("expected 0 handoffs and 0 quiesce calls, got handoffs=%v quiesce=%v", *f.handoffs, *f.quiesceCalls)
		}
		rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
		check(t, err)
		for _, a := range rows {
			if a.State != wantStates[a.UID] || !reflect.DeepEqual(a.UpdatedByOperationID, wantOwners[a.UID]) || !reflect.DeepEqual(a.SharedSurgeForwardRecovery, wantMarkers[a.UID]) {
				t.Fatalf("assignment %s changed: %+v", a.UID, a)
			}
			u, err := f.db.Users.Get(ctx, a.UID)
			check(t, err)
			if !reflect.DeepEqual(u.Fences.Migration, wantMigs[a.UID]) {
				t.Fatalf("user %s migration fence changed: got %v want %v", a.UID, u.Fences.Migration, wantMigs[a.UID])
			}
		}
	}

	t.Run("existing login has room for both pods before handoff", func(t *testing.T) {
		f := newFixture(t, true, true, false)
		f.tr.pods = []kube.K8sObject{f.podSource, f.podDead}
		check(t, f.cache.SyncOnce(ctx))
		setLimit := func(n int) {
			_, err := pool.Exec(ctx, fmt.Sprintf("ALTER ROLE %s CONNECTION LIMIT %d", login, n))
			check(t, err)
		}
		defer setLimit(16)
		for _, n := range []int{0, 6, 8} {
			setLimit(n)
			migs, states, markers, owners := snapshot(t, f)
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || readLimit(t) != n {
				t.Fatalf("expected to preserve restricted login at %d and stop before quiesce, got %v", n, err)
			}
			assertUnchanged(t, f, migs, states, markers, owners)
		}
		setLimit(40)
		t.Run("missing slot membership", func(t *testing.T) {
			_, err := pool.Exec(ctx, "REVOKE "+owner+" FROM "+login)
			check(t, err)
			defer func() {
				_, err := pool.Exec(ctx, "GRANT "+owner+" TO "+login)
				check(t, err)
			}()
			migs, states, markers, owners := snapshot(t, f)
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || readLimit(t) != 40 {
				t.Fatalf("changed an unverified login or allowed handoff, got %v", err)
			}
			assertUnchanged(t, f, migs, states, markers, owners)
		})
		err := f.d.sharedReadiness(ctx, *f.root, payload)
		if err == nil || !strings.Contains(err.Error(), "fixture-stop") || len(*f.quiesceCalls) != 2 || readLimit(t) != 16 {
			t.Fatalf("existing login limit %d, quiesce calls %v, err %v", readLimit(t), *f.quiesceCalls, err)
		}
	})

	for _, tc := range []struct {
		name, change, restore string
		duringHealth          bool
	}{
		{"hold on retry", "ALTER ROLE " + login + " CONNECTION LIMIT 0", "ALTER ROLE " + login + " CONNECTION LIMIT 16", true},
		{"cannot assume owner", "GRANT " + owner + " TO " + login + " WITH INHERIT FALSE, SET FALSE", "GRANT " + owner + " TO " + login + " WITH INHERIT TRUE, SET TRUE", false},
		{"login disabled", "ALTER ROLE " + login + " NOLOGIN", "ALTER ROLE " + login + " LOGIN", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true, true, false)
			f.tr.pods = []kube.K8sObject{f.podSource, f.podDead}
			check(t, f.cache.SyncOnce(ctx))
			migs, states, markers, owners := snapshot(t, f)
			_, err := pool.Exec(ctx, "ALTER ROLE "+login+" CONNECTION LIMIT 16")
			check(t, err)
			defer func() {
				_, err := pool.Exec(ctx, tc.restore)
				check(t, err)
			}()
			changed := false
			change := func() error {
				_, err := pool.Exec(ctx, tc.change)
				changed = err == nil
				return err
			}
			if tc.duringHealth {
				base := f.d.surge.Transport
				f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
					if !changed && req.URL.Host == "10.0.0.3:3003" && req.URL.Path == "/fleet-state/"+gw {
						if err := change(); err != nil {
							return nil, err
						}
					}
					return base.RoundTrip(req)
				})
			} else {
				check(t, change())
			}
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || !changed {
				t.Fatalf("expected changed role to block handoff, changed=%t err=%v", changed, err)
			}
			assertUnchanged(t, f, migs, states, markers, owners)
		})
	}

	t.Run("membership protected during reservation", func(t *testing.T) {
		f := newFixture(t, true, true, false)
		_, err := pool.Exec(ctx, "ALTER ROLE "+login+" CONNECTION LIMIT 16")
		check(t, err)
		defer func() {
			_, err := pool.Exec(ctx, "GRANT "+owner+" TO "+login+" WITH SET TRUE")
			check(t, err)
		}()
		disable := func(ctx context.Context) error {
			_, err := pool.Exec(ctx, "SET LOCAL lock_timeout='300ms'; GRANT "+owner+" TO "+login+" WITH SET FALSE")
			return err
		}
		attempted := false
		err = f.d.withSharedLogin(ctx, *f.root, func(ctx context.Context) error {
			attempted = true
			err := disable(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				return fmt.Errorf("expected SET revoke to wait for reservation, got %v", err)
			}
			return nil
		})
		check(t, err)
		if !attempted {
			t.Fatal("reservation not attempted")
		}
		check(t, disable(ctx))
		if err := f.d.withSharedLogin(ctx, *f.root, func(context.Context) error { return nil }); err == nil {
			t.Fatal("subsequent reservation ignored lost SET permission")
		}
	})

	t.Run("guard disconnect after reservation", func(t *testing.T) {
		f := newFixture(t, true, true, false)
		_, err := pool.Exec(ctx, "ALTER ROLE "+login+" CONNECTION LIMIT 16")
		check(t, err)
		// Only this fixture's guard connection has this application name.
		u, err := url.Parse(dsn)
		check(t, err)
		q := u.Query()
		q.Set("application_name", gw)
		u.RawQuery = q.Encode()
		f.d.env = map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": u.String(), "OPENCLAW_AGENT_STORE_CLIENT_DSN": env["OPENCLAW_AGENT_STORE_CLIENT_DSN"]}
		reserved := false
		err = f.d.withSharedLogin(ctx, *f.root, func(ctx context.Context) error {
			return pool.QueryRow(ctx, "SELECT pg_terminate_backend(pid,3000) FROM pg_stat_activity WHERE application_name=$1 AND usename=current_user AND datname=current_database()", gw).Scan(&reserved)
		})
		if err != nil || !reserved {
			t.Fatalf("lost completed reservation after guard disconnected: reserved=%t error=%v", reserved, err)
		}
	})

	t.Run("two grantors of one slot owner", func(t *testing.T) {
		f := newFixture(t, true, true, false)
		f.tr.pods = []kube.K8sObject{f.podSource, f.podDead}
		check(t, f.cache.SyncOnce(ctx))
		grantor := fmt.Sprintf("fixture_%x", time.Now().UnixNano())
		// The non-superuser CI owner can administer roles it creates but
		// needs explicit SET permission to act as the second grantor.
		_, err := pool.Exec(ctx, "CREATE ROLE "+grantor+
			"; GRANT "+grantor+" TO CURRENT_USER WITH SET TRUE"+
			"; GRANT "+owner+" TO "+grantor+" WITH ADMIN OPTION"+
			"; SET LOCAL ROLE "+grantor+
			"; GRANT "+owner+" TO "+login)
		check(t, err)
		defer func() {
			_, err := pool.Exec(ctx, "REVOKE "+owner+" FROM "+grantor+" CASCADE; DROP ROLE "+grantor)
			check(t, err)
		}()
		var grants int
		check(t, pool.QueryRow(ctx, "SELECT count(DISTINCT grantor) FROM pg_auth_members WHERE member=$1::text::regrole AND roleid=$2::text::regrole", login, owner).Scan(&grants))
		if grants != 2 {
			t.Fatalf("expected two distinct grantors, got %d", grants)
		}
		err = f.d.sharedReadiness(ctx, *f.root, payload)
		if err == nil || !strings.Contains(err.Error(), "fixture-stop") || len(*f.quiesceCalls) != 2 {
			t.Fatalf("single owner rejected: quiesce calls %v, err %v", *f.quiesceCalls, err)
		}
	})

	t.Run("legacy standby without import receipts", func(t *testing.T) {
		f := newFixture(t, true, true, false)
		f.tr.pods = []kube.K8sObject{f.podSource, f.podDead}
		check(t, f.cache.SyncOnce(ctx))
		base := f.d.surge.Transport
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "10.0.0.3:3003" || req.URL.Path != "/fleet-state/"+gw {
				return base.RoundTrip(req)
			}
			w := httptest.NewRecorder()
			_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": gw, "podUid": deadUID, "startedAt": 20000, "status": "ready", "version": "876d077-oc2026.12.16", "customers": []string{}, "migratingIn": []string{}})
			return w.Result(), nil
		})
		if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || len(*f.quiesceCalls) != 0 || len(*f.handoffs) != 0 {
			t.Fatalf("legacy standby allowed quiescence: calls=%v err=%v", *f.quiesceCalls, err)
		}
	})

	t.Run("resume interrupted handoff on the same standby", func(t *testing.T) {
		f := newFixture(t, true, true, true)
		f.tr.pods = []kube.K8sObject{f.podSource, f.podDead}
		check(t, f.cache.SyncOnce(ctx))
		base := f.d.surge.Transport
		receipts := map[string]string{"alice": deadOwner}
		standby := deadUID
		source := []string{"bob"}
		target := []string{"alice"}
		pins := []string{"alice"}
		var readsUntilLatePin, readsUntilRemount, readsUntilImport int
		var activateOK, finishDuringExport bool
		finishBob := func() {
			source = []string{}
			target = []string{"bob", "alice"}
			pins = target
			receipts["bob"] = deadOwner
		}
		released := false
		activated := []string{}
		var phases []string
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch req.URL.Path {
			case "/surge-ready":
				if !released {
					return base.RoundTrip(req)
				}
				w.WriteString(`{"handoffReleased":true,"openclawUp":true}`)
			case "/fleet-state/" + gw:
				pod, mounted, migrating, finished := standby, target, pins, receipts
				if req.URL.Host == "10.0.0.1:3003" {
					pod, mounted, migrating, finished = sourceUID, source, []string{}, nil
					if readsUntilRemount > 0 {
						readsUntilRemount--
						if readsUntilRemount == 0 {
							mounted = []string{"alice"}
						}
					}
				} else if readsUntilImport > 0 {
					readsUntilImport--
					if readsUntilImport == 0 {
						// Finish after encoding this stale observation.
						defer finishBob()
					}
				} else if readsUntilLatePin > 0 {
					readsUntilLatePin--
					if readsUntilLatePin == 0 {
						migrating = append(migrating, "eve")
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": gw, "podUid": pod, "startedAt": 20000, "status": "ready", "version": "876d077-oc2026.12.16", "customers": mounted, "migratingIn": migrating, "finishedImports": finished})
			case "/scheduler/" + gw, "/prepare-rsync-import/" + gw, "/activate-import/" + gw:
				var b struct{ Slug, MigrationID, Phase, Mode string }
				_ = json.NewDecoder(req.Body).Decode(&b)
				if b.Phase == "activate" && released {
					activated = append(activated, b.Slug)
					_ = json.NewEncoder(w).Encode(surge.SchedulerMigrationResult{OperationID: b.MigrationID, Phase: b.Phase, Drained: true, AgentIDs: []string{"octogee-" + b.Slug + "-coach"}})
					break
				}
				if b.Slug != "bob" {
					t.Fatalf("replayed completed import for %s", b.Slug)
				}
				if b.Phase == "" {
					if req.URL.Path == "/activate-import/"+gw && b.MigrationID == deadOwner {
						b.Mode = "activate"
					}
					phases = append(phases, b.Mode)
					if activateOK && b.Mode == "activate" {
						finishBob()
						_ = json.NewEncoder(w).Encode(map[string]any{"imported": true, "migrationId": deadOwner, "slug": "bob"})
						break
					}
					w.WriteHeader(http.StatusConflict)
					w.WriteString(`{"error":"fixture-stop"}`)
					break
				}
				phases = append(phases, b.Phase)
				ids := []string{"octogee-bob-coach"}
				result := surge.SchedulerMigrationResult{OperationID: b.MigrationID, Phase: b.Phase, Drained: true, AgentIDs: ids}
				if b.Phase == "export" {
					if finishDuringExport {
						finishBob()
					}
					result.Snapshot = &surge.SchedulerSnapshot{Version: 1, OperationID: b.MigrationID, AgentIDs: ids, Jobs: []any{}, Scratch: []any{}}
				}
				_ = json.NewEncoder(w).Encode(result)
			default:
				return base.RoundTrip(req)
			}
			return w.Result(), nil
		})
		refuse := func() {
			t.Helper()
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || len(*f.quiesceCalls) != 0 || len(*f.handoffs) != 0 || len(phases) != 0 {
				t.Fatalf("unproven handoff proceeded: %v", err)
			}
		}
		t.Run("duplicate mount masks foreign receipt", func(t *testing.T) {
			target = []string{"alice", "alice"}
			receipts["eve"] = deadOwner
			defer func() { target = []string{"alice"}; delete(receipts, "eve") }()
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || len(*f.quiesceCalls) != 0 || len(*f.handoffs) != 0 || len(phases) != 0 {
				t.Fatalf("accepted duplicate mount with foreign receipt: calls=%v err=%v", *f.quiesceCalls, err)
			}
		})
		receipts["alice"] = targetOwner
		refuse()
		receipts["alice"] = deadOwner
		standby = targetUID
		refuse()
		standby = deadUID
		source = []string{"alice", "bob"}
		refuse()
		source = []string{"bob"}
		pins = []string{}
		refuse()
		pins = []string{"alice"}
		source = []string{}
		refuse()
		source = []string{"bob"}
		target = []string{"alice", "eve"}
		refuse()
		target = []string{"alice"}
		// A matching import without a durable forward marker is insufficient.
		source = []string{}
		target = []string{"alice", "bob"}
		pins = target
		receipts["bob"] = deadOwner
		refuse()
		delete(receipts, "bob")
		target = []string{"alice"}
		pins = target
		source = []string{"bob"}
		err := f.d.sharedReadiness(ctx, *f.root, payload)
		if err == nil || !strings.Contains(err.Error(), "fixture-stop") || !reflect.DeepEqual(phases, []string{"export", "stage", "keys"}) || len(*f.quiesceCalls) != 1 || (*f.quiesceCalls)[0].slug != "bob" || len(*f.handoffs) != 0 {
			t.Fatalf("pending transfer not safely resumed: %v, phases=%v quiesce=%v", err, phases, *f.quiesceCalls)
		}
		for _, duringExport := range []bool{false, true} {
			t.Run(fmt.Sprintf("competing import during export %t", duringExport), func(t *testing.T) {
				phases = nil
				source, target = []string{"bob"}, []string{"alice"}
				pins = target
				delete(receipts, "bob")
				finishDuringExport = duringExport
				var want []string
				if duringExport {
					want = []string{"export"}
				} else {
					readsUntilImport = 2
				}
				err := f.d.sharedReadiness(ctx, *f.root, payload)
				if err == nil || receipts["bob"] != deadOwner || !reflect.DeepEqual(phases, want) || len(*f.handoffs) != 0 {
					t.Errorf("replayed scheduler against completed import: phases=%v handoffs=%v err=%v", phases, *f.handoffs, err)
				}
			})
		}
		finishDuringExport = false
		delete(receipts, "bob")
		target = []string{"alice"}
		// An unfinished publication has a pin but no completion receipt.
		// Its final import must still run, without sending keys again.
		pins = []string{"alice", "bob"}
		source = []string{}
		phases = nil
		err = f.d.sharedReadiness(ctx, *f.root, payload)
		if err == nil || !strings.Contains(err.Error(), "fixture-stop") || !reflect.DeepEqual(phases, []string{"activate"}) || len(*f.handoffs) != 0 {
			t.Fatalf("pending publication not retried: %v, phases=%v", err, phases)
		}
		// A positive activation receipt must release the standby in this pass.
		activateOK = true
		phases = nil
		check(t, f.d.sharedReadiness(ctx, *f.root, payload))
		if len(*f.handoffs) != 1 || !reflect.DeepEqual(phases, []string{"activate"}) {
			t.Fatalf("successful activation did not release directly: phases=%v handoffs=%v", phases, *f.handoffs)
		}
		// Retry with completed imports after losing the handoff reply.
		*f.handoffs = nil
		for _, read := range []int{2, 3} {
			t.Run(fmt.Sprintf("source remount on read %d", read), func(t *testing.T) {
				readsUntilRemount = read
				if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || len(*f.handoffs) != 0 || readsUntilRemount != 0 {
					t.Errorf("released with source remount: handoffs=%v err=%v", *f.handoffs, err)
				}
				readsUntilRemount = 0
				*f.handoffs = nil
			})
		}
		// The standby reports another pin after reservation and transfer
		// selection. The original two receipts no longer cover its roster.
		readsUntilLatePin = 3
		if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil || len(*f.handoffs) != 0 {
			t.Fatalf("released standby with a late unverified import: handoffs=%v err=%v", *f.handoffs, err)
		}
		check(t, f.d.sharedReadiness(ctx, *f.root, payload))
		if len(*f.handoffs) != 1 || len(phases) != 1 || len(*f.quiesceCalls) != 1 {
			t.Fatalf("completed imports replayed or not released: handoffs=%v phases=%v quiesce=%v", *f.handoffs, phases, *f.quiesceCalls)
		}

		// The gateway clears completed pins only after assignments serve.
		released = true
		f.tr.pods = []kube.K8sObject{sharedFixturePod(gw, "pod-dead", deadUID, "10.0.0.3", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, true)}
		check(t, f.cache.SyncOnce(ctx))
		receipts["bob"] = targetOwner
		if err := f.d.activateShared(ctx, *f.root); err == nil || len(activated) > 0 {
			t.Fatal("released scheduler with foreign receipt")
		}
		receipts["bob"] = deadOwner
		check(t, f.d.activateShared(ctx, *f.root))
		if len(activated) != 2 {
			t.Fatalf("scheduler activation missing: %v", activated)
		}
		rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
		check(t, err)
		for _, a := range rows {
			if a.State != "serving" || a.SharedSurgeForwardRecovery != nil {
				t.Fatalf("did not restore serving assignment for %s", a.Slug)
			}
		}

	})

	for _, tc := range []struct {
		name           string
		partialForward bool
	}{
		{name: "source ready recovers dead standby reserve with fresh heartbeat and re-reserves for replacement", partialForward: false},
		{name: "source ready recovers dead standby partial forward with fresh heartbeat and re-reserves for replacement", partialForward: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true, true, tc.partialForward)
			err := f.d.sharedReadiness(ctx, *f.root, payload)
			if err == nil || !strings.Contains(err.Error(), "fixture-stop") {
				t.Fatalf("expected surge to recover dead owner, re-reserve target, quiesce, and hit fixture-stop, got err=%v", err)
			}
			if len(*f.quiesceCalls) != 2 {
				t.Fatalf("expected 2 quiesce calls for %s, got %+v", targetOwner, *f.quiesceCalls)
			}
			for _, qc := range *f.quiesceCalls {
				if qc.migrationID != targetOwner {
					t.Fatalf("expected quiesce migrationId %q, got %+v", targetOwner, qc)
				}
			}
			rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
			check(t, err)
			for _, a := range rows {
				if a.State != "quiescing" || value(a.UpdatedByOperationID) != targetOwner || a.SharedSurgeForwardRecovery != nil || a.UpdatedAt <= 5000 {
					t.Fatalf("assignment %s not re-reserved for %s: %+v", a.UID, targetOwner, a)
				}
				u, err := f.db.Users.Get(ctx, a.UID)
				check(t, err)
				if u.Fences.Migration == nil || u.Fences.Migration["operationId"] != targetOwner || u.Fences.Migration["state"] != "moving" {
					t.Fatalf("user %s migration fence not re-reserved for %s: %v", a.UID, targetOwner, u.Fences.Migration)
				}
			}
			logText := f.logs.String()
			for _, want := range []string{"recovered dead shared surge reservation", deadOwner, targetUID} {
				if !strings.Contains(logText, want) {
					t.Fatalf("expected log %q in %q", want, logText)
				}
			}
		})
	}

	t.Run("source ready normal resume for live target does not recover or disturb owner", func(t *testing.T) {
		f := newFixture(t, true, true, false)
		f.tr.pods = []kube.K8sObject{f.podSource, f.podDead}
		check(t, f.cache.SyncOnce(ctx))
		err := f.d.sharedReadiness(ctx, *f.root, payload)
		if err == nil || !strings.Contains(err.Error(), "fixture-stop") {
			t.Fatalf("expected normal resume to proceed to quiesce and hit fixture-stop, got err=%v", err)
		}
		if strings.Contains(f.logs.String(), "recovered dead shared surge reservation") {
			t.Fatalf("must not log dead-owner recovery on normal resume: %s", f.logs.String())
		}
		if len(*f.quiesceCalls) != 2 || (*f.quiesceCalls)[0].migrationID != deadOwner {
			t.Fatalf("expected quiesce calls for %q, got %+v", deadOwner, *f.quiesceCalls)
		}
	})

	t.Run("two unready pods recover dead surge owner after heartbeat expiry then release sole pod", func(t *testing.T) {
		f := newFixture(t, false, false, true)
		err := f.d.sharedReadiness(ctx, *f.root, payload)
		if err == nil || !strings.Contains(err.Error(), "source pod unavailable") {
			t.Fatalf("expected source pod unavailable refusal while 2 unready pods remain, got err=%v", err)
		}
		if len(*f.handoffs) != 0 {
			t.Fatalf("expected 0 handoffs while 2 unready pods remain, got %v", *f.handoffs)
		}
		rows, err := f.db.Gateways.ListAssignments(ctx, gw, 0)
		check(t, err)
		for _, a := range rows {
			if a.State != "serving" || a.SharedSurgeForwardRecovery != nil || a.UpdatedAt <= 5000 {
				t.Fatalf("assignment %s not cleanly recovered: %+v", a.UID, a)
			}
			u, err := f.db.Users.Get(ctx, a.UID)
			check(t, err)
			if u.Fences.Migration != nil {
				t.Fatalf("user %s migration fence not cleared: %v", a.UID, u.Fences.Migration)
			}
		}
		if !strings.Contains(f.logs.String(), "recovered dead shared surge reservation") {
			t.Fatalf("expected dead-owner recovery log, got %s", f.logs.String())
		}

		// Once superseded unready pod is removed, sole remaining target pod releases cleanly.
		f.tr.pods = []kube.K8sObject{f.podTarget}
		check(t, f.cache.SyncOnce(ctx))
		check(t, f.d.sharedReadiness(ctx, *f.root, payload))
		if len(*f.handoffs) != 1 || (*f.handoffs)[0] != "10.0.0.2:3003" {
			t.Fatalf("expected single handoff to 10.0.0.2:3003, got %v", *f.handoffs)
		}
	})

	negativeCases := []struct {
		name           string
		sourceReady    bool
		freshHeartbeat bool
		partialForward bool
		setup          func(t *testing.T, f *fixture)
	}{
		{
			name:           "source ready refuses when dead pod UID is still present in observed pods",
			sourceReady:    true,
			freshHeartbeat: true,
			setup: func(t *testing.T, f *fixture) {
				liveOwnerPod := sharedFixturePod(gw, "pod-source", deadUID, "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, true)
				f.tr.pods = []kube.K8sObject{liveOwnerPod, f.podTarget}
				check(t, f.cache.SyncOnce(ctx))
			},
		},
		{
			name:           "source ready refuses non-surge migrate-user operation id",
			sourceReady:    true,
			freshHeartbeat: true,
			setup: func(t *testing.T, f *fixture) {
				nonSurge := "migrate-user-" + gw + "-u1"
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-1", map[string]any{"updatedByOperationId": nonSurge}, nil))
				check(t, f.db.Users.SetFence(ctx, "u-1", "migration", map[string]any{"operationId": nonSurge, "startedAt": 5000, "state": "moving"}, nil))
			},
		},
		{
			name:           "source ready refuses when fresh kubernetes list still contains dead pod",
			sourceReady:    true,
			freshHeartbeat: true,
			setup: func(t *testing.T, f *fixture) {
				f.tr.pods = []kube.K8sObject{f.podSource, f.podDead, f.podTarget}
			},
		},
		{
			name:           "source ready refuses when fresh kubernetes list is empty",
			sourceReady:    true,
			freshHeartbeat: true,
			setup: func(t *testing.T, f *fixture) {
				f.tr.pods = nil
			},
		},
		{
			name:           "two unready pods refuse when serving heartbeat is fresh",
			sourceReady:    false,
			freshHeartbeat: true,
			setup:          func(t *testing.T, f *fixture) {},
		},
		{
			name:           "two unready pods refuse when fresh kubernetes list still contains dead pod",
			sourceReady:    false,
			freshHeartbeat: false,
			setup: func(t *testing.T, f *fixture) {
				f.tr.pods = []kube.K8sObject{f.podSourceOff, f.podDead, f.podTarget}
			},
		},
		{
			name:           "two unready pods refuse non-surge operation id",
			sourceReady:    false,
			freshHeartbeat: false,
			setup: func(t *testing.T, f *fixture) {
				nonSurge := "migrate-user-" + gw + "-u1"
				check(t, f.db.Gateways.PatchAssignment(ctx, gw, "u-1", map[string]any{"updatedByOperationId": nonSurge}, nil))
				check(t, f.db.Users.SetFence(ctx, "u-1", "migration", map[string]any{"operationId": nonSurge, "startedAt": 5000, "state": "moving"}, nil))
			},
		},
	}

	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.sourceReady, tc.freshHeartbeat, tc.partialForward)
			tc.setup(t, &f)
			wantMigs, wantStates, wantMarkers, wantOwners := snapshot(t, f)
			if err := f.d.sharedReadiness(ctx, *f.root, payload); err == nil {
				t.Fatalf("%s: expected refusal error, got nil", tc.name)
			}
			if strings.Contains(f.logs.String(), "recovered dead shared surge reservation") {
				t.Fatalf("%s: must not recover dead owner: %s", tc.name, f.logs.String())
			}
			assertUnchanged(t, f, wantMigs, wantStates, wantMarkers, wantOwners)
		})
	}
}
