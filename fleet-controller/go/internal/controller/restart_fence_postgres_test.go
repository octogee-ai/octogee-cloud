package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func fixtureRegistry(t *testing.T, sha string) *registryAuthority {
	repo := "us-central1-docker.pkg.dev/test/repo"
	digest := func(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }
	payload, _ := json.Marshal(map[string]any{"sourceSha": sha, "repository": repo, "openclawVersion": "2026.12.13", "openclawSourceSha": sha, "surfaces": map[string]any{"gateway": map[string]string{"octogee-gateway": digest('b'), "gateway-edge": digest('c'), "octogee-gateway-builder": digest('d')}, "platform": map[string]string{}}})
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "release-digest-manifest.json", Size: int64(len(payload)), Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	tw.Write(payload)
	tw.Close()
	gz.Close()
	layer := buf.Bytes()
	manifest, _ := json.Marshal(map[string]any{"layers": []map[string]string{{"digest": contentDigest(layer)}}})
	md := contentDigest(manifest)
	rt := registryTransport(func(r *http.Request) (*http.Response, error) {
		var data []byte
		switch {
		case strings.HasSuffix(r.URL.Path, "/tags/"+sha):
			data = []byte(`{"version":"repo/versions/` + md + `"}`)
		case strings.HasSuffix(r.URL.Path, "/manifests/"+md):
			data = manifest
		case strings.Contains(r.URL.Path, "/blobs/"):
			data = layer
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	return &registryAuthority{cfg: registryConfig{ProjectID: "test", Location: "us-central1", Repository: "repo"}, tokens: compute.StaticTokenProvider{Token: "fixture"}, client: &http.Client{Transport: rt}}
}

// One gateway pod owned by a Deployment through its ReplicaSet. replace
// models the pod being rescheduled (node preemption, eviction): the
// Deployment starts a new pod from its unchanged template.
type sharedGatewayWorkload struct {
	mu                             sync.Mutex
	gw                             string
	podUID                         string
	images                         recoveryMap
	rsImages, depImages, podImages recoveryMap
	mutations                      int
	// Transient observations of the same pod.
	notReady, listFails, surging, terminating, paused bool
}

func (w *sharedGatewayWorkload) set(f func(*sharedGatewayWorkload)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f(w)
}

func (w *sharedGatewayWorkload) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if req.Method != http.MethodGet {
		w.mutations++
		return &kube.HTTPResponse{Status: 405, Body: []byte(`{}`)}, nil
	}
	yes := true
	statuses := []any{}
	specOf := func(images recoveryMap) recoveryMap {
		if images == nil {
			images = w.images
		}
		containers := []any{}
		for _, name := range []string{"gateway", "gateway-edge"} {
			containers = append(containers, recoveryMap{"name": name, "image": images[name], "volumeMounts": []any{recoveryMap{"name": "data", "mountPath": "/home/node"}}})
		}
		return recoveryMap{"volumes": []any{recoveryMap{"name": "data", "emptyDir": recoveryMap{}}}, "containers": containers}
	}
	podImages := w.podImages
	if podImages == nil {
		podImages = w.images
	}
	for _, name := range []string{"gateway", "gateway-edge"} {
		statuses = append(statuses, recoveryMap{"name": name, "imageID": podImages[name], "ready": !w.notReady, "containerID": "containerd://" + name, "state": recoveryMap{"running": recoveryMap{}}})
	}
	spec := specOf(w.podImages)
	rs := "octogee-gateway-" + w.gw + "-rs"
	var body any
	switch {
	case strings.Contains(req.Path, "/pods"):
		if w.listFails {
			return &kube.HTTPResponse{Status: 503, Body: []byte(`{"reason":"ServiceUnavailable"}`)}, nil
		}
		pod := func(uid string) kube.K8sObject {
			return kube.K8sObject{Metadata: kube.ObjectMeta{Name: "pod-" + uid, Namespace: "fixture", UID: uid, ResourceVersion: "1", Labels: map[string]string{"gateway-id": w.gw, "gateway-instance": w.gw}, OwnerReferences: []kube.OwnerReference{{Kind: "ReplicaSet", Name: rs, UID: "rs-uid", Controller: &yes}}}, Spec: spec, Status: recoveryMap{"phase": "Running", "podIP": "10.0.0.9", "containerStatuses": statuses, "conditions": []any{recoveryMap{"type": "Ready", "status": "True"}}}}
		}
		current := pod(w.podUID)
		if w.terminating {
			current.Metadata.DeletionTimestamp = "2026-12-15T00:00:00Z"
		}
		items := []any{current}
		if w.surging {
			items = append(items, pod(w.podUID+"-next"))
		}
		body = recoveryMap{"metadata": recoveryMap{"resourceVersion": "1"}, "items": items}
	case strings.Contains(req.Path, "/replicasets/"):
		body = kube.K8sObject{Metadata: kube.ObjectMeta{Name: rs, Namespace: "fixture", UID: "rs-uid", ResourceVersion: "1", OwnerReferences: []kube.OwnerReference{{Kind: "Deployment", Name: "octogee-gateway-" + w.gw, UID: "dep-uid", Controller: &yes}}}, Spec: recoveryMap{"replicas": 1, "template": recoveryMap{"spec": specOf(w.rsImages)}}}
	case strings.Contains(req.Path, "/deployments/"):
		body = kube.K8sObject{Metadata: kube.ObjectMeta{Name: "octogee-gateway-" + w.gw, Namespace: "fixture", UID: "dep-uid", ResourceVersion: "1"}, Spec: recoveryMap{"replicas": 1, "paused": w.paused, "strategy": recoveryMap{"type": "RollingUpdate", "rollingUpdate": recoveryMap{"maxSurge": 1, "maxUnavailable": 0}}, "template": recoveryMap{"spec": specOf(w.depImages)}}}
	default:
		return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &kube.HTTPResponse{Status: 200, Body: raw}, nil
}

// A restore recovery claims the gateway's runtime restart fence for the pod
// that holds the user's restored home. If that pod is replaced, the
// recovery can never finish. It must still end in bounded time and leave
// the gateway to its other owners: rollouts, moves and retirement skip a
// fenced gateway, and the supersede route needs a failed predecessor.
func TestPostgresRestoreRecoveryEndsWhenItsPodIsReplaced(t *testing.T) {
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
	// No step of this test may reach a real cluster through kubectl.
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_fence_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	const gw, uid, slug, move = "shared-restore", "restore-user", "restore", "return-held"
	sha := strings.Repeat("a", 40)
	registry := fixtureRegistry(t, sha)
	resolved, err := registry.ResolveBySourceSHA(ctx, sha)
	check(err)
	payload := resolved.Payload
	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: gw, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: uid, Slug: slug, Epoch: 8, State: "serving", Source: "migrate-user", CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": gw, "gatewayAssignedAt": 2}}, nil))
	m := recoveryMap{"uid": uid, "slug": slug, "fromGatewayId": "return-builder", "toGatewayId": gw}
	intent := recoveryMap{"phase": "dispatched", "uid": uid, "slug": slug, "operationId": move, "fromGatewayId": "return-builder", "gatewayId": gw, "assignmentEpoch": 8, "attemptId": "a1", "claimStartedAt": 2, "dispatchedAt": 3}
	check(db.Journal.CreateOperation(ctx, recoveryMap{"id": move, "kind": "migrate-user", "createdAt": 1, "status": "pending", "inputUid": uid, "input": m, "steps": []any{}, "cutoverCommittedAt": 2, "schedulerHandoff": m, "restoreAttempt": intent}))
	check(db.Users.SetFence(ctx, uid, "restoreFence", intent, "absent"))

	clock := time.Now()
	now := func() time.Time { return clock }
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", ReleaseAuthority: registry, Now: now}).Handler()
	call := func(method, path, body string) (int, recoveryMap) {
		req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out recoveryMap
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, out := call("POST", "/gateways/"+gw+"/recover-restore", `{"sourceSha":"`+sha+`","operationId":"`+move+`","reauthorizeAttemptId":"a1"}`)
	if code != 202 {
		t.Fatalf("recover-restore %d %v", code, out)
	}
	recovery := textField(out, "operationId")

	original := recoveryMap{"gateway": "us-central1-docker.pkg.dev/test/repo/octogee-gateway:old@sha256:" + strings.Repeat("1", 64), "gateway-edge": "us-central1-docker.pkg.dev/test/repo/gateway-edge:old@sha256:" + strings.Repeat("2", 64)}
	workload := &sharedGatewayWorkload{gw: gw, podUID: "pod-1", images: original}
	d := &deploymentReconciler{store: db, now: now, namespace: "fixture", env: map[string]string{"BUILD_SHA": sha}, registry: registry, k8s: kube.NewClient("fixture", workload)}

	_ = d.operationTick(ctx)
	root, err := db.Gateways.GetRoot(ctx, gw)
	check(err)
	if root.RuntimeRestartFence["attemptId"] != recovery || root.RuntimeRestartFence["phase"] != "dispatched" || nestedMap(root.RuntimeRestartFence, "target")["podUid"] != "pod-1" {
		t.Fatalf("restore recovery did not claim the pod: %v", root.RuntimeRestartFence)
	}

	rounds := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			clock = clock.Add(10 * time.Minute)
			_ = d.operationTick(ctx)
			_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: now})
			check(err)
			_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: clock.UnixMilli(), Now: now})
			check(err)
		}
	}
	read := func() (*platformstate.OperationRecord, *platformstate.GatewayRoot) {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, recovery)
		check(err)
		root, err := db.Gateways.GetRoot(ctx, gw)
		check(err)
		return op, root
	}
	for _, transient := range []struct {
		name  string
		apply func(*sharedGatewayWorkload)
	}{
		{"restarting containers", func(w *sharedGatewayWorkload) { w.notReady = true }},
		{"unreadable pod list", func(w *sharedGatewayWorkload) { w.listFails = true }},
		{"surge pod beside it", func(w *sharedGatewayWorkload) { w.surging = true }},
		{"terminating", func(w *sharedGatewayWorkload) { w.terminating = true }},
	} {
		workload.set(transient.apply)
		rounds(6)
		op, root := read()
		if op.Status != "running" || root.RuntimeRestartFence["attemptId"] != recovery || nestedMap(root.RuntimeRestartFence, "target")["podUid"] != "pod-1" {
			t.Fatalf("%s ended the recovery: %s %v", transient.name, op.Status, op.Error)
		}
		workload.set(func(w *sharedGatewayWorkload) {
			w.notReady, w.listFails, w.surging, w.terminating = false, false, false, false
		})
	}

	workload.set(func(w *sharedGatewayWorkload) { w.podUID = "pod-2" })
	started := clock
	rounds(36)
	op, root := read()
	t.Logf("after %s: recovery status=%s attempts=%v error=%q; fence=%v; kubernetes writes=%d", clock.Sub(started), op.Status, ptrInt(op.Attempts), ptrString(op.Error), root.RuntimeRestartFence != nil, workload.mutations)
	if op.Status != "failed" || op.Error == nil || *op.Error != "restore recovery pod was replaced; its restored home is gone" || op.CompletedAt == nil || *op.CompletedAt > started.Add(10*time.Minute).UnixMilli() {
		t.Fatalf("restore recovery for a replaced pod did not fail with its reason on the next tick: %s %v", op.Status, op.Error)
	}
	if root.RuntimeRestartFence != nil {
		t.Fatalf("failed restore recovery still fences the gateway: %v", root.RuntimeRestartFence)
	}

	runner := &captureHelm{}
	helmd := deploymentReconciler{store: db, runner: runner, namespace: "fixture", chart: "/test", chartFP: "fingerprint", now: now,
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:      func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	rel, err := db.Gateways.GetRelease(ctx, gw, root.DesiredRelease)
	check(err)
	if err := helmd.reconcilePod(ctx, *root, rel, nil, nil, false); err != nil || len(runner.writes) != 1 {
		t.Fatalf("reconciler still skips the gateway: %v, %d writes", err, len(runner.writes))
	}
	if code, out := call("PATCH", "/gateways/"+gw, `{"desiredStatus":"running"}`); code != 202 {
		t.Fatalf("PATCH /gateways refused after the recovery failed: %d %v", code, out)
	}
	root, err = db.Gateways.GetRoot(ctx, gw)
	check(err)
	if err := db.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true}, func(tx *platformstate.Store) error {
		return adminapi.ClaimRetirement(ctx, tx, root, "retire-probe", "operator", clock.UnixMilli(), nil)
	}); err == nil || strings.Contains(err.Error(), "gateway unavailable for retirement") {
		t.Fatalf("retirement still refused for the fence, or accepted with a user assigned: %v", err)
	}
	queued := platformstate.OperationRecord{ID: "drain", Kind: "migrate-user", Status: "pending", CreatedAt: clock.UnixMilli(), Input: recoveryMap{"uid": "other", "fromGatewayId": gw, "toGatewayId": "shared-peer"}}
	listed, err := db.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	check(err)
	if picked := selectOperations(append(listed, queued), clock.UnixMilli()); !slices.ContainsFunc(picked, func(o platformstate.OperationRecord) bool { return o.ID == "drain" }) {
		t.Fatal("a move off the gateway is still locked out")
	}

	code, out = call("POST", "/gateways/"+gw+"/recover-restore", `{"sourceSha":"`+sha+`","operationId":"`+move+`","reauthorizeAttemptId":"a1","supersedeRecoveryId":"`+recovery+`"}`)
	if code != 409 {
		t.Fatalf("superseded a recovery that no longer holds a fence: %d %v", code, out)
	}
	code, out = call("POST", "/gateways/"+gw+"/recover-restore", `{"sourceSha":"`+sha+`","operationId":"`+move+`","reauthorizeAttemptId":"a1"}`)
	if code != 202 {
		t.Fatalf("a new recovery for the replacement pod was refused: %d %v", code, out)
	}
	retry := textField(out, "operationId")
	rounds(1)
	root, err = db.Gateways.GetRoot(ctx, gw)
	check(err)
	if root.RuntimeRestartFence["attemptId"] != retry || nestedMap(root.RuntimeRestartFence, "target")["podUid"] != "pod-2" {
		t.Fatalf("new recovery did not claim the replacement pod: %v", root.RuntimeRestartFence)
	}
	workload.set(func(w *sharedGatewayWorkload) {
		w.images = nestedMap(nestedMap(root.RuntimeRestartFence, "target"), "images")
	})
	rounds(1)
	done, err := db.Journal.GetOperation(ctx, retry)
	check(err)
	user, err := db.Users.Get(ctx, uid)
	check(err)
	a, err := db.Gateways.GetAssignment(ctx, gw, uid)
	check(err)
	root, err = db.Gateways.GetRoot(ctx, gw)
	check(err)
	if done.Status != "succeeded" || done.RestoreRuntimeRecovery["podUid"] != "pod-2" || root.RuntimeRestartFence != nil || user.Fences.RestoreFence["reauthorizedBy"] != retry || a.State != "serving" {
		t.Fatalf("recovery on the replacement pod did not complete: %s %v fence=%v", done.Status, done.Error, root.RuntimeRestartFence)
	}
}

func ptrString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func ptrInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
