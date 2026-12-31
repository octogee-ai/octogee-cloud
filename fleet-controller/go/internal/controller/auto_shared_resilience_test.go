package controller

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type resiliencePodsTransport struct {
	mockKubeTransport
	endpoints map[string]surge.SurgePod
}

func (p *resiliencePodsTransport) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Path == "/api/v1/namespaces/ns/pods/fleet" {
		return (&controllerPodObservation{status: 200, uid: "live"}).Request(ctx, req)
	}
	_, id, _ := strings.Cut(req.Query["labelSelector"], "gateway-id=")
	ep, ok := p.endpoints[id]
	if !ok {
		raw, err := json.Marshal(map[string]any{"items": []any{}})
		return &kube.HTTPResponse{Status: 200, Body: raw}, err
	}
	readyStatus := "False"
	if ep.Ready {
		readyStatus = "True"
	}
	var containers []any
	for name, image := range map[string]string{"gateway": ep.ObservedGatewayImage, "gateway-edge": ep.ObservedEdgeImage} {
		containers = append(containers, map[string]any{
			"name":        name,
			"image":       image,
			"imageID":     image,
			"containerID": ep.UID + "-" + name,
			"state":       map[string]any{"running": map[string]any{}},
		})
	}
	pod := map[string]any{
		"metadata": map[string]any{"name": ep.Name, "uid": ep.UID, "labels": map[string]string{"gateway-id": id}},
		"spec":     map[string]any{"containers": containers},
		"status": map[string]any{
			"phase":             "Running",
			"podIP":             ep.PodIP,
			"containerStatuses": containers,
			"conditions":        []any{map[string]string{"type": "Ready", "status": readyStatus}},
		},
	}
	raw, err := json.Marshal(map[string]any{"items": []any{pod}})
	return &kube.HTTPResponse{Status: 200, Body: raw}, err
}

type autoSharedFixture struct {
	db        *platformstate.Store
	d         *deploymentReconciler
	endpoints map[string]surge.SurgePod
	pods      [2]surge.SurgePod
	shas      [2]string
	tags      [2]string
	rev       string
	now       time.Time
	opID      string
	migID     string
	uid       string
	slug      string
	from      string
	to        string
	epoch     int
	agent     string
}

func newAutoSharedFixture(t *testing.T, phase string) *autoSharedFixture {
	t.Helper()
	return newAutoSharedWorkspace(t, phase, "resil")
}

func newAutoSharedWorkspace(t *testing.T, phase, slug string) *autoSharedFixture {
	t.Helper()
	return newAutoSharedPlacement(t, phase, slug, "shared-old", 3)
}

func newAutoSharedPlacement(t *testing.T, phase, slug, from string, epoch int) *autoSharedFixture {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-resilience-test")
	check(err)
	t.Cleanup(pool.Close)
	schema := "go_auto_resilience_" + strings.ToLower(rand.Text())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	})
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	f := &autoSharedFixture{
		db:        db,
		endpoints: map[string]surge.SurgePod{},
		rev:       strings.Repeat("c", 40),
		now:       time.UnixMilli(1_700_000_000_000),
		uid:       "u-resilience",
		slug:      slug,
		from:      from,
		to:        "shared-new",
		epoch:     epoch,
		agent:     "octogee-" + slug + "-coach",
	}
	var releases [2]map[string]any
	for i, id := range []string{f.from, f.to} {
		n := string(rune('a' + i))
		sha := strings.Repeat(n, 40)
		tag := "r@sha256:" + strings.Repeat(n, 64)
		f.shas[i], f.tags[i] = sha, tag
		payload := map[string]any{
			"openclawSourceSha": sha,
			"imageRepository":   "reg/gw",
			"imageTag":          tag,
			"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": tag},
		}
		hash := helm.CanonicalFingerprint(payload)
		releases[i] = map[string]any{"release": 1, "payloadHash": hash, "openclawSourceSha": sha}
		f.pods[i] = surge.SurgePod{
			Name:                 id + "-name-1",
			UID:                  id + "-pod-1",
			PodIP:                []string{"10.1.2.1", "10.1.2.2"}[i],
			Ready:                true,
			ObservedGatewayImage: "reg/gw:" + tag,
			ObservedEdgeImage:    "reg/edge:" + tag,
		}
		f.endpoints[id] = f.pods[i]
		check(db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId":           id,
			"createdAt":           1,
			"createdBy":           "fixture",
			"updatedAt":           1,
			"updatedBy":           "fixture",
			"latestRelease":       1,
			"desiredRelease":      1,
			"liveRelease":         1,
			"desiredStatus":       []string{"draining", "running"}[i],
			"configSchemaVersion": 1,
			"gatewayClass":        "shared",
			"imageProfile":        "standard",
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID:   id,
			Release:     1,
			CreatedAt:   1,
			CreatedBy:   "fixture",
			Payload:     payload,
			PayloadHash: hash,
		}))
		check(db.FleetRegistry.Create(ctx, map[string]any{
			"gatewayId":            id,
			"runtime":              "cluster",
			"lifecycle":            "serving",
			"release":              1,
			"createdAt":            1,
			"helm":                 map[string]any{},
			"lastError":            map[string]any{},
			"heartbeat":            map[string]any{"status": "ready", "lastHeartbeatAt": f.now.UnixMilli()},
			"kubernetes":           map[string]any{"status": "ready", "totalPods": 1, "readyPods": 1, "pods": []any{map[string]any{"uid": f.pods[i].UID, "name": f.pods[i].Name}}, "observedAt": f.now.UnixMilli()},
			"openclawHealthyBuild": sha,
		}))
	}

	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: f.uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, f.uid, platformstate.AdmitUserInput{Slug: f.slug, Persona: map[string]any{"name": f.slug}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	row := platformstate.GatewayAssignment{GatewayID: f.from, UID: f.uid, Slug: f.slug, Epoch: f.epoch, State: "quiescing", Source: "onboarding", CreatedAt: 1, UpdatedAt: f.now.UnixMilli()}
	f.opID = adminapi.SharedDrainMove(row, f.to, 0).ID
	f.migID = "mig-" + f.opID
	if phase == "pending" {
		row.State = "serving"
	} else {
		row.UpdatedByOperationID = &f.opID
	}
	check(db.Gateways.CreateAssignment(ctx, row))
	check(db.Users.Patch(ctx, f.uid, map[string]any{
		"gateway":             map[string]any{"gatewayId": f.from, "gatewayAssignedAt": 1},
		"openclaw":            map[string]any{"status": "complete"},
		"workspaceCheckpoint": map[string]any{"gatewayId": f.from, "assignmentEpoch": f.epoch, "commits": map[string]any{"workspace": f.rev}, "observedAt": f.now.UnixMilli()},
	}, nil))
	check(db.AgentStores.Put(ctx, f.uid, platformstate.AgentStoreRecord{
		Kind:            "agent",
		AgentID:         f.agent,
		GatewayID:       &row.GatewayID,
		AssignmentEpoch: &row.Epoch,
		StoreID:         "11111111-0000-0000-0000-000000000001",
		Schema:          "agent_resil",
		RecordedAt:      1,
	}))

	f.d = &deploymentReconciler{
		store: db,
		k8s:   kube.NewClient("fixture", &resiliencePodsTransport{endpoints: f.endpoints}),
		surge: &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t)},
		now:   func() time.Time { return f.now },
	}
	if phase == "pending" {
		move := adminapi.SharedDrainMove(row, f.to, 0)
		move.Pair = ""
		_, err := move.Enqueue(ctx, db, f.now.UnixMilli(), false)
		check(err)
		return f
	}
	check(db.Users.SetFence(ctx, f.uid, "migration", map[string]any{"operationId": f.opID, "state": "preparing", "startedAt": f.now.UnixMilli()}, "absent"))
	claimAt := f.now.UnixMilli()
	input := map[string]any{
		"source":               "continuous-placement-policy",
		"durableRebuild":       true,
		"uid":                  f.uid,
		"userSlug":             f.slug,
		"fromGatewayId":        f.from,
		"toGatewayId":          f.to,
		"expectedSourceEpoch":  f.epoch,
		"sourcePodUid":         f.pods[0].UID,
		"sourcePodName":        f.pods[0].Name,
		"sourceRelease":        releases[0],
		"targetRelease":        releases[1],
		"plannedSharedRestore": map[string]any{"targetPodUid": f.pods[1].UID, "targetPodName": f.pods[1].Name},
	}
	opDoc := map[string]any{
		"id":        f.opID,
		"kind":      "migrate-user",
		"origin":    "automatic",
		"createdBy": "glm-controller-placement-policy",
		"gatewayId": f.to,
		"inputUid":  f.uid,
		"createdAt": claimAt - 1000,
		"startedAt": claimAt,
		"status":    "running",
		"input":     input,
		"output":    map[string]any{"sharedRebuildVersion": "1", "phase": phase},
		"steps":     []any{map[string]any{"name": rebuildStepName(phase, true), "status": "running", "startedAt": claimAt}},
	}

	if phase != "quiescing" {
		saved := map[string]any{
			"kind":                       "durable-rebuild",
			"sourceEpoch":                f.epoch,
			"expectedSystemConfigCommit": f.rev,
			"workspaceCommits":           map[string]any{"workspace": f.rev},
			"flushStartedAt":             claimAt,
			"savedAt":                    claimAt,
		}
		if phase != "saved" {
			saved["targetPreflight"] = map[string]any{
				"configRevision":  f.rev,
				"targetPodUid":    f.pods[1].UID,
				"skippedSettings": []any{},
			}
		}
		if phase == "excluding" || phase == "excluded" || phase == "holding" {
			saved["sharedSourceExclusionStarted"] = map[string]any{"podUid": f.pods[0].UID, "excludedAgentIds": []any{f.agent}}
		}
		if phase == "excluded" || phase == "holding" {
			saved["sharedSourceExclusionConfirmed"] = map[string]any{"podUid": f.pods[0].UID, "excludedAgentIds": []any{f.agent}}
		}
		if phase == "holding" {
			saved["targetSchedulerMigrationId"] = f.migID + "-declarations"
			dispatch := map[string]any{
				"uid":                        f.uid,
				"slug":                       f.slug,
				"gatewayId":                  f.to,
				"fromGatewayId":              f.from,
				"assignmentEpoch":            f.epoch + 1,
				"operationId":                f.opID,
				"claimStartedAt":             claimAt,
				"attemptId":                  fmt.Sprintf("%s-%d", f.opID, claimAt),
				"dispatchClaimStartedAt":     claimAt,
				"phase":                      "dispatched",
				"dispatchedAt":               claimAt,
				"targetRelease":              releases[1],
				"expectedSystemConfigCommit": f.rev,
				"workspaceCommits":           map[string]any{"workspace": f.rev},
				"freshRuntimeStores":         true,
				"rebuildActivationScope":     activationScope(f.mustUser(t)),
				"plannedSharedRestore":       input["plannedSharedRestore"],
				"sharedSourceExclusion":      saved["sharedSourceExclusionConfirmed"],
			}
			opDoc["restoreAttempt"] = dispatch
			check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID:            f.to,
				UID:                  f.uid,
				Slug:                 f.slug,
				State:                "migrating",
				Source:               "migrate-user",
				Epoch:                f.epoch + 1,
				CreatedAt:            claimAt,
				UpdatedAt:            claimAt,
				UpdatedByOperationID: &f.opID,
			}))
			check(db.Users.SetFence(ctx, f.uid, "restoreFence", dispatch, "absent"))
		}
		opDoc["sourceRuntimeRecovery"] = saved
		check(db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{
			UID:             f.uid,
			MigrationID:     f.migID,
			Slug:            f.slug,
			SourceGatewayID: f.from,
			TargetGatewayID: f.to,
			SnapshotAt:      claimAt,
			NativeExport:    map[string]any{"agentIds": []any{f.agent}, "snapshot": map[string]any{"version": 1, "agentIds": []any{f.agent}, "operationId": f.migID, "jobs": []any{}, "scratch": []any{}}},
			Records:         []any{},
			Skipped:         []any{},
		}))
	}
	check(db.Journal.CreateOperation(ctx, opDoc))

	return f
}

func (f *autoSharedFixture) mustOp(t *testing.T) platformstate.OperationRecord {
	t.Helper()
	op, err := f.db.Journal.GetOperation(t.Context(), f.opID)
	if err != nil || op == nil {
		t.Fatalf("read op: %v", err)
	}
	return *op
}

func (f *autoSharedFixture) mustUser(t *testing.T) *platformstate.PlatformUserRecord {
	t.Helper()
	u, err := f.db.Users.Get(t.Context(), f.uid)
	if err != nil || u == nil {
		t.Fatalf("read user: %v", err)
	}
	return u
}

func (f *autoSharedFixture) updateRegistryPod(t *testing.T, id string, pod surge.SurgePod) {
	t.Helper()
	if err := f.db.FleetRegistry.Patch(t.Context(), id, map[string]any{
		"kubernetes": map[string]any{
			"status":     "ready",
			"totalPods":  1,
			"readyPods":  1,
			"pods":       []any{map[string]any{"uid": pod.UID, "name": pod.Name}},
			"observedAt": f.now.UnixMilli(),
		},
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresAutoSharedPreflightTransientRetry(t *testing.T) {
	f := newAutoSharedFixture(t, "saved")
	attempts := 0
	f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		action := strings.Split(req.URL.Path, "/")[1]
		switch action {
		case "durable-rebuild-preflight":
			attempts++
			w := httptest.NewRecorder()
			switch attempts {
			case 1:
				return nil, context.DeadlineExceeded
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "durable_config_preflight_transient"})
				return w.Result(), nil
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"configRevision": f.rev, "skippedSettings": []any{}})
				return w.Result(), nil
			}
		case "fleet-state":
			w := httptest.NewRecorder()
			_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": f.from, "podUid": f.pods[0].UID, "startedAt": 1, "customers": []string{f.slug}, "migratingIn": []string{}, "status": "ready"})
			return w.Result(), nil
		case "unmount":
			t.Fatal("should not unmount until preflight succeeds")
			return nil, nil
		default:
			t.Fatalf("unexpected action %s", action)
			return nil, nil
		}
	})

	// Attempt 1: timeout -> must retry, NOT roll back.
	err := f.d.runOperation(t.Context(), f.mustOp(t))
	if !loops.IsRetrying(err) {
		t.Fatalf("attempt 1 err = %v; want loops.IsRetrying", err)
	}
	op := f.mustOp(t)
	if op.SourceRuntimeRecovery["sharedSourceRollback"] != nil || op.Output["phase"] != "saved" || number(op.Output["preflightRetries"]) != 1 || op.NextAttemptAt == nil {
		t.Fatalf("attempt 1 rolled back or missed retry state: phase=%v rollback=%v retries=%v next=%v", op.Output["phase"], op.SourceRuntimeRecovery["sharedSourceRollback"], op.Output["preflightRetries"], op.NextAttemptAt)
	}

	// Attempt 2: 503 transient -> must retry, NOT roll back.
	f.now = time.UnixMilli(*op.NextAttemptAt)
	err = f.d.runOperation(t.Context(), f.mustOp(t))
	if !loops.IsRetrying(err) {
		t.Fatalf("attempt 2 err = %v; want loops.IsRetrying", err)
	}
	op = f.mustOp(t)
	if op.SourceRuntimeRecovery["sharedSourceRollback"] != nil || op.Output["phase"] != "saved" || number(op.Output["preflightRetries"]) != 2 || op.NextAttemptAt == nil {
		t.Fatalf("attempt 2 rolled back or missed retry state: phase=%v rollback=%v retries=%v next=%v", op.Output["phase"], op.SourceRuntimeRecovery["sharedSourceRollback"], op.Output["preflightRetries"], op.NextAttemptAt)
	}

	// Attempt 3: succeeds -> advances to prepared and resets preflightRetries.
	f.now = time.UnixMilli(*op.NextAttemptAt)
	if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err != nil {
		t.Fatalf("attempt 3 failed: %v", err)
	}
	op = f.mustOp(t)
	if op.Output["phase"] != "prepared" || op.Output["preflightRetries"] != nil || op.SourceRuntimeRecovery["targetPreflight"] == nil {
		t.Fatalf("attempt 3 did not advance cleanly: %+v %+v", op.Output, op.SourceRuntimeRecovery)
	}

	// Separate fixture: exhausting transient retries rolls back cleanly via compensateAutomatic.
	f2 := newAutoSharedFixture(t, "saved")
	f2.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		action := strings.Split(req.URL.Path, "/")[1]
		w := httptest.NewRecorder()
		switch action {
		case "durable-rebuild-preflight":
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "durable_config_preflight_transient"})
			return w.Result(), nil
		case "fleet-state":
			_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": f2.from, "podUid": f2.pods[0].UID, "startedAt": 1, "customers": []string{f2.slug}, "migratingIn": []string{}, "status": "ready"})
			return w.Result(), nil
		default:
			t.Fatalf("unexpected action %s", action)
			return nil, nil
		}
	})
	for i := 1; i <= 3; i++ {
		if i > 1 {
			f2.now = time.UnixMilli(*f2.mustOp(t).NextAttemptAt)
		}
		_ = f2.d.runOperation(t.Context(), f2.mustOp(t))
	}
	op2 := f2.mustOp(t)
	if op2.SourceRuntimeRecovery["sharedSourceRollback"] != "started" || op2.Output["phase"] != "resume-source-scheduler" {
		t.Fatalf("exhausted transient retries did not roll back: phase=%v rollback=%v", op2.Output["phase"], op2.SourceRuntimeRecovery["sharedSourceRollback"])
	}
}

func TestPostgresAutoSharedPreflightPermanentRefusalRollsBack(t *testing.T) {
	f := newAutoSharedFixture(t, "saved")
	preflightCalls := 0
	f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		action := strings.Split(req.URL.Path, "/")[1]
		w := httptest.NewRecorder()
		switch action {
		case "durable-rebuild-preflight":
			preflightCalls++
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "durable_config_preflight_unavailable"})
			return w.Result(), nil
		case "fleet-state":
			_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": f.from, "podUid": f.pods[0].UID, "startedAt": 1, "customers": []string{f.slug}, "migratingIn": []string{}, "status": "ready"})
			return w.Result(), nil
		default:
			t.Fatalf("unexpected action %s", action)
			return nil, nil
		}
	})
	_ = f.d.runOperation(t.Context(), f.mustOp(t))
	op := f.mustOp(t)
	if preflightCalls != 1 || op.SourceRuntimeRecovery["sharedSourceRollback"] != "started" || op.Output["phase"] != "resume-source-scheduler" {
		t.Fatalf("permanent refusal did not immediately roll back: calls=%d phase=%v rollback=%v", preflightCalls, op.Output["phase"], op.SourceRuntimeRecovery["sharedSourceRollback"])
	}
}

func TestPostgresAutoSharedTargetPodReplacementRebind(t *testing.T) {
	t.Run("saved phase rebinds to healthy replacement pod", func(t *testing.T) {
		f := newAutoSharedFixture(t, "saved")
		replacement := f.pods[1]
		replacement.UID, replacement.Name, replacement.PodIP = f.to+"-pod-2", f.to+"-name-2", "10.1.2.99"
		f.endpoints[f.to] = replacement
		f.updateRegistryPod(t, f.to, replacement)

		var seenPod string
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			var b map[string]any
			_ = json.NewDecoder(req.Body).Decode(&b)
			seenPod = textField(nestedMap(b, "plannedShared"), "targetPodUid")
			w := httptest.NewRecorder()
			_ = json.NewEncoder(w).Encode(map[string]any{"configRevision": f.rev, "skippedSettings": []any{}})
			return w.Result(), nil
		})

		if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err != nil {
			t.Fatalf("rebind in saved phase failed: %v", err)
		}
		op := f.mustOp(t)
		plan := nestedMap(op.Input, "plannedSharedRestore")
		if seenPod != replacement.UID || plan["targetPodUid"] != replacement.UID || plan["targetPodName"] != replacement.Name || op.Output["phase"] != "prepared" || nestedMap(op.SourceRuntimeRecovery, "targetPreflight")["targetPodUid"] != replacement.UID {
			t.Fatalf("target rebind incomplete: seen=%s plan=%v out=%v preflight=%v", seenPod, plan, op.Output, op.SourceRuntimeRecovery["targetPreflight"])
		}
	})

	t.Run("prepared phase rebinds and re-preflights target pod", func(t *testing.T) {
		f := newAutoSharedFixture(t, "prepared")
		replacement := f.pods[1]
		replacement.UID, replacement.Name, replacement.PodIP = f.to+"-pod-2", f.to+"-name-2", "10.1.2.99"
		f.endpoints[f.to] = replacement
		f.updateRegistryPod(t, f.to, replacement)

		preflighted := false
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			action := strings.Split(req.URL.Path, "/")[1]
			if action != "durable-rebuild-preflight" {
				t.Fatalf("unexpected action %s", action)
			}
			var b map[string]any
			_ = json.NewDecoder(req.Body).Decode(&b)
			if textField(nestedMap(b, "plannedShared"), "targetPodUid") != replacement.UID {
				t.Fatalf("preflight targeted wrong pod: %v", b["plannedShared"])
			}
			preflighted = true
			w := httptest.NewRecorder()
			_ = json.NewEncoder(w).Encode(map[string]any{"configRevision": f.rev, "skippedSettings": []any{}})
			return w.Result(), nil
		})

		if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err != nil {
			t.Fatalf("rebind in prepared phase failed: %v", err)
		}
		op := f.mustOp(t)
		plan := nestedMap(op.Input, "plannedSharedRestore")
		if !preflighted || plan["targetPodUid"] != replacement.UID || nestedMap(op.SourceRuntimeRecovery, "targetPreflight")["targetPodUid"] != replacement.UID || op.Output["phase"] != "excluding" {
			t.Fatalf("prepared rebind incomplete: preflighted=%v plan=%v out=%v", preflighted, plan, op.Output)
		}
	})

	t.Run("holding phase without store receipt rebinds op and restoreFence", func(t *testing.T) {
		f := newAutoSharedFixture(t, "holding")
		f.d.env = map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": "postgres://fixture/agent", "OPENCLAW_AGENT_STORE_DSN": "postgres://fixture/agent"}
		f.d.transcriptRead = func(_ context.Context, _ transcriptScope, _ bool, current func() error) error {
			return current()
		}
		replacement := f.pods[1]
		replacement.UID, replacement.Name, replacement.PodIP = f.to+"-pod-2", f.to+"-name-2", "10.1.2.99"
		f.endpoints[f.to] = replacement
		f.updateRegistryPod(t, f.to, replacement)

		preflighted, restoredHost := false, ""
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			action := strings.Split(req.URL.Path, "/")[1]
			w := httptest.NewRecorder()
			switch action {
			case "durable-rebuild-preflight":
				preflighted = true
				_ = json.NewEncoder(w).Encode(map[string]any{"configRevision": f.rev, "skippedSettings": []any{}})
			case "resume-restore":
				restoredHost = req.URL.Hostname()
				_ = json.NewEncoder(w).Encode(map[string]any{"migrationId": f.migID, "slug": f.slug, "restored": true})
			default:
				t.Fatalf("unexpected action %s", action)
			}
			return w.Result(), nil
		})

		err := f.d.durableRebuildStep(t.Context(), f.mustOp(t))
		if !errors.Is(err, errRebuildStores) {
			t.Fatalf("expected errRebuildStores after rebind (no receipt), got %v", err)
		}
		op := f.mustOp(t)
		u := f.mustUser(t)
		if !preflighted || restoredHost != replacement.PodIP ||
			nestedMap(op.Input, "plannedSharedRestore")["targetPodUid"] != replacement.UID ||
			nestedMap(op.RestoreAttempt, "plannedSharedRestore")["targetPodUid"] != replacement.UID ||
			nestedMap(u.Fences.RestoreFence, "plannedSharedRestore")["targetPodUid"] != replacement.UID ||
			nestedMap(op.SourceRuntimeRecovery, "targetPreflight")["targetPodUid"] != replacement.UID {
			t.Fatalf("holding rebind did not update all fences: preflighted=%v restoredHost=%s input=%v attempt=%v fence=%v", preflighted, restoredHost, op.Input["plannedSharedRestore"], op.RestoreAttempt["plannedSharedRestore"], u.Fences.RestoreFence["plannedSharedRestore"])
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *autoSharedFixture)
	}{
		{
			name: "rejects unready replacement pod",
			mutate: func(t *testing.T, f *autoSharedFixture) {
				rep := f.pods[1]
				rep.UID, rep.Name, rep.Ready = f.to+"-pod-unready", f.to+"-name-unready", false
				f.endpoints[f.to] = rep
				f.updateRegistryPod(t, f.to, rep)
			},
		},
		{
			name: "rejects mismatched immutable gateway image",
			mutate: func(t *testing.T, f *autoSharedFixture) {
				rep := f.pods[1]
				rep.UID, rep.Name = f.to+"-pod-badimg", f.to+"-name-badimg"
				rep.ObservedGatewayImage = "reg/gw:r@sha256:" + strings.Repeat("9", 64)
				f.endpoints[f.to] = rep
				f.updateRegistryPod(t, f.to, rep)
			},
		},
		{
			name: "rejects mismatched registry pod",
			mutate: func(t *testing.T, f *autoSharedFixture) {
				rep := f.pods[1]
				rep.UID, rep.Name = f.to+"-pod-drift", f.to+"-name-drift"
				f.endpoints[f.to] = rep
				// Registry intentionally left on old pod.
			},
		},
		{
			name: "rejects target rebind after freshRuntimeStoreReceipt exists",
			mutate: func(t *testing.T, f *autoSharedFixture) {
				op := f.mustOp(t)
				attempt := maps.Clone(op.RestoreAttempt)
				attempt["freshRuntimeStoreReceipt"] = map[string]any{"podUid": f.pods[1].UID, "roster": []string{f.agent}, "reservedAt": f.now.UnixMilli()}
				if err := f.db.Journal.PatchOperation(t.Context(), op.ID, map[string]any{"restoreAttempt": attempt}, opFence(op)); err != nil {
					t.Fatal(err)
				}
				rep := f.pods[1]
				rep.UID, rep.Name = f.to+"-pod-late", f.to+"-name-late"
				f.endpoints[f.to] = rep
				f.updateRegistryPod(t, f.to, rep)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := "saved"
			if strings.Contains(tc.name, "freshRuntimeStoreReceipt") {
				phase = "holding"
			}
			f := newAutoSharedFixture(t, phase)
			tc.mutate(t, f)
			if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			plan := nestedMap(f.mustOp(t).Input, "plannedSharedRestore")
			if plan["targetPodUid"] != f.pods[1].UID {
				t.Fatalf("unsafe rebind occurred for %s: %v", tc.name, plan)
			}
		})
	}
}

func TestPostgresAutoSharedPreExclusionSourcePodRebindAndCompensation(t *testing.T) {
	t.Run("pre-exclusion source pod replacement rebinds and compensates", func(t *testing.T) {
		f := newAutoSharedFixture(t, "saved")
		replacement := f.pods[0]
		replacement.UID, replacement.Name, replacement.PodIP = f.from+"-pod-2", f.from+"-name-2", "10.1.2.88"
		f.endpoints[f.from] = replacement
		f.updateRegistryPod(t, f.from, replacement)

		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": f.from, "podUid": replacement.UID, "startedAt": 1, "customers": []string{f.slug}, "migratingIn": []string{}, "status": "ready"})
			return w.Result(), nil
		})
		if err := f.d.compensateAutomatic(t.Context(), f.mustOp(t)); err != nil {
			t.Fatalf("compensateAutomatic failed after pre-exclusion source replacement: %v", err)
		}
		op := f.mustOp(t)
		if op.Input["sourcePodUid"] != replacement.UID || op.Input["sourcePodName"] != replacement.Name || op.SourceRuntimeRecovery["sharedSourceRollback"] != "started" {
			t.Fatalf("expected source rebind + rollback start, got input=%v recovery=%v", op.Input, op.SourceRuntimeRecovery)
		}
	})

	t.Run("post-exclusion source pod replacement is rejected", func(t *testing.T) {
		f := newAutoSharedFixture(t, "excluding")
		replacement := f.pods[0]
		replacement.UID, replacement.Name = f.from+"-pod-2", f.from+"-name-2"
		f.endpoints[f.from] = replacement
		f.updateRegistryPod(t, f.from, replacement)

		if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err == nil {
			t.Fatal("accepted post-exclusion source pod replacement")
		}
		if f.mustOp(t).Input["sourcePodUid"] != f.pods[0].UID {
			t.Fatal("post-exclusion source pod was rebound")
		}
	})
}

func TestPostgresAutoSharedUncompensableFailureFallsThroughToStall(t *testing.T) {
	t.Run("saved phase falls through when compensateAutomatic errors", func(t *testing.T) {
		f := newAutoSharedFixture(t, "saved")
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			action := strings.Split(req.URL.Path, "/")[1]
			w := httptest.NewRecorder()
			switch action {
			case "durable-rebuild-preflight":
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "durable_config_preflight_unavailable"})
			case "fleet-state":
				// Source customer missing -> compensateAutomatic fails!
				_ = json.NewEncoder(w).Encode(map[string]any{"gatewayId": f.from, "podUid": f.pods[0].UID, "startedAt": 1, "customers": []string{}, "migratingIn": []string{}, "status": "ready"})
			}
			return w.Result(), nil
		})
		for i := 1; i <= 3; i++ {
			_ = f.d.runOperation(t.Context(), f.mustOp(t))
		}
		op := f.mustOp(t)
		if number(op.Output["failures"]) != 3 || number(op.Output["stalledSince"]) <= 0 {
			t.Fatalf("uncompensable saved failure did not record stall: %+v", op.Output)
		}
		f.now = time.UnixMilli(number(op.Output["stalledSince"]) + stallInterval)
		f.updateRegistryPod(t, f.from, f.pods[0])
		f.updateRegistryPod(t, f.to, f.pods[1])
		_ = f.d.runOperation(t.Context(), f.mustOp(t))
		op = f.mustOp(t)
		if op.Status != "pending" || op.StallPark == nil {
			t.Fatalf("uncompensable saved failure did not park: status=%s stallPark=%v out=%v", op.Status, op.StallPark, op.Output)
		}
	})

	t.Run("excluded phase falls through to trackRebuildStall and parks", func(t *testing.T) {
		f := newAutoSharedFixture(t, "excluded")
		f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
			t.Fatalf("unexpected HTTP call %s", req.URL.Path)
			return nil, nil
		})
		// Break schedule transfer ownership so exclude fails with errRebuildOwner (uncompensable).
		tr, err := f.db.ScheduleTransfers.Get(t.Context(), f.uid, f.migID)
		if err != nil || tr == nil {
			t.Fatalf("read transfer: %v", err)
		}
		if err := f.db.ScheduleTransfers.Patch(t.Context(), f.uid, f.migID, map[string]any{"targetGatewayId": "shared-other"}, tr.Revision); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 3; i++ {
			_ = f.d.runOperation(t.Context(), f.mustOp(t))
		}
		op := f.mustOp(t)
		if number(op.Output["failures"]) != 3 || number(op.Output["stalledSince"]) <= 0 {
			t.Fatalf("excluded failure did not record stall: %+v", op.Output)
		}
		f.now = time.UnixMilli(number(op.Output["stalledSince"]) + stallInterval)
		f.updateRegistryPod(t, f.to, f.pods[1])
		_ = f.d.runOperation(t.Context(), f.mustOp(t))
		op = f.mustOp(t)
		if op.Status != "pending" || op.StallPark == nil {
			t.Fatalf("excluded failure did not park: status=%s stallPark=%v out=%v", op.Status, op.StallPark, op.Output)
		}
		// Verify operator resume works cleanly for a parked non-holding automatic shared rebuild.
		park := maps.Clone(op.StallPark)
		park["resumedAt"], park["resumedBy"] = f.now.UnixMilli(), "operator"
		if err := f.db.Journal.PatchOperation(t.Context(), op.ID, map[string]any{"stallPark": park}, opFence(op)); err != nil {
			t.Fatal(err)
		}
		if err := f.d.resumeRebuild(t.Context(), f.mustOp(t)); err != nil {
			t.Fatalf("resumeRebuild failed for parked excluded op: %v", err)
		}
		resumed := f.mustOp(t)
		if resumed.Status != "running" || resumed.Output["phase"] != "excluded" {
			t.Fatalf("unexpected resumed state: status=%s output=%v", resumed.Status, resumed.Output)
		}
	})
}
