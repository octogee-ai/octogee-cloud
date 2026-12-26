package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type crashableSharedWorkload struct {
	mu                             sync.Mutex
	gw, podUID                     string
	images                         recoveryMap
	rsImages, depImages, podImages recoveryMap
	statusImages                   recoveryMap
	paused                         bool
	crashLooping                   bool
	podNotReady                    bool
	missingImageID                 bool
	mismatchGatewayImageID         bool
	mismatchEdgeImageID            bool
}

func (w *crashableSharedWorkload) set(f func(*crashableSharedWorkload)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f(w)
}

func (w *crashableSharedWorkload) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if req.Method != http.MethodGet {
		return &kube.HTTPResponse{Status: 405, Body: []byte(`{}`)}, nil
	}
	yes := true
	specOf := func(images recoveryMap) recoveryMap {
		if images == nil {
			images = w.images
		}
		containers := []any{}
		for _, name := range []string{"gateway", "gateway-edge"} {
			containers = append(containers, recoveryMap{
				"name":         name,
				"image":        images[name],
				"volumeMounts": []any{recoveryMap{"name": "data", "mountPath": "/home/node"}},
			})
		}
		return recoveryMap{
			"volumes":    []any{recoveryMap{"name": "data", "emptyDir": recoveryMap{}}},
			"containers": containers,
		}
	}
	statusImages := w.statusImages
	if statusImages == nil {
		statusImages = w.podImages
	}
	if statusImages == nil {
		statusImages = w.images
	}
	statuses := []any{}
	for _, name := range []string{"gateway", "gateway-edge"} {
		imageID := textField(statusImages, name)
		if w.missingImageID && name == "gateway" {
			imageID = ""
		}
		if w.mismatchGatewayImageID && name == "gateway" {
			imageID = "us-central1-docker.pkg.dev/test/repo/octogee-gateway@sha256:" + strings.Repeat("9", 64)
		}
		if w.mismatchEdgeImageID && name == "gateway-edge" {
			imageID = "us-central1-docker.pkg.dev/test/repo/gateway-edge@sha256:" + strings.Repeat("8", 64)
		}
		state := recoveryMap{"running": recoveryMap{}}
		ready := !w.podNotReady
		if name == "gateway" && w.crashLooping {
			state = recoveryMap{"waiting": recoveryMap{"reason": "CrashLoopBackOff"}}
			ready = false
		}
		status := recoveryMap{
			"name":        name,
			"ready":       ready,
			"containerID": "containerd://" + name,
			"state":       state,
		}
		if imageID != "" {
			status["imageID"] = imageID
		}
		statuses = append(statuses, status)
	}
	readyCond := "True"
	if w.crashLooping || w.podNotReady {
		readyCond = "False"
	}
	rs := "octogee-gateway-" + w.gw + "-rs"
	var body any
	switch {
	case strings.Contains(req.Path, "/pods"):
		pod := kube.K8sObject{
			Metadata: kube.ObjectMeta{
				Name:            "pod-" + w.podUID,
				Namespace:       "fixture",
				UID:             w.podUID,
				ResourceVersion: "1",
				Labels:          map[string]string{"gateway-id": w.gw, "gateway-instance": w.gw},
				OwnerReferences: []kube.OwnerReference{{Kind: "ReplicaSet", Name: rs, UID: "rs-uid", Controller: &yes}},
			},
			Spec: specOf(w.podImages),
			Status: recoveryMap{
				"phase":             "Running",
				"podIP":             "10.0.0.9",
				"containerStatuses": statuses,
				"conditions":        []any{recoveryMap{"type": "Ready", "status": readyCond}},
			},
		}
		body = recoveryMap{"metadata": recoveryMap{"resourceVersion": "1"}, "items": []any{pod}}
	case strings.Contains(req.Path, "/replicasets/"):
		body = kube.K8sObject{
			Metadata: kube.ObjectMeta{
				Name:            rs,
				Namespace:       "fixture",
				UID:             "rs-uid",
				ResourceVersion: "1",
				OwnerReferences: []kube.OwnerReference{{Kind: "Deployment", Name: "octogee-gateway-" + w.gw, UID: "dep-uid", Controller: &yes}},
			},
			Spec: recoveryMap{"replicas": 1, "template": recoveryMap{"spec": specOf(w.rsImages)}},
		}
	case strings.Contains(req.Path, "/deployments/"):
		body = kube.K8sObject{
			Metadata: kube.ObjectMeta{
				Name:            "octogee-gateway-" + w.gw,
				Namespace:       "fixture",
				UID:             "dep-uid",
				ResourceVersion: "1",
			},
			Spec: recoveryMap{
				"replicas": 1,
				"paused":   w.paused,
				"strategy": recoveryMap{"type": "RollingUpdate", "rollingUpdate": recoveryMap{"maxSurge": 1, "maxUnavailable": 0}},
				"template": recoveryMap{"spec": specOf(w.depImages)},
			},
		}
	default:
		return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &kube.HTTPResponse{Status: 200, Body: raw}, nil
}

type sourceRecoveryFixture struct {
	ctx       context.Context
	db        *platformstate.Store
	gw, agent string
	sha       string
	registry  *registryAuthority
	workload  *crashableSharedWorkload
	d         *deploymentReconciler
	clock     *time.Time
	now       func() time.Time
	patchLog  string
	applied   int
	setExec   func(any)
	post      func(path, body string) (int, recoveryMap)
	call      func(string) (int, recoveryMap)
}

func newSourceRecoveryFixture(t *testing.T, schemaPrefix string) *sourceRecoveryFixture {
	t.Helper()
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
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("%s_%d", schemaPrefix, time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	t.Cleanup(func() {
		_, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	const gw, uid, slug, peer = "shared-recovery", "recover-user", "recover", "shared-recovery-peer"
	epoch := 7
	agent := "octogee-" + slug + "-coach"
	sha := strings.Repeat("a", 40)
	registry := fixtureRegistry(t, sha)
	resolved, err := registry.ResolveBySourceSHA(ctx, sha)
	check(err)
	payload := resolved.Payload

	bin := t.TempDir()
	replyFile, patchLog := filepath.Join(bin, "reply"), filepath.Join(bin, "patches")
	setExec := func(v any) {
		reply, err := json.Marshal(v)
		check(err)
		check(os.WriteFile(replyFile, append(reply, '\n'), 0o600))
	}
	setExec(map[string]any{"version": 1, "podUid": "pod-1", "agentIds": []string{agent}})
	check(os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!/bin/sh\nif [ \"$3\" = patch ]; then printf '%s\\t%s\\n' \"$4\" \"$8\" >> "+patchLog+"; exit 0; fi\nfor a in \"$@\"; do [ \"$a\" = exec ] && { while IFS= read -r l; do :; done; while IFS= read -r l; do printf '%s\\n' \"$l\"; done < "+replyFile+"; exit 0; }; done\nexit 1\n"), 0o700))
	t.Setenv("PATH", bin)

	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "draining", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: gw, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: resolved.PayloadHash}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: uid, Slug: slug, Epoch: epoch, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": gw, "gatewayAssignedAt": 2}}, nil))
	g := gw
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &g, AssignmentEpoch: &epoch, StoreID: "11111111-1111-1111-1111-111111111111", Schema: "agent_recover", RecordedAt: 1}))

	clock := time.Now().Truncate(time.Millisecond)
	now := func() time.Time { return clock }
	move := adminapi.SharedDrainMove(platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: gw, Epoch: epoch}, peer, 0)
	at := clock.UnixMilli() - 2200000
	check(db.Journal.CreateOperation(ctx, recoveryMap{
		"id": move.ID, "kind": "migrate-user", "origin": "automatic", "status": "pending", "createdBy": "glm-controller-placement-policy",
		"createdAt": at, "inputUid": uid, "gatewayId": peer, "steps": []any{},
		"input": recoveryMap{"uid": uid, "userSlug": slug, "source": move.Source, "fromGatewayId": gw, "toGatewayId": peer},
	}))
	preflight := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(at) }}
	for _, elapsed := range []int64{10, 30010, 120010} {
		at += elapsed
		pending, err := db.Journal.GetOperation(ctx, move.ID)
		check(err)
		check(failureErr(preflight.recordFailure(ctx, *pending, at-1, &surge.SchedulerError{Status: 400, Code: "invalid_durable_config_preflight"})))
	}
	scaler := &platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: 1}
	scaler.Replacements = append(scaler.Replacements, recoveryMap{"sourceGatewayId": gw, "targetGatewayId": peer})
	check(db.ControllerState.PutSharedPoolScaler(ctx, *scaler, true, nil))

	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", ReleaseAuthority: registry, Now: now}).Handler()
	post := func(path, body string) (int, recoveryMap) {
		req := httptest.NewRequest("POST", "/api/admin"+path, strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out recoveryMap
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	call := func(body string) (int, recoveryMap) { return post("/gateways/"+gw+"/recover-source", body) }

	original := recoveryMap{
		"gateway":      "us-central1-docker.pkg.dev/test/repo/octogee-gateway:old@sha256:" + strings.Repeat("1", 64),
		"gateway-edge": "us-central1-docker.pkg.dev/test/repo/gateway-edge:old@sha256:" + strings.Repeat("2", 64),
	}
	workload := &crashableSharedWorkload{gw: gw, podUID: "pod-1", images: original}
	d := &deploymentReconciler{store: db, now: now, namespace: "fixture", env: map[string]string{"BUILD_SHA": sha}, registry: registry, k8s: kube.NewClient("fixture", workload)}

	return &sourceRecoveryFixture{
		ctx: ctx, db: db, gw: gw, agent: agent, sha: sha, registry: registry,
		workload: workload, d: d, clock: &clock, now: now, patchLog: patchLog,
		setExec: setExec, post: post, call: call,
	}
}

func (f *sourceRecoveryFixture) applyPatches(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(f.patchLog)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return
	}
	lines := strings.Split(raw, "\n")
	for _, line := range lines[f.applied:] {
		kind, patchJSON, _ := strings.Cut(line, "\t")
		var ops []recoveryMap
		if err := json.Unmarshal([]byte(patchJSON), &ops); err != nil {
			t.Fatal(err)
		}
		f.workload.set(func(w *crashableSharedWorkload) {
			target := map[string]*recoveryMap{"replicaset": &w.rsImages, "deployment": &w.depImages, "pod": &w.podImages}[kind]
			for _, op := range ops {
				path := textField(op, "path")
				if op["op"] != "replace" && op["op"] != "add" {
					continue
				}
				if path == "/spec/paused" {
					w.paused = op["value"] == true
					continue
				}
				next := maps.Clone(*target)
				if next == nil {
					next = maps.Clone(w.images)
				}
				next[[]string{"gateway", "gateway-edge"}[int(path[len(path)-7]-'0')]] = op["value"]
				*target = next
			}
		})
	}
	f.applied = len(lines)
}

func (f *sourceRecoveryFixture) pinAndInstall(t *testing.T, id string) recoveryMap {
	t.Helper()
	for range 12 {
		if err := f.d.operationTick(f.ctx); err != nil {
			t.Logf("tick during pin: %v", err)
		}
		f.applyPatches(t)
		root, err := f.db.Gateways.GetRoot(f.ctx, f.gw)
		if err != nil {
			t.Fatal(err)
		}
		if root.RuntimeRestartFence != nil && root.RuntimeRestartFence["attemptId"] == id && root.RuntimeRestartFence["installedImage"] != nil {
			return root.RuntimeRestartFence
		}
	}
	t.Fatalf("source recovery %s never recorded installedImage", id)
	return nil
}

func (f *sourceRecoveryFixture) doctorAction(t *testing.T, id, action, releaseKey string, nowMs int64) recoveryMap {
	t.Helper()
	var next recoveryMap
	err := f.db.Transaction(f.ctx, platformstate.TransactionOptions{Label: "test.doctor"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(f.ctx, f.gw)
		if err != nil {
			return err
		}
		op, err := tx.Journal.GetOperation(f.ctx, id)
		if err != nil {
			return err
		}
		a, err := sourcerecovery.CaptureFor(f.ctx, tx, root, id, id)
		if err != nil {
			return err
		}
		_, updated, err := a.Doctor(root.RuntimeRestartFence, nestedMap(op.Input, "sourceRecovery"), sourcerecovery.Boot{
			Action:   action,
			Gateway:  f.gw,
			Pod:      "pod-pod-1",
			UID:      "pod-1",
			Release:  releaseKey,
			Request:  id,
			Verified: []string{f.agent},
			Now:      nowMs,
		})
		if err != nil {
			return err
		}
		if updated == nil {
			next = root.RuntimeRestartFence
			return nil
		}
		next = updated
		return tx.Gateways.CompareAndSetRuntimeRestartFence(f.ctx, f.gw, root.RuntimeRestartFence, updated)
	})
	if err != nil {
		t.Fatalf("doctor action %s failed: %v", action, err)
	}
	return next
}

func (f *sourceRecoveryFixture) read(t *testing.T, id string) (*platformstate.OperationRecord, *platformstate.GatewayRoot) {
	t.Helper()
	op, err := f.db.Journal.GetOperation(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	root, err := f.db.Gateways.GetRoot(f.ctx, f.gw)
	if err != nil {
		t.Fatal(err)
	}
	return op, root
}

func TestPostgresSourceRecoveryTimeoutAndSupersedeInCrashLoop(t *testing.T) {
	f := newSourceRecoveryFixture(t, "go_fleet_src_timeout")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// a. Start source recovery and pin pod with installedImage recorded.
	code, out := f.call(`{"sourceSha":"` + f.sha + `"}`)
	if code != 202 {
		t.Fatalf("recover-source: %d %v", code, out)
	}
	prior := textField(out, "operationId")
	f.pinAndInstall(t, prior)

	// Doctor claims doctor.startedAt + releaseKey, then gateway enters CrashLoopBackOff.
	doctorStarted := *f.clock
	f.doctorAction(t, prior, "claim", "rel-1", doctorStarted.UnixMilli())
	f.workload.set(func(w *crashableSharedWorkload) {
		w.crashLooping = true
	})

	// b. Before 20 minutes elapse: stays running, fence held, not parked, not reaped.
	metrics := adminapi.NewMetricsRegistry()
	for _, step := range []time.Duration{5 * time.Minute, 10 * time.Minute, 4 * time.Minute} {
		*f.clock = f.clock.Add(step)
		check(f.d.operationTick(f.ctx))
		check(f.d.observeStalls(f.ctx, metrics))
		_, err := loops.RunStuckOpReaperTick(f.ctx, loops.ReaperDeps{Store: f.db, Now: f.now})
		check(err)
		_, err = loops.ResumeOrphanedOperations(f.ctx, loops.ResumeOrphanedDeps{Store: f.db, ControllerStartedAt: f.clock.UnixMilli(), Now: f.now})
		check(err)
		op, root := f.read(t, prior)
		if op.Status != "running" || root.RuntimeRestartFence["attemptId"] != prior || op.StallPark != nil || len(op.AttemptHistory) != 0 {
			t.Fatalf("at %s expected running without failure/park, got status=%s fence=%v park=%v history=%v", f.clock.Sub(doctorStarted), op.Status, root.RuntimeRestartFence["attemptId"], op.StallPark, op.AttemptHistory)
		}
	}

	// Simulate an operator resuming a previously-parked operation before timeout completes.
	op, _ := f.read(t, prior)
	parkAt := doctorStarted.Add(15 * time.Minute).UnixMilli()
	check(f.db.Journal.PatchOperation(f.ctx, prior, recoveryMap{
		"stallPark": recoveryMap{"parkedAt": parkAt, "resumedAt": f.clock.UnixMilli(), "reason": "repeated-failure"},
		"waitingOn": "waiting for readiness",
	}, opFence(*op)))

	// c. Once 20 minutes elapse after doctor.startedAt: fails cleanly and retains fence.
	*f.clock = doctorStarted.Add(20 * time.Minute)
	check(f.d.operationTick(f.ctx))
	op, root := f.read(t, prior)
	if op.Status != "failed" || ptrString(op.Error) != "source repair is not ready; outcome remains fenced" || op.CompletedAt == nil || op.NextAttemptAt != nil || op.WaitingOn != nil {
		t.Fatalf("expected clean readiness-timeout failure at 20m, got status=%s error=%q completedAt=%v nextAttemptAt=%v waitingOn=%v", op.Status, ptrString(op.Error), op.CompletedAt, op.NextAttemptAt, op.WaitingOn)
	}
	if root.RuntimeRestartFence == nil || root.RuntimeRestartFence["attemptId"] != prior {
		t.Fatalf("expected runtime_restart_fence to remain held on timeout failure, got %v", root.RuntimeRestartFence)
	}

	// d. Supersede route accepts the failed predecessor.
	code, out = f.call(`{"sourceSha":"` + f.sha + `","supersedeRecoveryId":"` + prior + `"}`)
	if code != 202 {
		t.Fatalf("supersede recover-source: %d %v", code, out)
	}
	successor := textField(out, "operationId")

	// e. While the pod is STILL in CrashLoopBackOff, first tick supersedes immediately.
	check(f.d.operationTick(f.ctx))
	oldOp, root := f.read(t, prior)
	if oldOp.SourceRecoverySupersededBy == nil || *oldOp.SourceRecoverySupersededBy != successor || oldOp.CancellationRequestedAt == nil {
		t.Fatalf("predecessor not marked superseded: %+v", oldOp)
	}
	f2 := root.RuntimeRestartFence
	if f2 == nil || f2["attemptId"] != successor || f2["installedImage"] != nil || len(nestedMap(f2, "doctor")) != 1 || nestedMap(f2, "doctor")["requestId"] != successor {
		t.Fatalf("fence not atomically replaced for successor: %v", f2)
	}

	// f. Pod recovers (state.running, Ready=True); successor installs image, runs doctor, probes, finishes.
	f.workload.set(func(w *crashableSharedWorkload) {
		w.crashLooping = false
	})
	f.pinAndInstall(t, successor)
	f.doctorAction(t, successor, "claim", "rel-2", f.clock.UnixMilli())
	f.doctorAction(t, successor, "doctor-complete", "rel-2", f.clock.UnixMilli())
	f.setExec(map[string]any{"version": 1, "attemptId": successor, "health": true, "bootId": "boot-2"})
	check(f.d.operationTick(f.ctx))
	done, root := f.read(t, successor)
	if done.SourceRuntimeRecovery == nil || root.RuntimeRestartFence != nil || root.DesiredRelease != 2 {
		t.Fatalf("successor recovery did not complete cleanly: receipt=%v fence=%v desiredRelease=%d", done.SourceRuntimeRecovery, root.RuntimeRestartFence, root.DesiredRelease)
	}
}

func TestPostgresSourceRecoveryTimeoutEdgeCases(t *testing.T) {
	t.Run("does not fail when doctor never started", func(t *testing.T) {
		f := newSourceRecoveryFixture(t, "go_fleet_src_nodoctor")
		code, out := f.call(`{"sourceSha":"` + f.sha + `"}`)
		if code != 202 {
			t.Fatalf("recover-source: %d %v", code, out)
		}
		id := textField(out, "operationId")
		f.pinAndInstall(t, id)
		f.workload.set(func(w *crashableSharedWorkload) { w.podNotReady = true })
		*f.clock = f.clock.Add(25 * time.Minute)
		if err := f.d.operationTick(f.ctx); err != nil {
			t.Fatalf("unexpected error while waiting for unstarted doctor: %v", err)
		}
		op, root := f.read(t, id)
		if op.Status != "running" || root.RuntimeRestartFence["attemptId"] != id {
			t.Fatalf("recovery without doctor.startedAt must stay running: status=%s error=%q fence=%v", op.Status, ptrString(op.Error), root.RuntimeRestartFence)
		}
	})

	t.Run("fails 20m after doctor completed if pod never ready and validates image digests on supersede", func(t *testing.T) {
		f := newSourceRecoveryFixture(t, "go_fleet_src_docdone")
		code, out := f.call(`{"sourceSha":"` + f.sha + `"}`)
		if code != 202 {
			t.Fatalf("recover-source: %d %v", code, out)
		}
		prior := textField(out, "operationId")
		f.pinAndInstall(t, prior)

		started := *f.clock
		f.doctorAction(t, prior, "claim", "rel-1", started.UnixMilli())
		completed := started.Add(5 * time.Minute)
		f.doctorAction(t, prior, "doctor-complete", "rel-1", completed.UnixMilli())
		f.workload.set(func(w *crashableSharedWorkload) {
			w.podNotReady = true
			w.crashLooping = true
		})

		// 19m after doctor.completedAt (24m after doctor.startedAt): must still be running.
		*f.clock = completed.Add(19 * time.Minute)
		if err := f.d.operationTick(f.ctx); err != nil {
			t.Fatalf("unexpected tick error before completedAt+20m: %v", err)
		}
		if op, _ := f.read(t, prior); op.Status != "running" {
			t.Fatalf("failed before completedAt+20m: status=%s error=%q", op.Status, ptrString(op.Error))
		}

		// 20m after doctor.completedAt: fails with errSourceRepairNotReady and retains fence.
		*f.clock = completed.Add(20 * time.Minute)
		if err := f.d.operationTick(f.ctx); err != nil {
			t.Fatalf("unexpected tick error at completedAt+20m: %v", err)
		}
		op, root := f.read(t, prior)
		if op.Status != "failed" || ptrString(op.Error) != "source repair is not ready; outcome remains fenced" || root.RuntimeRestartFence == nil {
			t.Fatalf("expected timeout failure retaining fence: status=%s error=%q fence=%v", op.Status, ptrString(op.Error), root.RuntimeRestartFence)
		}

		code, out = f.call(`{"sourceSha":"` + f.sha + `","supersedeRecoveryId":"` + prior + `"}`)
		if code != 202 {
			t.Fatalf("supersede after len(doctor)==5 timeout: %d %v", code, out)
		}
		successor := textField(out, "operationId")

		// Predecessor pod missing imageID or with mismatched digests must still be refused.
		for _, tc := range []struct {
			name  string
			apply func(*crashableSharedWorkload)
		}{
			{"missing gateway imageID", func(w *crashableSharedWorkload) { w.missingImageID = true }},
			{"mismatched gateway imageID", func(w *crashableSharedWorkload) { w.mismatchGatewayImageID = true }},
			{"mismatched gateway-edge imageID", func(w *crashableSharedWorkload) { w.mismatchEdgeImageID = true }},
		} {
			f.workload.set(func(w *crashableSharedWorkload) {
				w.missingImageID, w.mismatchGatewayImageID, w.mismatchEdgeImageID = false, false, false
				tc.apply(w)
			})
			sucOp, _ := f.read(t, successor)
			if err := f.d.recoverSharedSource(f.ctx, *sucOp); err == nil {
				t.Fatalf("%s: expected supersede refusal", tc.name)
			}
			_, curRoot := f.read(t, successor)
			if curRoot.RuntimeRestartFence["attemptId"] != prior {
				t.Fatalf("%s: fence changed unexpectedly", tc.name)
			}
		}

		// With matching digests while still in CrashLoopBackOff, supersede succeeds.
		f.workload.set(func(w *crashableSharedWorkload) {
			w.missingImageID, w.mismatchGatewayImageID, w.mismatchEdgeImageID = false, false, false
		})
		if err := f.d.operationTick(f.ctx); err != nil {
			t.Fatalf("expected supersede to succeed on matching CrashLoopBackOff pod: %v", err)
		}
		_, curRoot := f.read(t, successor)
		if curRoot.RuntimeRestartFence["attemptId"] != successor {
			t.Fatalf("expected fence to move to %s, got %v", successor, curRoot.RuntimeRestartFence["attemptId"])
		}
	})
}

type fixtureReleaseSpec struct {
	sourceSHA, openclawSHA, gwDigest, edgeDigest string
}

func multiReleaseRegistry(t *testing.T, specs []fixtureReleaseSpec) *registryAuthority {
	t.Helper()
	repo := "us-central1-docker.pkg.dev/test/repo"
	type entry struct {
		layer, manifest []byte
		manifestDigest  string
	}
	bySHA := map[string]entry{}
	byManifest := map[string][]byte{}
	byBlob := map[string][]byte{}
	for _, s := range specs {
		payload, _ := json.Marshal(map[string]any{
			"sourceSha":         s.sourceSHA,
			"repository":        repo,
			"openclawVersion":   "2026.12.13",
			"openclawSourceSha": s.openclawSHA,
			"surfaces": map[string]any{
				"gateway": map[string]string{
					"octogee-gateway":         s.gwDigest,
					"gateway-edge":            s.edgeDigest,
					"octogee-gateway-builder": "sha256:" + strings.Repeat("d", 64),
				},
				"platform": map[string]string{},
			},
		})
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "release-digest-manifest.json", Size: int64(len(payload)), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(payload)
		_ = tw.Close()
		_ = gz.Close()
		layer := buf.Bytes()
		ld := contentDigest(layer)
		manifest, _ := json.Marshal(map[string]any{"layers": []map[string]string{{"digest": ld}}})
		md := contentDigest(manifest)
		bySHA[s.sourceSHA] = entry{layer: layer, manifest: manifest, manifestDigest: md}
		byManifest[md] = manifest
		byBlob[ld] = layer
	}
	rt := registryTransport(func(r *http.Request) (*http.Response, error) {
		var data []byte
		switch {
		case strings.Contains(r.URL.Path, "/tags/"):
			sha := r.URL.Path[strings.LastIndex(r.URL.Path, "/tags/")+len("/tags/"):]
			e, ok := bySHA[sha]
			if !ok {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
			data = []byte(`{"version":"repo/versions/` + e.manifestDigest + `"}`)
		case strings.Contains(r.URL.Path, "/manifests/"):
			md := r.URL.Path[strings.LastIndex(r.URL.Path, "/manifests/")+len("/manifests/"):]
			var ok bool
			if data, ok = byManifest[md]; !ok {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
		case strings.Contains(r.URL.Path, "/blobs/"):
			ld := r.URL.Path[strings.LastIndex(r.URL.Path, "/blobs/")+len("/blobs/"):]
			var ok bool
			if data, ok = byBlob[ld]; !ok {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	return &registryAuthority{
		cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "repo"},
		tokens: compute.StaticTokenProvider{Token: "fixture"},
		client: &http.Client{Transport: rt},
	}
}

func TestPostgresSourceRecoverySupersedeHealthyOpenClawBuildAndImagePull(t *testing.T) {
	f := newSourceRecoveryFixture(t, "go_fleet_src_healthy")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	oldSHA := strings.Repeat("8", 40)
	oldOC := strings.Repeat("1", 40)
	newSHA := strings.Repeat("6", 40)
	healthyOC := strings.Repeat("4", 40)
	otherSHA := strings.Repeat("7", 40)
	otherOC := strings.Repeat("5", 40)

	registry := multiReleaseRegistry(t, []fixtureReleaseSpec{
		{sourceSHA: oldSHA, openclawSHA: oldOC, gwDigest: "sha256:" + strings.Repeat("b", 64), edgeDigest: "sha256:" + strings.Repeat("c", 64)},
		{sourceSHA: newSHA, openclawSHA: healthyOC, gwDigest: "sha256:" + strings.Repeat("e", 64), edgeDigest: "sha256:" + strings.Repeat("f", 64)},
		{sourceSHA: otherSHA, openclawSHA: otherOC, gwDigest: "sha256:" + strings.Repeat("2", 64), edgeDigest: "sha256:" + strings.Repeat("3", 64)},
	})
	f.registry = registry
	f.d.registry = registry
	f.d.env = map[string]string{"BUILD_SHA": newSHA}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: f.db, InternalServiceKey: "fixture", ReleaseAuthority: registry, Now: f.now}).Handler()
	call := func(body string) (int, recoveryMap) {
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+f.gw+"/recover-source", strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out recoveryMap
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// Start predecessor on oldSHA/oldOC with BUILD_SHA pointing at oldSHA temporarily.
	f.d.env = map[string]string{"BUILD_SHA": oldSHA}
	code, out := call(`{"sourceSha":"` + oldSHA + `"}`)
	if code != 202 {
		t.Fatalf("initial recover-source: %d %v", code, out)
	}
	prior := textField(out, "operationId")
	f.pinAndInstall(t, prior)

	// Record failed pre-completion doctor (len==3) on CrashLoopBackOff pod after 20m timeout.
	doctorStarted := *f.clock
	f.doctorAction(t, prior, "claim", "rel-1", doctorStarted.UnixMilli())
	f.workload.set(func(w *crashableSharedWorkload) { w.crashLooping = true })
	*f.clock = doctorStarted.Add(20 * time.Minute)
	check(f.d.operationTick(f.ctx))
	oldOp, root := f.read(t, prior)
	if oldOp.Status != "failed" || ptrString(oldOp.Error) != errSourceRepairNotReady || len(nestedMap(root.RuntimeRestartFence, "doctor")) != 3 {
		t.Fatalf("expected failed pre-completion predecessor, got status=%s error=%q doctor=%v", oldOp.Status, ptrString(oldOp.Error), nestedMap(root.RuntimeRestartFence, "doctor"))
	}

	// Switch BUILD_SHA to newSHA; without FleetRegistry.OpenClawHealthyBuild cross-build supersede is rejected.
	f.d.env = map[string]string{"BUILD_SHA": newSHA}
	code, out = call(`{"sourceSha":"` + newSHA + `","supersedeRecoveryId":"` + prior + `"}`)
	if code != 409 {
		t.Fatalf("expected 409 without OpenClawHealthyBuild, got %d %v", code, out)
	}

	// Record OpenClawHealthyBuild = healthyOC; otherOC is still rejected, healthyOC is accepted.
	check(f.db.FleetRegistry.Create(f.ctx, recoveryMap{
		"gatewayId": f.gw, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1,
		"helm": recoveryMap{}, "lastError": recoveryMap{}, "heartbeat": recoveryMap{},
		"openclawHealthyBuild": healthyOC,
	}))
	code, out = call(`{"sourceSha":"` + otherSHA + `","supersedeRecoveryId":"` + prior + `"}`)
	if code != 409 {
		t.Fatalf("expected 409 for oc != healthyBuild, got %d %v", code, out)
	}
	code, out = call(`{"sourceSha":"` + newSHA + `","supersedeRecoveryId":"` + prior + `"}`)
	if code != 202 {
		t.Fatalf("expected 202 for oc == healthyBuild on len(doctor)==3, got %d %v", code, out)
	}
	successor := textField(out, "operationId")

	// First tick supersedes the failed predecessor while pod is still CrashLoopBackOff.
	check(f.d.operationTick(f.ctx))
	_, root = f.read(t, successor)
	if root.RuntimeRestartFence == nil || root.RuntimeRestartFence["attemptId"] != successor || root.RuntimeRestartFence["installedImage"] != nil {
		t.Fatalf("expected successor fence without installedImage, got %v", root.RuntimeRestartFence)
	}
	// Pin RS, Deployment, and Pod specs to newSHA while keeping status.containerStatuses on oldImages (simulating image pull).
	f.workload.set(func(w *crashableSharedWorkload) {
		w.statusImages = maps.Clone(w.podImages)
	})
	for range 4 {
		check(f.d.operationTick(f.ctx))
		f.applyPatches(t)
	}
	// Pod spec now has newSHA, status still reports oldImages; tick must wait cleanly with NO error/backoff.
	check(f.d.operationTick(f.ctx))
	sucOp, root := f.read(t, successor)
	if root.RuntimeRestartFence["installedImage"] != nil || sucOp.NextAttemptAt != nil || len(sucOp.AttemptHistory) != 0 {
		t.Fatalf("expected clean wait during image pull without backoff, got installed=%v nextAttemptAt=%v history=%v", root.RuntimeRestartFence["installedImage"], sucOp.NextAttemptAt, sucOp.AttemptHistory)
	}

	// Empty gateway imageID during container creation also waits cleanly without backoff.
	f.workload.set(func(w *crashableSharedWorkload) {
		w.missingImageID = true
	})
	check(f.d.operationTick(f.ctx))
	sucOp, root = f.read(t, successor)
	if root.RuntimeRestartFence["installedImage"] != nil || sucOp.NextAttemptAt != nil || len(sucOp.AttemptHistory) != 0 {
		t.Fatalf("expected clean wait with empty imageID without backoff, got installed=%v nextAttemptAt=%v history=%v", root.RuntimeRestartFence["installedImage"], sucOp.NextAttemptAt, sucOp.AttemptHistory)
	}

	// Rogue unexpected third digest must still be rejected with ErrConflict.
	f.workload.set(func(w *crashableSharedWorkload) {
		w.missingImageID = false
		w.mismatchGatewayImageID = true
	})
	if err := f.d.recoverSharedSource(f.ctx, *sucOp); !errors.Is(err, sourcerecovery.ErrConflict) {
		t.Fatalf("expected ErrConflict for rogue digest while installed==nil, got %v", err)
	}

	// Once kubelet pulls newSHA into status.containerStatuses, installedImage is stamped immediately even while CrashLoopBackOff!
	f.workload.set(func(w *crashableSharedWorkload) {
		w.mismatchGatewayImageID = false
		w.statusImages = nil
		w.crashLooping = true
	})
	check(f.d.operationTick(f.ctx))
	sucOp, root = f.read(t, successor)
	if root.RuntimeRestartFence["installedImage"] == nil || sucOp.NextAttemptAt != nil || len(sucOp.AttemptHistory) != 0 {
		t.Fatalf("expected immediate installedImage stamp on CrashLoopBackOff pod without backoff, got installed=%v nextAttemptAt=%v history=%v", root.RuntimeRestartFence["installedImage"], sucOp.NextAttemptAt, sucOp.AttemptHistory)
	}

	// Next tick while still CrashLoopBackOff before doctor claim must also wait cleanly without backoff.
	check(f.d.operationTick(f.ctx))
	sucOp, root = f.read(t, successor)
	if root.RuntimeRestartFence["installedImage"] == nil || sucOp.NextAttemptAt != nil || len(sucOp.AttemptHistory) != 0 {
		t.Fatalf("expected clean wait on CrashLoopBackOff pod before doctor claim without backoff, got installed=%v nextAttemptAt=%v history=%v", root.RuntimeRestartFence["installedImage"], sucOp.NextAttemptAt, sucOp.AttemptHistory)
	}

	// Doctor runs, pod becomes ready, probe succeeds, recovery finishes cleanly.
	f.workload.set(func(w *crashableSharedWorkload) { w.crashLooping = false })
	f.doctorAction(t, successor, "claim", "rel-2", f.clock.UnixMilli())
	f.doctorAction(t, successor, "doctor-complete", "rel-2", f.clock.UnixMilli())
	f.setExec(map[string]any{"version": 1, "attemptId": successor, "health": true, "bootId": "boot-healthy"})
	check(f.d.operationTick(f.ctx))
	done, root := f.read(t, successor)
	if done.SourceRuntimeRecovery == nil || root.RuntimeRestartFence != nil || root.DesiredRelease != 2 {
		t.Fatalf("successor recovery did not complete: receipt=%v fence=%v desiredRelease=%d", done.SourceRuntimeRecovery, root.RuntimeRestartFence, root.DesiredRelease)
	}
}

func TestPostgresSourceRecoveryRejectsCrossBuildSupersedeAfterDoctorComplete(t *testing.T) {
	f := newSourceRecoveryFixture(t, "go_fleet_src_healthy_done")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	oldSHA := strings.Repeat("8", 40)
	oldOC := strings.Repeat("1", 40)
	newSHA := strings.Repeat("6", 40)
	healthyOC := strings.Repeat("4", 40)

	registry := multiReleaseRegistry(t, []fixtureReleaseSpec{
		{sourceSHA: oldSHA, openclawSHA: oldOC, gwDigest: "sha256:" + strings.Repeat("b", 64), edgeDigest: "sha256:" + strings.Repeat("c", 64)},
		{sourceSHA: newSHA, openclawSHA: healthyOC, gwDigest: "sha256:" + strings.Repeat("e", 64), edgeDigest: "sha256:" + strings.Repeat("f", 64)},
	})
	f.registry = registry
	f.d.registry = registry
	f.d.env = map[string]string{"BUILD_SHA": oldSHA}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: f.db, InternalServiceKey: "fixture", ReleaseAuthority: registry, Now: f.now}).Handler()
	call := func(body string) (int, recoveryMap) {
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+f.gw+"/recover-source", strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out recoveryMap
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	check(f.db.FleetRegistry.Create(f.ctx, recoveryMap{
		"gatewayId": f.gw, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1,
		"helm": recoveryMap{}, "lastError": recoveryMap{}, "heartbeat": recoveryMap{},
		"openclawHealthyBuild": healthyOC,
	}))
	code, out := call(`{"sourceSha":"` + oldSHA + `"}`)
	if code != 202 {
		t.Fatalf("recover-source: %d %v", code, out)
	}
	prior := textField(out, "operationId")
	f.pinAndInstall(t, prior)
	started := *f.clock
	f.doctorAction(t, prior, "claim", "rel-1", started.UnixMilli())
	f.doctorAction(t, prior, "doctor-complete", "rel-1", started.Add(time.Minute).UnixMilli())
	f.workload.set(func(w *crashableSharedWorkload) { w.crashLooping = true })
	*f.clock = started.Add(21 * time.Minute)
	check(f.d.operationTick(f.ctx))
	f.d.env = map[string]string{"BUILD_SHA": newSHA}
	code, out = call(`{"sourceSha":"` + newSHA + `","supersedeRecoveryId":"` + prior + `"}`)
	if code != 409 {
		t.Fatalf("expected 409 for cross-build supersede after doctor completion, got %d %v", code, out)
	}
}

func TestPostgresSourceRecoveryUndeclaredDirectory(t *testing.T) {
	f := newSourceRecoveryFixture(t, "go_fleet_src_undeclared")
	code, out := f.call(`{"sourceSha":"` + f.sha + `"}`)
	if code != 202 {
		t.Fatalf("recover-source: %d %v", code, out)
	}
	id := textField(out, "operationId")
	for _, pod := range []string{"different", "pod-1"} {
		f.setExec(recoveryMap{"version": 1, "podUid": pod, "refusal": "unexpected-agent-directory"})
		if pod == "different" {
			// Claim the restart. Transport and writer errors must remain retryable.
			_ = f.d.operationTick(f.ctx)
		}
		active, err := f.db.Journal.GetOperation(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		err = f.d.advanceOperation(f.ctx, *active)
		if pod == "different" && !errors.Is(err, sourcerecovery.ErrConflict) || pod == "pod-1" && err != nil {
			t.Fatalf("unexpected result for writer %s: %v", pod, err)
		}
		f.applyPatches(t)
		root, err := f.db.Gateways.GetRoot(f.ctx, f.gw)
		if err != nil {
			t.Fatal(err)
		}
		op, err := f.db.Journal.GetOperation(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if root.RuntimeRestartFence != nil || f.applied != 0 || op.SourceRuntimeRecovery != nil {
			t.Fatal("refusal touched the source")
		}
		if pod == "different" {
			if op.Status != "running" {
				t.Fatalf("wrong writer terminated recovery: %s", op.Status)
			}
		} else if op.Status != "failed" || op.CompletedAt == nil || op.Error == nil || !strings.Contains(*op.Error, "unregistered agent") {
			t.Fatalf("discovery conflict should end the untouched operation: status=%s error=%q", op.Status, ptrString(op.Error))
		}
	}
}

func TestPostgresSourceRecoveryEndsWhenItsRosterIsOutdated(t *testing.T) {
	const uid, slug = "recover-user", "recover"
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	addAgent := func(t *testing.T, f *sourceRecoveryFixture) {
		epoch := 7
		check(t, f.db.AgentStores.Put(f.ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-proj-tide-coach", GatewayID: &f.gw, AssignmentEpoch: &epoch, StoreID: "22222222-2222-2222-2222-222222222222", Schema: "agent_tide", RecordedAt: 2}))
	}
	addProjectWithoutStore := func(t *testing.T, f *sourceRecoveryFixture) {
		check(t, f.db.Workspaces.Put(f.ctx, recoveryMap{"slug": slug, "id": "ws", "ownerUid": uid, "ownerActive": true}))
		check(t, f.db.Workspaces.PutProject(f.ctx, recoveryMap{"workspaceSlug": slug, "projectSlug": "reef", "ownerUid": uid, "agent": recoveryMap{"status": "provisioning"}}))
	}
	for _, tc := range []struct {
		name    string
		touched bool
		change  func(*testing.T, *sourceRecoveryFixture)
		ends    string
	}{
		{name: "an agent was added", change: addAgent, ends: "the owner's agents changed"},
		{name: "an agent was added and another has no store yet", change: func(t *testing.T, f *sourceRecoveryFixture) {
			addAgent(t, f)
			addProjectWithoutStore(t, f)
		}, ends: "the owner's agents changed"},
		{name: "the gateway changed", change: func(t *testing.T, f *sourceRecoveryFixture) {
			root, err := f.db.Gateways.GetRoot(f.ctx, f.gw)
			check(t, err)
			check(t, f.db.Gateways.PatchRoot(f.ctx, f.gw, recoveryMap{"desiredStatus": "running"}, &platformstate.GatewayRootFence{Revision: root.Revision}))
		}, ends: "the gateway or its users changed"},
		{name: "a new project agent has no store yet", change: addProjectWithoutStore},
		{name: "the source Deployment is paused", change: func(t *testing.T, f *sourceRecoveryFixture) {
			addAgent(t, f)
			f.workload.set(func(w *crashableSharedWorkload) { w.paused = true })
		}},
		{name: "the agent stores cannot be read", change: func(t *testing.T, f *sourceRecoveryFixture) {
			addAgent(t, f)
			_, err := f.db.Pool().Exec(f.ctx, "ALTER TABLE "+f.db.Schema()+".agent_stores RENAME TO unreadable")
			check(t, err)
		}},
		{name: "the restart was dispatched", touched: true, change: addAgent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSourceRecoveryFixture(t, "go_fleet_src_outdated")
			runnable := func() []string {
				t.Helper()
				ops, err := f.db.Journal.ListOperationsByStatus(f.ctx, []string{"pending", "running"})
				check(t, err)
				selected, err := f.d.runnableOperations(f.ctx, ops)
				check(t, err)
				ids := []string{}
				for _, op := range selected {
					ids = append(ids, op.ID)
				}
				return ids
			}
			pending, err := f.db.Journal.ListOperationsByStatus(f.ctx, []string{"pending"})
			check(t, err)
			move := pending[0]
			check(t, f.db.Journal.PatchOperation(f.ctx, move.ID, recoveryMap{"attempts": platformstate.Clear, "attemptHistory": platformstate.Clear, "nextAttemptAt": platformstate.Clear}, opFence(move)))

			code, out := f.call(`{"sourceSha":"` + f.sha + `"}`)
			if code != 202 {
				t.Fatalf("recover-source: %d %v", code, out)
			}
			id := textField(out, "operationId")
			if tc.touched {
				check(t, f.d.operationTick(f.ctx))
			}
			tc.change(t, f)
			_, before := f.read(t, id)

			if tc.ends == "" {
				for range 4 {
					_ = f.d.operationTick(f.ctx)
					*f.clock = f.clock.Add(10 * time.Minute)
				}
			} else {
				op, _ := f.read(t, id)
				at := f.clock.UnixMilli()
				history := []any{}
				for n := range 3 {
					history = append(history, recoveryMap{"attempt": n + 1, "startedAt": at, "completedAt": at, "error": "restart-gateway failed (fixture)", "classification": "transient", "steps": []any{}})
				}
				check(t, f.db.Journal.PatchOperation(f.ctx, id, recoveryMap{"status": "running", "startedAt": at, "firstStartedAt": at, "lastProgressAt": at, "attempts": 3, "attemptHistory": history}, opFence(*op)))
				*f.clock = f.clock.Add(31 * time.Minute)
				check(t, f.d.observeStalls(f.ctx, adminapi.NewMetricsRegistry()))
				if parked, _ := f.read(t, id); !isParked(*parked) || len(runnable()) != 0 {
					t.Fatalf("fixture is not a parked recovery that holds the gateway: %v, runnable %v", parked.StallPark, runnable())
				}
				check(t, f.d.operationTick(f.ctx))
				if parked, _ := f.read(t, id); parked.Status != "running" || !isParked(*parked) {
					t.Fatalf("a parked recovery ran without an operator: %s", parked.Status)
				}
				if code, out := f.post("/operations/"+id+"/resume-parked", `{"reason":"the roster changed"}`); code != 202 {
					t.Fatalf("resume-parked: %d %v", code, out)
				}
				if err := f.d.operationTick(f.ctx); err != nil {
					t.Fatalf("an outdated recovery failed again instead of ending: %v", err)
				}
			}

			op, root := f.read(t, id)
			f.applyPatches(t)
			if f.applied != 0 || !sourcerecovery.Same(root.RuntimeRestartFence, before.RuntimeRestartFence) || (root.RuntimeRestartFence != nil) != tc.touched {
				t.Fatalf("the source changed: %d patches, fence %v", f.applied, root.RuntimeRestartFence)
			}
			if tc.ends == "" {
				if op.Status != "running" || op.CompletedAt != nil || op.Error != nil || len(op.AttemptHistory) == 0 || slices.Contains(runnable(), move.ID) {
					t.Fatalf("recovery must stay active and retry: status %s error %q runnable %v", op.Status, ptrString(op.Error), runnable())
				}
				return
			}
			if op.Status != "failed" || op.CompletedAt == nil || !strings.Contains(ptrString(op.Error), tc.ends) || !strings.Contains(ptrString(op.Error), "request a new one") {
				t.Fatalf("outdated recovery ended as %s %q", op.Status, ptrString(op.Error))
			}
			if got := runnable(); !slices.Equal(got, []string{move.ID}) {
				t.Fatalf("runnable operations are %v, want the waiting move %s", got, move.ID)
			}
		})
	}
}
