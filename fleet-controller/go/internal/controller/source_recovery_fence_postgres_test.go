package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSourceRecoveryEndsWhenItsPodIsReplaced(t *testing.T) {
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
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_source_fence_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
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
	answer := func(pod string) {
		reply, err := json.Marshal(map[string]any{"version": 1, "podUid": pod, "agentIds": []string{agent}})
		check(err)
		check(os.WriteFile(replyFile, append(reply, '\n'), 0o600))
	}
	answer("pod-1")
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

	clock := time.Now()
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
	call := func(body string) (int, recoveryMap) {
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+gw+"/recover-source", strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out recoveryMap
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, out := call(`{"sourceSha":"` + sha + `"}`)
	if code != 202 {
		t.Fatalf("recover-source %d %v", code, out)
	}
	recovery := textField(out, "operationId")

	original := recoveryMap{"gateway": "us-central1-docker.pkg.dev/test/repo/octogee-gateway:old@sha256:" + strings.Repeat("1", 64), "gateway-edge": "us-central1-docker.pkg.dev/test/repo/gateway-edge:old@sha256:" + strings.Repeat("2", 64)}
	workload := &sharedGatewayWorkload{gw: gw, podUID: "pod-1", images: original}
	d := &deploymentReconciler{store: db, now: now, namespace: "fixture", env: map[string]string{"BUILD_SHA": sha}, registry: registry, k8s: kube.NewClient("fixture", workload)}
	_ = d.operationTick(ctx)
	root, err := db.Gateways.GetRoot(ctx, gw)
	check(err)
	if root.RuntimeRestartFence["attemptId"] != recovery || root.RuntimeRestartFence["kind"] != "source-recovery" || nestedMap(root.RuntimeRestartFence, "target")["podUid"] != "pod-1" {
		t.Fatalf("source recovery did not claim the pod: %v", root.RuntimeRestartFence)
	}

	rounds := func(n int) {
		t.Helper()
		for range n {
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
	held := func(why string) {
		t.Helper()
		op, root := read()
		if op.Status != "running" || root.RuntimeRestartFence["attemptId"] != recovery {
			t.Fatalf("%s ended the recovery: %s %v", why, op.Status, op.Error)
		}
	}
	workload.set(func(w *sharedGatewayWorkload) { w.listFails = true })
	rounds(6)
	held("an unreadable pod list")
	workload.set(func(w *sharedGatewayWorkload) { w.listFails, w.surging = false, true })
	rounds(6)
	held("a surge pod")
	workload.set(func(w *sharedGatewayWorkload) { w.surging, w.podUID = false, "pod-2" })
	started := clock
	rounds(1)
	op, root := read()
	supersede, _ := call(`{"sourceSha":"` + sha + `","supersedeRecoveryId":"` + recovery + `"}`)
	t.Logf("after %s: recovery status=%s error=%q; fence held=%v; supersede=%d; kubernetes writes=%d", clock.Sub(started), op.Status, ptrString(op.Error), root.RuntimeRestartFence != nil, supersede, workload.mutations)
	if op.Status != "failed" || ptrString(op.Error) != errSourcePodReplaced || op.CompletedAt == nil || *op.CompletedAt > started.Add(10*time.Minute).UnixMilli() {
		t.Fatalf("source recovery for a replaced pod did not fail with its reason on the next tick: %s %v", op.Status, op.Error)
	}
	if root.RuntimeRestartFence != nil {
		t.Fatalf("failed source recovery still fences the gateway: %v", root.RuntimeRestartFence)
	}
	code, out = call(`{"sourceSha":"` + sha + `"}`)
	if code != 202 {
		t.Fatalf("a new source recovery was refused: %d %v", code, out)
	}
	testSourceRecoveryReplacedAfterPin(t, db, d, workload, textField(out, "operationId"), original, patchLog, answer, call, rounds, sha)
}

func testSourceRecoveryReplacedAfterPin(t *testing.T, db *platformstate.Store, d *deploymentReconciler, workload *sharedGatewayWorkload, recovery string, original recoveryMap, patchLog string, answer func(string), call func(string) (int, recoveryMap), rounds func(int), sha string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	gw := workload.gw
	applied := 0
	apply := func() int {
		data, err := os.ReadFile(patchLog)
		if os.IsNotExist(err) {
			return 0
		}
		check(err)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		for _, line := range lines[applied:] {
			kind, raw, _ := strings.Cut(line, "\t")
			var ops []recoveryMap
			check(json.Unmarshal([]byte(raw), &ops))
			workload.set(func(w *sharedGatewayWorkload) {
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
		applied = len(lines)
		return applied
	}
	tick := func() {
		t.Helper()
		rounds(1)
		apply()
	}
	read := func(id string) (*platformstate.OperationRecord, recoveryMap) {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		root, err := db.Gateways.GetRoot(ctx, gw)
		check(err)
		return op, root.RuntimeRestartFence
	}
	pinned := func(id, pod string) recoveryMap {
		t.Helper()
		answer(pod)
		for range 12 {
			tick()
			if _, f := read(id); f["installedImage"] != nil {
				if !workload.paused || nestedMap(nestedMap(f, "target"), "podUid") != nil && nestedMap(f, "target")["podUid"] != pod {
					t.Fatal("pinned the wrong pod")
				}
				return f
			}
		}
		op, f := read(id)
		data, _ := os.ReadFile(patchLog)
		t.Fatalf("source recovery never installed its image: %s %v %v %v log=%s paused=%v", op.Status, f["installedImage"], op.AttemptHistory, op.NextAttemptAt, data, workload.paused)
		return nil
	}
	same := func(a, b recoveryMap) bool {
		return a["gateway"] == b["gateway"] && a["gateway-edge"] == b["gateway-edge"]
	}

	f := pinned(recovery, "pod-2")
	repaired := nestedMap(nestedMap(f, "target"), "images")
	if same(repaired, original) || !same(workload.rsImages, repaired) || !same(workload.podImages, repaired) {
		t.Fatal("the pin did not install the repair images")
	}
	workload.set(func(w *sharedGatewayWorkload) { w.podUID, w.podImages = "pod-3", maps.Clone(w.rsImages) })
	for range 8 {
		tick()
		if op, _ := read(recovery); op.Status != "running" {
			break
		}
	}
	op, fence := read(recovery)
	if op.Status != "failed" || ptrString(op.Error) != errSourcePodReplaced || fence != nil || workload.paused || !same(workload.rsImages, original) || !same(workload.depImages, original) || !same(workload.podImages, original) || workload.mutations != 0 {
		t.Fatalf("a recovery whose pod was replaced before its doctor ran did not restore and end: %s %v fence=%v paused=%v images=%v/%v/%v", op.Status, ptrString(op.Error), fence, workload.paused, workload.rsImages, workload.depImages, workload.podImages)
	}

	code, out := call(`{"sourceSha":"` + sha + `"}`)
	if code != 202 {
		t.Fatalf("a new source recovery was refused after the restore: %d %v", code, out)
	}
	recovery = textField(out, "operationId")
	f = pinned(recovery, "pod-3")
	started := maps.Clone(f)
	doctor := maps.Clone(nestedMap(f, "doctor"))
	doctor["startedAt"], doctor["releaseKey"] = d.now().UnixMilli(), "fixture"
	started["doctor"] = doctor
	check(db.Gateways.CompareAndSetRuntimeRestartFence(ctx, gw, f, started))
	workload.set(func(w *sharedGatewayWorkload) { w.podUID, w.podImages = "pod-4", maps.Clone(w.rsImages) })
	writes := apply()
	for range 6 {
		tick()
	}
	op, fence = read(recovery)
	history := op.AttemptHistory
	last := recoveryMap{}
	if len(history) > 0 {
		last, _ = history[len(history)-1].(recoveryMap)
	}
	if op.Status != "running" || fence["attemptId"] != recovery || apply() != writes || !workload.paused || last["error"] != errSourceDoctorStarted.Error() {
		t.Fatalf("a recovery whose doctor had started was unwound or not explained: %s fence=%v writes=%d->%d last=%v", op.Status, fence != nil, writes, apply(), last)
	}
}
