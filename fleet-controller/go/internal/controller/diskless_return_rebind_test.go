package controller

import (
	"context"
	"encoding/json"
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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type rebindTestPods struct {
	mockKubeTransport
	items []map[string]any
}

func (p *rebindTestPods) Request(_ context.Context, _ kube.HTTPRequest) (*kube.HTTPResponse, error) {
	raw, err := json.Marshal(map[string]any{"items": p.items})
	return &kube.HTTPResponse{Status: 200, Body: raw}, err
}

func makePodObj(gatewayID string, pod surge.SurgePod, opts ...func(map[string]any)) map[string]any {
	var containers []any
	for name, image := range map[string]string{"gateway": pod.ObservedGatewayImage, "gateway-edge": pod.ObservedEdgeImage} {
		containers = append(containers, map[string]any{
			"name":        name,
			"image":       image,
			"imageID":     image,
			"containerID": pod.UID + "-" + name,
			"state":       map[string]any{"running": map[string]any{}},
		})
	}
	ready := "True"
	if !pod.Ready {
		ready = "False"
	}
	obj := map[string]any{
		"metadata": map[string]any{
			"name":   pod.Name,
			"uid":    pod.UID,
			"labels": map[string]string{"gateway-id": gatewayID},
		},
		"spec": map[string]any{"containers": containers},
		"status": map[string]any{
			"phase":             "Running",
			"podIP":             pod.PodIP,
			"containerStatuses": containers,
			"conditions":        []any{map[string]string{"type": "Ready", "status": ready}},
		},
	}
	for _, opt := range opts {
		opt(obj)
	}
	return obj
}

type disklessFixture struct {
	t      *testing.T
	ctx    context.Context
	db     *platformstate.Store
	d      *deploymentReconciler
	pods   *rebindTestPods
	uid    string
	slug   string
	from   string
	to     string
	agent  string
	id     string
	actID  string
	now    int64
	sha    string
	srcSHA string
	rev    string
	tag    string
	podA   surge.SurgePod
	podB   surge.SurgePod
	fresh  bool

	preflightPodIP string
	preflightSHA   string
	lastCallIP     string
	bindReceipt    bool
	reserveOnly    bool
	activated      bool
	restored       bool
	verified       bool
	resumed        bool
}

func newDisklessFixture(t *testing.T, fresh bool) *disklessFixture {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	type obj = map[string]any
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-rebind-test")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("go_diskless_rebind_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	f := &disklessFixture{
		t:           t,
		ctx:         ctx,
		db:          db,
		uid:         "u1",
		slug:        "alice",
		from:        "gw-alice",
		to:          "shared-a",
		agent:       "octogee-alice-coach",
		id:          "builder-return-gw-alice-g2",
		actID:       "builder-activate-gw-alice-g2",
		now:         1000000,
		sha:         strings.Repeat("b", 40),
		srcSHA:      strings.Repeat("b", 40),
		rev:         strings.Repeat("c", 40),
		tag:         "release@sha256:" + strings.Repeat("d", 64),
		fresh:       fresh,
		bindReceipt: true,
	}
	if fresh {
		f.srcSHA = strings.Repeat("e", 40)
	}
	f.podA = surge.SurgePod{
		UID:                  "pod-a",
		Name:                 "octogee-gateway-shared-a-app-12",
		PodIP:                "10.0.0.4",
		Ready:                true,
		ObservedGatewayImage: "example.org/gateway:" + f.tag,
		ObservedEdgeImage:    "example.org/edge:" + f.tag,
	}
	f.podB = surge.SurgePod{
		UID:                  "pod-b",
		Name:                 "octogee-gateway-shared-a-app-99",
		PodIP:                "10.0.0.9",
		Ready:                true,
		ObservedGatewayImage: "example.org/gateway:" + f.tag,
		ObservedEdgeImage:    "example.org/edge:" + f.tag,
	}
	f.pods = &rebindTestPods{items: []map[string]any{makePodObj(f.to, f.podA)}}
	f.d = &deploymentReconciler{
		store: db,
		k8s:   kube.NewClient("fixture", f.pods),
		surge: &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t)},
		now:   func() time.Time { return time.UnixMilli(f.now) },
	}
	payload := obj{
		"openclawSourceSha": f.sha,
		"imageRepository":   "example.org/gateway",
		"imageTag":          f.tag,
		"gatewayEdgeImage":  obj{"imageRepository": "example.org/edge", "imageTag": f.tag},
	}
	writer := obj{"podUid": "gone", "podName": "octogee-gateway-gw-alice-a-b", "exclusion": obj{"at": f.now - 1, "method": "terminal-pod"}}
	for _, gateway := range []string{f.to, f.from} {
		root := obj{
			"gatewayId": gateway, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}
		release := maps.Clone(payload)
		beat := obj{"status": "ready", "lastHeartbeatAt": f.now}
		rt := obj{
			"gatewayId": gateway, "runtime": "cluster", "lifecycle": "serving", "release": 1,
			"createdAt": 1, "helm": obj{}, "lastError": obj{}, "heartbeat": beat, "openclawHealthyBuild": f.sha,
		}
		if gateway == f.from {
			root["gatewayClass"], root["imageProfile"], root["builderSlug"], root["ownerUid"] = "isolated", "isolated", f.slug, f.uid
			root["sizingTier"], root["sizingProfile"] = "s", "starter"
			root["allocation"] = obj{"leaseId": "wake", "generation": 2, "claimedByUid": f.uid, "ephemeralHomeGiB": 4}
			root["ephemeralWriter"] = writer
			release["openclawSourceSha"] = f.srcSHA
			beat["configStatus"] = obj{"acceptedCheckpoint": obj{"uid": f.uid, "assignmentEpoch": 3, "podUid": "gone", "observedAt": 3, "commit": f.rev}}
		} else {
			rt["kubernetes"] = obj{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": f.now, "pods": []any{obj{"uid": f.podA.UID, "name": f.podA.Name}}}
		}
		check(db.Gateways.CreateRoot(ctx, root))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: gateway, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: release, PayloadHash: helm.CanonicalFingerprint(release),
		}))
		check(db.FleetRegistry.Create(ctx, rt))
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: f.uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, f.uid, platformstate.AdmitUserInput{Slug: f.slug, Persona: obj{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: f.from, UID: f.uid, Slug: f.slug, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1}))
	sched := obj{"gatewayId": f.from, "assignmentEpoch": 3, "observedAt": 2, "snapshot": obj{"version": 1, "operationId": "saved", "agentIds": []string{f.agent}, "jobs": []any{}, "scratch": []any{}}}
	check(db.Users.Patch(ctx, f.uid, obj{
		"gateway":             obj{"gatewayId": f.from, "gatewayAssignedAt": 1},
		"openclaw":            obj{"status": "complete"},
		"workspaceCheckpoint": obj{"gatewayId": f.from, "assignmentEpoch": 3, "commits": obj{"workspace": f.rev}, "observedAt": 2},
		"scheduleCheckpoint":  sched,
	}, nil))
	lease := obj{
		"leaseId": "wake", "generation": 2, "targetGatewayId": f.from, "sourceGatewayId": f.to,
		"sourceAssignmentEpoch": 2, "activationOperationId": f.actID, "status": "returning",
		"returnOperationId": f.id, "returningAt": 3, "returnReason": "admin-return",
	}
	check(db.Users.SetActivationLease(ctx, f.uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	gen, gw := 2, f.from
	check(db.AgentStores.Put(ctx, f.uid, platformstate.AgentStoreRecord{
		Kind: "agent", AgentID: f.agent, GatewayID: &gw, Generation: &gen,
		StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_old", RecordedAt: 1,
	}))
	m := adminapi.PlacementMove{UID: f.uid, Slug: f.slug, From: f.from, To: f.to, Source: "builder-activation-lease", ID: f.id, DurableRecovery: true}
	_, err = m.Enqueue(ctx, db, f.now, false)
	check(err)

	f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b obj
		check(json.NewDecoder(req.Body).Decode(&b))
		action := strings.Split(req.URL.Path, "/")[1]
		f.lastCallIP = req.URL.Hostname()
		out := obj{"migrationId": "mig-" + f.id, "slug": f.slug}
		switch action {
		case "durable-rebuild-preflight":
			f.preflightPodIP = req.URL.Hostname()
			f.preflightSHA = textField(b, "targetOpenClawSourceSha")
			out["configRevision"], out["skippedSettings"] = f.rev, []any{}
		case "resume-restore":
			op := f.read()
			if op.CutoverCommittedAt == nil {
				t.Fatal("resume-restore before cutover")
			}
			isFresh := b["freshRuntimeStores"] == true
			if f.reserveOnly {
				intent := maps.Clone(op.RestoreAttempt)
				intent["freshRuntimeStoreReceipt"] = obj{
					"podUid":        textField(op.Output, "targetPodUid"),
					"sourceAnchors": []any{obj{"storeId": "11111111-0000-0000-0000-000000000001", "schema": "agent_old"}},
					"roster":        []string{f.agent},
					"reservedAt":    f.now,
				}
				check(db.Journal.PatchOperation(ctx, f.id, obj{"restoreAttempt": intent}, opFence(*op)))
				return nil, fmt.Errorf("injected crash after reservation")
			}
			if isFresh {
				if f.bindReceipt {
					next, dstGW := 4, f.to
					check(db.AgentStores.Put(ctx, f.uid, platformstate.AgentStoreRecord{
						Kind: "agent", AgentID: f.agent, GatewayID: &dstGW, AssignmentEpoch: &next,
						StoreID: "11111111-0000-0000-0000-000000000002", Schema: "agent_new", RecordedAt: f.now,
					}))
					intent := maps.Clone(op.RestoreAttempt)
					intent["freshRuntimeStoreReceipt"] = obj{
						"podUid":        textField(op.Output, "targetPodUid"),
						"anchors":       []any{obj{"agentId": f.agent, "schema": "agent_new", "storeId": "11111111-0000-0000-0000-000000000002"}},
						"sourceAnchors": []any{obj{"storeId": "11111111-0000-0000-0000-000000000001", "schema": "agent_old"}},
						"auxiliary":     []any{},
						"roster":        []string{f.agent},
						"reservedAt":    f.now,
						"boundAt":       f.now,
					}
					check(db.Journal.PatchOperation(ctx, f.id, obj{"restoreAttempt": intent}, opFence(*op)))
				}
				out["configOmissions"] = []any{}
			} else {
				next, dstGW := 4, f.to
				check(db.AgentStores.Put(ctx, f.uid, platformstate.AgentStoreRecord{
					Kind: "agent", AgentID: f.agent, GatewayID: &dstGW, AssignmentEpoch: &next,
					StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_old", RecordedAt: f.now,
				}))
			}
			out["restored"], f.restored = true, true
		case "scheduler":
			out["operationId"], out["phase"], out["drained"], out["agentIds"] = b["migrationId"], b["phase"], true, []string{f.agent}
			switch b["phase"] {
			case "stage-requester":
				out["stageRequesterProfileId"], out["agentIds"] = nil, []any{}
			case "stage", "abort":
			case "activate":
				f.activated = true
			default:
				t.Fatalf("unexpected scheduler phase %v", b["phase"])
			}
		case "verify":
			out["ready"], f.verified = true, true
			out["checks"] = obj{"customerDir": true, "mountMarked": true, "coachWired": true}
		case "resume":
			out["resumed"], f.resumed = true, true
		default:
			t.Fatalf("unexpected action %s", action)
		}
		w := httptest.NewRecorder()
		check(json.NewEncoder(w).Encode(out))
		return w.Result(), nil
	})
	return f
}

func (f *disklessFixture) read() *platformstate.OperationRecord {
	f.t.Helper()
	op, err := f.db.Journal.GetOperation(f.ctx, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return op
}

func (f *disklessFixture) user() *platformstate.PlatformUserRecord {
	f.t.Helper()
	u, err := f.db.Users.Get(f.ctx, f.uid)
	if err != nil {
		f.t.Fatal(err)
	}
	return u
}

func (f *disklessFixture) step() error {
	return f.d.disklessReturnStep(f.ctx, *f.read())
}

func (f *disklessFixture) tick() error {
	return f.d.advanceOperation(f.ctx, *f.read())
}

func (f *disklessFixture) advanceToPhase(target string) {
	f.t.Helper()
	for range 12 {
		op := f.read()
		if textField(op.Output, "phase") == target {
			return
		}
		if err := f.step(); err != nil {
			f.t.Fatalf("advancing to %s failed at %v: %v", target, op.Output["phase"], err)
		}
	}
	f.t.Fatalf("did not reach phase %s (at %v)", target, f.read().Output["phase"])
}

func (f *disklessFixture) replacePod(next surge.SurgePod, podOpts ...func(map[string]any)) {
	f.t.Helper()
	f.pods.items = []map[string]any{makePodObj(f.to, next, podOpts...)}
	rt, err := f.db.FleetRegistry.Get(f.ctx, f.to)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.FleetRegistry.Patch(f.ctx, f.to, map[string]any{
		"kubernetes": map[string]any{
			"status":     "ready",
			"readyPods":  1,
			"totalPods":  1,
			"observedAt": f.now,
			"pods":       []any{map[string]any{"uid": next.UID, "name": next.Name}},
		},
	}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *disklessFixture) upgradeTarget(next surge.SurgePod, release int, sha, tag string) {
	f.t.Helper()
	next.ObservedGatewayImage = "example.org/gateway:" + tag
	next.ObservedEdgeImage = "example.org/edge:" + tag
	payload := map[string]any{
		"openclawSourceSha": sha,
		"imageRepository":   "example.org/gateway",
		"imageTag":          tag,
		"gatewayEdgeImage":  map[string]any{"imageRepository": "example.org/edge", "imageTag": tag},
	}
	if _, err := f.db.Gateways.AppendRelease(f.ctx, platformstate.AppendGatewayReleaseInput{
		GatewayID: f.to, ExpectedLatestRelease: release - 1, CreatedAt: f.now, CreatedBy: "fixture", UpdatedBy: "fixture",
		Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload), Activate: true,
	}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.Gateways.PatchRoot(f.ctx, f.to, map[string]any{
		"liveRelease": release, "updatedAt": f.now,
	}, nil); err != nil {
		f.t.Fatal(err)
	}
	rt, err := f.db.FleetRegistry.Get(f.ctx, f.to)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.FleetRegistry.Patch(f.ctx, f.to, map[string]any{
		"release":              release,
		"openclawHealthyBuild": sha,
		"kubernetes": map[string]any{
			"status":     "ready",
			"readyPods":  1,
			"totalPods":  1,
			"observedAt": f.now,
			"pods":       []any{map[string]any{"uid": next.UID, "name": next.Name}},
		},
	}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
		f.t.Fatal(err)
	}
	f.pods.items = []map[string]any{makePodObj(f.to, next)}
}

func assertDisklessCompleted(t *testing.T, f *disklessFixture, wantPod surge.SurgePod) {
	t.Helper()
	op := f.read()
	u := f.user()
	if op.Status != "succeeded" || !f.activated || op.RestoreAttempt["phase"] != "acknowledged" ||
		u.Gateway.GatewayID != f.to || u.Fences.RestoreFence != nil ||
		op.Output["targetPodUid"] != wantPod.UID || op.Output["targetPodName"] != wantPod.Name {
		t.Fatalf("incomplete or mismatched completion: status=%s activated=%v out=%v attempt=%v fence=%v",
			op.Status, f.activated, op.Output, op.RestoreAttempt, u.Fences.RestoreFence)
	}
	if f.fresh {
		if nestedMap(op.RestoreAttempt, "freshPreflight")["targetPodUid"] != wantPod.UID {
			t.Fatalf("freshPreflight not rebound to %s: %v", wantPod.UID, op.RestoreAttempt["freshPreflight"])
		}
		if nestedMap(op.RestoreAttempt, "freshRuntimeStoreReceipt")["podUid"] != wantPod.UID {
			t.Fatalf("freshRuntimeStoreReceipt not rebound to %s: %v", wantPod.UID, op.RestoreAttempt["freshRuntimeStoreReceipt"])
		}
	}
}

func TestPostgresDisklessReturnRebindClaimed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		fresh   bool
		upgrade bool
		newSHA  string
		newTag  string
	}{
		{name: "same-build-pod-replaced", fresh: false},
		{name: "fresh-pod-replaced", fresh: true},
		{name: "fresh-pod-upgraded", fresh: true, upgrade: true, newSHA: strings.Repeat("f", 40), newTag: "release-v2@sha256:" + strings.Repeat("1", 64)},
		{name: "same-to-cross-build-upgrade", fresh: false, upgrade: true, newSHA: strings.Repeat("a", 40), newTag: "release-v2@sha256:" + strings.Repeat("2", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDisklessFixture(t, tc.fresh)
			f.advanceToPhase("claimed")
			if tc.upgrade {
				f.upgradeTarget(f.podB, 2, tc.newSHA, tc.newTag)
				if !tc.fresh {
					f.fresh = true // upgrade switched same-build to cross-build before cutover
				}
			} else {
				f.replacePod(f.podB)
			}
			if err := f.tick(); err != nil {
				t.Fatalf("expected rebind and completion in claimed, got error: %v", err)
			}
			if f.fresh {
				if f.preflightPodIP != f.podB.PodIP {
					t.Fatalf("expected RebuildPreflight on replacement pod %s, got %s", f.podB.PodIP, f.preflightPodIP)
				}
				if tc.upgrade && f.preflightSHA != tc.newSHA {
					t.Fatalf("expected RebuildPreflight SHA %s, got %s", tc.newSHA, f.preflightSHA)
				}
			}
			assertDisklessCompleted(t, f, f.podB)
		})
	}
}

func TestPostgresDisklessReturnRebindPostCommit(t *testing.T) {
	t.Parallel()
	t.Run("same-build", func(t *testing.T) {
		for _, phase := range []string{"dispatched", "restored", "staged", "verified", "activated"} {
			t.Run(phase, func(t *testing.T) {
				f := newDisklessFixture(t, false)
				f.advanceToPhase(phase)
				origWriter := f.read().Output["writer"]
				f.replacePod(f.podB)
				if err := f.tick(); err != nil {
					t.Fatalf("expected rebind and completion from %s, got error: %v", phase, err)
				}
				op := f.read()
				if fmt.Sprint(op.Output["writer"]) != fmt.Sprint(origWriter) {
					t.Fatalf("writer changed during rebind: %v vs %v", op.Output["writer"], origWriter)
				}
				assertDisklessCompleted(t, f, f.podB)
			})
		}
	})

	t.Run("fresh", func(t *testing.T) {
		for _, phase := range []string{"dispatched", "restored", "staged", "acknowledged", "resumed", "activated"} {
			t.Run(phase, func(t *testing.T) {
				f := newDisklessFixture(t, true)
				f.advanceToPhase(phase)
				f.replacePod(f.podB)
				if err := f.tick(); err != nil {
					t.Fatalf("expected rebind and completion from %s, got error: %v", phase, err)
				}
				assertDisklessCompleted(t, f, f.podB)
			})
		}
	})

	t.Run("fresh-dispatched-reserved-receipt", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		f.reserveOnly = true
		if err := f.step(); err == nil {
			t.Fatal("expected injected crash after store reservation")
		}
		if nestedMap(f.read().RestoreAttempt, "freshRuntimeStoreReceipt")["podUid"] != f.podA.UID {
			t.Fatal("receipt not reserved on podA")
		}
		f.reserveOnly = false
		f.replacePod(f.podB)
		if err := f.step(); err != nil {
			t.Fatalf("expected rebind with reserved receipt in dispatched, got: %v", err)
		}
		if f.lastCallIP != f.podB.PodIP {
			t.Fatalf("expected resume-restore on %s, got %s", f.podB.PodIP, f.lastCallIP)
		}
		if f.user().Fences.RestoreFence == nil || nestedMap(f.user().Fences.RestoreFence, "freshPreflight")["targetPodUid"] != f.podB.UID {
			t.Fatalf("restoreFence not updated to podB or cleared prematurely: %v", f.user().Fences.RestoreFence)
		}
		if err := f.tick(); err != nil {
			t.Fatalf("expected completion after rebind, got: %v", err)
		}
		assertDisklessCompleted(t, f, f.podB)
	})

	t.Run("fresh-dispatched-bound-receipt", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		// Bind receipt and AgentStores on podA, but leave phase at dispatched.
		op := f.read()
		next, dstGW := 4, f.to
		if err := f.db.AgentStores.Put(f.ctx, f.uid, platformstate.AgentStoreRecord{
			Kind: "agent", AgentID: f.agent, GatewayID: &dstGW, AssignmentEpoch: &next,
			StoreID: "11111111-0000-0000-0000-000000000002", Schema: "agent_new", RecordedAt: f.now,
		}); err != nil {
			t.Fatal(err)
		}
		intent := maps.Clone(op.RestoreAttempt)
		intent["freshRuntimeStoreReceipt"] = map[string]any{
			"podUid":        f.podA.UID,
			"anchors":       []any{map[string]any{"agentId": f.agent, "schema": "agent_new", "storeId": "11111111-0000-0000-0000-000000000002"}},
			"sourceAnchors": []any{map[string]any{"storeId": "11111111-0000-0000-0000-000000000001", "schema": "agent_old"}},
			"auxiliary":     []any{},
			"roster":        []string{f.agent},
			"reservedAt":    f.now,
			"boundAt":       f.now,
		}
		if err := f.db.Journal.PatchOperation(f.ctx, f.id, map[string]any{"restoreAttempt": intent}, opFence(*op)); err != nil {
			t.Fatal(err)
		}
		f.replacePod(f.podB)
		f.bindReceipt = false // simulate broker returning already-bound receipt
		if err := f.tick(); err != nil {
			t.Fatalf("expected rebind and completion with bound receipt in dispatched, got: %v", err)
		}
		assertDisklessCompleted(t, f, f.podB)
	})
}

func TestPostgresDisklessReturnRebindSecurityRefusals(t *testing.T) {
	t.Parallel()
	t.Run("wrong-gateway-label", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		f.replacePod(f.podB)
		f.pods.items = []map[string]any{makePodObj("shared-other", f.podB)}
		if err := f.step(); err == nil {
			t.Fatal("accepted pod labeled for wrong gateway")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on rejected rebind")
		}
	})

	t.Run("unready-pod", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		unready := f.podB
		unready.Ready = false
		f.replacePod(unready)
		if err := f.step(); err == nil {
			t.Fatal("accepted unready replacement pod")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on rejected rebind")
		}
	})

	t.Run("terminating-pod", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		f.replacePod(f.podB, func(obj map[string]any) {
			obj["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-21T00:00:00Z"
		})
		if err := f.step(); err == nil {
			t.Fatal("accepted terminating replacement pod")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on rejected rebind")
		}
	})

	t.Run("crashlooping-pod", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		f.replacePod(f.podB, func(obj map[string]any) {
			statuses := obj["status"].(map[string]any)["containerStatuses"].([]any)
			for _, raw := range statuses {
				cs := raw.(map[string]any)
				if cs["name"] == "gateway" {
					cs["state"] = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}
				}
			}
		})
		if err := f.step(); err == nil {
			t.Fatal("accepted crashlooping replacement pod")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on rejected rebind")
		}
	})

	t.Run("two-pods-during-rollout", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		f.replacePod(f.podB)
		f.pods.items = []map[string]any{makePodObj(f.to, f.podA), makePodObj(f.to, f.podB)}
		if err := f.step(); err == nil {
			t.Fatal("accepted ambiguous two-pod target")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on rejected rebind")
		}
	})

	t.Run("mismatched-release-post-commit-fresh", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		f.upgradeTarget(f.podB, 2, strings.Repeat("f", 40), "release-v2@sha256:"+strings.Repeat("3", 64))
		if err := f.step(); err == nil {
			t.Fatal("accepted post-commit release upgrade without preflight")
		}
		op := f.read()
		if op.Output["targetPodUid"] != f.podA.UID || f.user().Fences.RestoreFence == nil || nestedMap(f.user().Fences.RestoreFence, "freshPreflight")["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid or restoreFence on rejected release mismatch")
		}
	})

	t.Run("mismatched-release-post-commit-same-build", func(t *testing.T) {
		f := newDisklessFixture(t, false)
		f.advanceToPhase("dispatched")
		f.upgradeTarget(f.podB, 2, strings.Repeat("f", 40), "release-v2@sha256:"+strings.Repeat("4", 64))
		if err := f.step(); err == nil {
			t.Fatal("accepted post-commit release mismatch on same-build return")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on rejected release mismatch")
		}
	})

	t.Run("tampered-fresh-preflight-pod-uid", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("dispatched")
		op := f.read()
		intent := maps.Clone(op.RestoreAttempt)
		pf := maps.Clone(nestedMap(intent, "freshPreflight"))
		pf["targetPodUid"] = "tampered-pod"
		intent["freshPreflight"] = pf
		if err := f.db.Journal.PatchOperation(f.ctx, f.id, map[string]any{"restoreAttempt": intent}, opFence(*op)); err != nil {
			t.Fatal(err)
		}
		if err := f.db.Users.SetFence(f.ctx, f.uid, "restoreFence", intent, f.user().Fences.RestoreFence); err != nil {
			t.Fatal(err)
		}
		f.replacePod(f.podB)
		if err := f.step(); err == nil {
			t.Fatal("accepted tampered freshPreflight.targetPodUid during rebind")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on tampered freshPreflight")
		}
	})

	t.Run("tampered-receipt-pod-uid", func(t *testing.T) {
		f := newDisklessFixture(t, true)
		f.advanceToPhase("restored")
		op := f.read()
		intent := maps.Clone(op.RestoreAttempt)
		rc := maps.Clone(nestedMap(intent, "freshRuntimeStoreReceipt"))
		rc["podUid"] = "tampered-pod"
		intent["freshRuntimeStoreReceipt"] = rc
		if err := f.db.Journal.PatchOperation(f.ctx, f.id, map[string]any{"restoreAttempt": intent}, opFence(*op)); err != nil {
			t.Fatal(err)
		}
		f.replacePod(f.podB)
		if err := f.step(); err == nil {
			t.Fatal("accepted tampered freshRuntimeStoreReceipt.podUid during rebind")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid on tampered receipt")
		}
	})

	t.Run("claimed-upgrade-missing-config-checkpoint", func(t *testing.T) {
		f := newDisklessFixture(t, false)
		f.advanceToPhase("claimed")
		rt, err := f.db.FleetRegistry.Get(f.ctx, f.from)
		if err != nil {
			t.Fatal(err)
		}
		beat := maps.Clone(rt.Heartbeat)
		delete(beat, "configStatus")
		if err := f.db.FleetRegistry.Patch(f.ctx, f.from, map[string]any{"heartbeat": beat}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
			t.Fatal(err)
		}
		f.upgradeTarget(f.podB, 2, strings.Repeat("a", 40), "release-v2@sha256:"+strings.Repeat("5", 64))
		if err := f.step(); err == nil {
			t.Fatal("accepted claimed upgrade to cross-build without acceptedCheckpoint")
		}
		if f.read().Output["targetPodUid"] != f.podA.UID {
			t.Fatal("mutated targetPodUid when upgrade lacked config checkpoint")
		}
	})
}
