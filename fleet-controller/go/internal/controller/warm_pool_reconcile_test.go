package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type stubControllerWarmDriver struct{}

func (stubControllerWarmDriver) Name() string { return sleepdriver.WarmPoolGCSDriverName }
func (stubControllerWarmDriver) Freeze(context.Context, sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
	return sleepdriver.SnapshotRef{Driver: sleepdriver.WarmPoolGCSDriverName}, nil
}
func (stubControllerWarmDriver) Restore(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
	return sleepdriver.WakeResult{CacheTier: "warm"}, nil
}
func (stubControllerWarmDriver) DeleteSnapshot(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) error {
	return nil
}

type captureHelmRunner struct {
	upserts []helm.UpsertInstanceOpts
}

func (r *captureHelmRunner) ReadDeployedInstances(context.Context, string) (map[string]helm.HelmInstance, error) {
	return map[string]helm.HelmInstance{}, nil
}
func (r *captureHelmRunner) ReadDeployedInstance(context.Context, string, string) (*helm.HelmInstance, error) {
	return nil, nil
}
func (r *captureHelmRunner) UpsertInstance(_ context.Context, opts helm.UpsertInstanceOpts) error {
	r.upserts = append(r.upserts, opts)
	return nil
}
func (r *captureHelmRunner) RemoveInstance(context.Context, string, string) error { return nil }
func (r *captureHelmRunner) ListPendingReleases(context.Context, string) ([]string, error) {
	return nil, nil
}
func (r *captureHelmRunner) RecoverRelease(context.Context, string, string) (string, error) {
	return "", nil
}
func (r *captureHelmRunner) ReadSharedInstallation(context.Context, string, string, bool) (*helm.SharedInstallationObservation, error) {
	return nil, nil
}
func (r *captureHelmRunner) MatchesDeployedManifest(context.Context, helm.UpsertInstanceOpts, int) (bool, error) {
	return true, nil
}

func TestReconcilePodSetsWarmPoolManagedForIsolatedTierS(t *testing.T) {
	runner := &captureHelmRunner{}
	var recordedOpts helm.UpsertInstanceOpts
	var recordedLive bool

	d := &deploymentReconciler{
		sleepDriver:      stubControllerWarmDriver{},
		runner:           runner,
		namespace:        "octogee",
		gatewayNamespace: "octogee-gateways",
		chart:            "/charts/octogee-gateway",
		chartFP:          "fp-1",
		env:              map[string]string{},
		now:              func() time.Time { return time.UnixMilli(1798220000000) },
		beforeWrite:      func(context.Context, platformstate.GatewayRoot) error { return nil },
		record: func(_ context.Context, _ platformstate.GatewayRoot, opts helm.UpsertInstanceOpts, live bool) error {
			recordedOpts = opts
			recordedLive = live
			return nil
		},
	}

	tierS := "s"
	defaultSA := "octogee-gw-alice"
	deploymentRoot := platformstate.GatewayRoot{
		GatewayID:          "gw-deploy-alice",
		Revision:           "r1",
		DesiredRelease:     1,
		LatestRelease:      1,
		DesiredStatus:      "running",
		GatewayClass:       "isolated",
		ImageProfile:       "isolated",
		SizingTier:         &tierS,
		ServiceAccountName: &defaultSA,
	}
	if d.isWarmPoolManaged(deploymentRoot, nil) {
		t.Fatal("pre-existing Deployment-backed tier s gateway must stay WarmPoolManaged=false until it enters warm-pool lifecycle")
	}
	if d.isWarmPoolManaged(deploymentRoot, &platformstate.GatewaySleepState{SleepDriver: platformstate.SleepDriverGKEPodSnapshot}) {
		t.Fatal("tier s gateway previously managed by another sleep driver must stay WarmPoolManaged=false")
	}
	if !d.isWarmPoolManaged(deploymentRoot, &platformstate.GatewaySleepState{SleepDriver: platformstate.SleepDriverWarmPoolGCS}) {
		t.Fatal("tier s gateway with warm-pool-gcs sleep state must be WarmPoolManaged=true")
	}

	slotSA := "octogee-slot-slot01"
	root := platformstate.GatewayRoot{
		GatewayID:          "gw-warm-alice",
		Revision:           "r1",
		DesiredRelease:     1,
		LatestRelease:      1,
		DesiredStatus:      "running",
		GatewayClass:       "isolated",
		ImageProfile:       "isolated",
		SizingTier:         &tierS,
		ServiceAccountName: &slotSA,
	}
	const validTag = "abcdef1234"
	payload := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        validTag,
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        validTag,
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        validTag,
		},
	}
	rel := &platformstate.GatewayRelease{
		GatewayID:   "gw-warm-alice",
		Release:     1,
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}

	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err != nil {
		t.Fatalf("reconcilePod(upsert): %v", err)
	}
	if len(runner.upserts) != 1 || !runner.upserts[0].WarmPoolManaged {
		t.Fatalf("expected WarmPoolManaged=true on UpsertInstance, got %+v", runner.upserts)
	}
	if !recordedOpts.WarmPoolManaged || recordedLive {
		t.Fatalf("unexpected record call: warmPoolManaged=%v live=%v", recordedOpts.WarmPoolManaged, recordedLive)
	}

	// Once Helm has applied Services/NetworkPolicy and the bare claimed warm pod is Ready,
	// reconcilePod marks the gateway live without requiring a Deployment.
	replicas := 1
	current := &helm.HelmInstance{
		Enabled:                     true,
		GatewayID:                   "gw-warm-alice",
		Namespace:                   "octogee-gateways",
		Image:                       helm.ImageSpec{Repository: "us-docker.pkg.dev/proj/repo/octogee-gateway", Tag: validTag},
		GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: "us-docker.pkg.dev/proj/repo/gateway-edge", ImageTag: validTag},
		Replicas:                    &replicas,
		ChartFingerprint:            "fp-1",
		DeploymentIntentFingerprint: runner.upserts[0].DeploymentIntentFingerprint,
		WarmPoolManaged:             true,
	}
	if err := d.reconcilePod(context.Background(), root, rel, current, nil, true); err != nil {
		t.Fatalf("reconcilePod(mark-live): %v", err)
	}
	if !recordedLive {
		t.Fatal("expected warmPoolManaged root with ready claimed pod to be marked live")
	}

	// Non-"s" isolated tier must NOT be warmPoolManaged even with warm SA label.
	tierM := "m"
	root.SizingTier = &tierM
	if d.isWarmPoolManaged(root, nil) {
		t.Fatal("tier m isolated gateway must not be warmPoolManaged")
	}
}

func TestObserveWriterTracksClaimedWarmPodAndSkipsDuringSleep(t *testing.T) {
	a := &platformstate.IsolatedGatewayAllocation{
		Kind:         "disposable-builder",
		Generation:   3,
		LeaseID:      "lease",
		ClaimedByUID: "owner",
	}
	w := map[string]any{"podName": "octogee-warm-slot07", "podUid": "pod-uid-7"}
	root := platformstate.GatewayRoot{
		GatewayID:       "gw",
		Revision:        "r1",
		CreatedAt:       1000,
		GatewayClass:    "isolated",
		DesiredStatus:   "running",
		OwnerUID:        new("owner"),
		Allocation:      a,
		EphemeralWriter: w,
	}

	// Running claimed warm pod skips API check when node is already bound.
	w["node"] = map[string]any{"providerId": writerProviderID, "instanceId": "123"}
	pods := []kube.K8sObject{{
		Metadata: kube.ObjectMeta{UID: "pod-uid-7", Name: "octogee-warm-slot07"},
		Status:   map[string]any{"phase": "Running"},
	}}
	called := false
	obs := &warmWriterStub{onObserve: func() { called = true }}
	changed, err := observeWriter(context.Background(), root, pods, 5000, "writer-fixture", obs, nil, nil)
	if err != nil || changed || called {
		t.Fatalf("expected running warm pod to skip API observe: changed=%v err=%v called=%v", changed, err, called)
	}

	// Sleeping warm pod must never be marked excluded when deleted during Freeze.
	changed, err = observeWriter(context.Background(), root, nil, 5000, "writer-fixture", obs, nil, nil, platformstate.SleepStateSleeping)
	if err != nil || changed || called {
		t.Fatalf("expected sleeping warm pod to skip observeWriter: changed=%v err=%v called=%v", changed, err, called)
	}

	// Terminal claimed warm pod (Spot preemption) gets marked excluded even when EphemeralHomeGiB is nil.
	delete(w, "node")
	obs.result = kube.WriterObservation{Terminal: true}
	var patched map[string]any
	roots := &warmWriterRootStub{onPatch: func(p map[string]any) { patched = p }}
	changed, err = observeWriter(context.Background(), root, nil, 5000, "writer-fixture", obs, nil, roots, platformstate.SleepStateAwake)
	if err != nil || !changed || !called {
		t.Fatalf("expected terminal warm pod to be excluded: changed=%v err=%v called=%v", changed, err, called)
	}
	nextW, _ := patched["ephemeralWriter"].(map[string]any)
	if nextW["exclusion"] == nil {
		t.Fatalf("expected exclusion recorded on terminal warm pod: %+v", patched)
	}
}

type warmWriterStub struct {
	onObserve func()
	result    kube.WriterObservation
}

func (s *warmWriterStub) ObserveWriter(_ context.Context, _, _, _ string, _, _ int64, _ bool) (kube.WriterObservation, error) {
	if s.onObserve != nil {
		s.onObserve()
	}
	return s.result, nil
}

type warmWriterRootStub struct {
	onPatch func(map[string]any)
}

func (s *warmWriterRootStub) PatchRoot(_ context.Context, _ string, patch map[string]any, _ *platformstate.GatewayRootFence) error {
	if s.onPatch != nil {
		s.onPatch(patch)
	}
	return nil
}

func TestResolveCurrentWarmPoolImages(t *testing.T) {
	artifact := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        "sha-shared",
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        "sha-iso-123",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "sha-edge-123",
		},
	}
	gw, edge, err := resolveCurrentWarmPoolImages(context.Background(), nil, artifact)
	if err != nil {
		t.Fatalf("resolveCurrentWarmPoolImages: %v", err)
	}
	if gw != "us-docker.pkg.dev/proj/repo/octogee-gateway:sha-iso-123" || edge != "us-docker.pkg.dev/proj/repo/gateway-edge:sha-edge-123" {
		t.Fatalf("unexpected resolved images: gw=%q edge=%q", gw, edge)
	}

	digestArtifact := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        "sha256:1111",
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        "sha256:2222",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "sha256:3333",
		},
	}
	gwDigest, edgeDigest, err := resolveCurrentWarmPoolImages(context.Background(), nil, digestArtifact)
	if err != nil {
		t.Fatalf("resolveCurrentWarmPoolImages(digest): %v", err)
	}
	if gwDigest != "us-docker.pkg.dev/proj/repo/octogee-gateway@sha256:2222" || edgeDigest != "us-docker.pkg.dev/proj/repo/gateway-edge@sha256:3333" {
		t.Fatalf("unexpected digest resolved images: gw=%q edge=%q", gwDigest, edgeDigest)
	}
}

type blockingWarmTransport struct {
	mu           sync.Mutex
	deletedPaths []string
}

func (b *blockingWarmTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.Method == http.MethodDelete {
		b.deletedPaths = append(b.deletedPaths, req.Path)
		return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{}`)}, nil
	}
	return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"items":[]}`)}, nil
}

func TestReconcilePauseDeletesClaimedWarmPod(t *testing.T) {
	tr := &blockingWarmTransport{}
	d := &deploymentReconciler{
		sleepDriver:      stubControllerWarmDriver{},
		k8s:              kube.NewClient("octogee-gateways", tr),
		namespace:        "octogee",
		gatewayNamespace: "octogee-gateways",
	}
	pods := []kube.K8sObject{
		{
			Metadata: kube.ObjectMeta{
				Name: "octogee-warm-slot05",
				UID:  "uid-5",
				Labels: map[string]string{
					"gateway-id":                      "gw-alice",
					sleepdriver.WarmPoolStateLabelKey: "claimed",
				},
			},
		},
	}
	if err := d.deletePausedWarmPods(context.Background(), "octogee-gateways", "gw-alice", pods); err != nil {
		t.Fatalf("deletePausedWarmPods: %v", err)
	}
	if len(tr.deletedPaths) != 1 || tr.deletedPaths[0] != "/api/v1/namespaces/octogee-gateways/pods/octogee-warm-slot05" {
		t.Fatalf("expected claimed bare warm pod deleted, got %v", tr.deletedPaths)
	}
}

func TestReconcileTickCancelsWithoutSemaphoreDeadlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	roots := []platformstate.GatewayRoot{{GatewayID: "g1"}, {GatewayID: "g2"}, {GatewayID: "g3"}}

	done := make(chan error, 1)
	go func() {
		var once sync.Once
		done <- forEachRootBounded(ctx, roots, 1, func(_ platformstate.GatewayRoot) {
			once.Do(func() { close(entered) })
			<-release
		})
	}()

	<-entered
	cancel()
	// Give the loop goroutine a moment to block inside select on ctx.Done() before releasing the sole worker.
	time.Sleep(15 * time.Millisecond)
	close(release)

	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forEachRootBounded deadlocked on cancellation")
	}
}

func TestPostgresBindWarmPodSlotInStoreWithTurnCapabilityKey(t *testing.T) {
	store, cleanup := openWakeTestStore(t)
	defer cleanup()

	ctx := t.Context()
	gwID := "alice-s-prebind1"
	if err := store.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId":           gwID,
		"gatewayClass":        "isolated",
		"imageProfile":        "isolated",
		"desiredStatus":       "running",
		"latestRelease":       1,
		"desiredRelease":      1,
		"configSchemaVersion": 1,
		"sizingTier":          "s",
		"createdAt":           1000,
		"createdBy":           "test",
		"updatedAt":           1000,
		"updatedBy":           "test",
	}); err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}

	info := sleepdriver.WarmPodBindInfo{
		GatewayID:         gwID,
		SlotID:            "slot123456",
		ServiceAccountUID: "sa-1", TurnSecretUID: "secret-1", Release: 1,
		ServiceAccountName:         sleepdriver.WarmSlotSAPrefix + "slot123456",
		PodName:                    sleepdriver.WarmSlotPodPrefix + "slot123456",
		PodUID:                     "pod-uid-prebind",
		TurnCapabilityKeyID:        "turn-kid-1",
		TurnCapabilityPublicKeyPEM: "-----BEGIN PUBLIC KEY-----\nTEST\n-----END PUBLIC KEY-----\n",
	}
	nowFn := func() time.Time { return time.UnixMilli(2000) }
	if err := bindWarmPodSlotInStore(ctx, store, nowFn, info); err != nil {
		t.Fatalf("bindWarmPodSlotInStore: %v", err)
	}

	root, err := store.Gateways.GetRoot(ctx, gwID)
	if err != nil {
		t.Fatalf("GetRoot: %v", err)
	}
	if value(root.ServiceAccountName) != info.ServiceAccountName {
		t.Fatalf("serviceAccountName=%q want %q", value(root.ServiceAccountName), info.ServiceAccountName)
	}
	if root.EphemeralWriter == nil || root.EphemeralWriter["podName"] != info.PodName || root.EphemeralWriter["podUid"] != info.PodUID {
		t.Fatalf("unexpected ephemeralWriter: %+v", root.EphemeralWriter)
	}
	keyRec, err := store.Gateways.GetTurnCapabilityKey(ctx, gwID)
	if err != nil {
		t.Fatalf("GetTurnCapabilityKey: %v", err)
	}
	if keyRec == nil || keyRec.KID != info.TurnCapabilityKeyID || keyRec.PublicKeyPEM != info.TurnCapabilityPublicKeyPEM {
		t.Fatalf("unexpected turn capability key: %+v", keyRec)
	}
	rt, err := store.FleetRegistry.Get(ctx, gwID)
	if err != nil {
		t.Fatalf("FleetRegistry.Get: %v", err)
	}
	if rt == nil || value(rt.Runtime) != "cluster" {
		t.Fatalf("expected fleet_registry runtime=cluster after pre-bind, got %+v", rt)
	}

	// Exercise the same registration callback used by the controller, with
	// real Postgres bindings and a simulated Helm / Kubernetes transport.
	runner := helm.NewSubprocessRunner(helm.RunnerDeps{
		AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient("test", &vmChartTransport{})},
		RegisterTurnPublicKey: func(ctx context.Context, id, rev, pub, kid string) error {
			return registerTurnCapabilityKey(ctx, store, nowFn, id, rev, pub, kid)
		},
		RunHelm: func(_ context.Context, args []string, _ int) (helm.SubprocessResult, error) {
			if args[0] == "status" {
				return helm.SubprocessResult{Code: 1, Stderr: "release: not found"}, nil
			}
			return helm.SubprocessResult{}, nil
		},
	})
	checkReconcile := func() {
		t.Helper()
		bound, err := store.Gateways.GetRoot(ctx, gwID)
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.UpsertInstance(ctx, helm.UpsertInstanceOpts{
			Namespace: "test", GatewayID: gwID, GatewayRootRevision: bound.Revision,
			ImageRepository: "ghcr.io/octogee-ai/gateway", ImageTag: "sha-abc", ChartPath: "/charts/gw",
			GatewayClass: "isolated", SizingTier: "s", WarmPoolManaged: true, ServiceAccountName: value(bound.ServiceAccountName),
		}); err != nil {
			t.Fatal(err)
		}
		bound, err = store.Gateways.GetRoot(ctx, gwID)
		if err != nil || bound == nil {
			t.Fatalf("bound root after Helm: %v", err)
		}
		key, err := store.Gateways.GetTurnCapabilityKey(ctx, gwID)
		if err != nil || key == nil || key.KID != info.TurnCapabilityKeyID || key.PublicKeyPEM != info.TurnCapabilityPublicKeyPEM || value(bound.ServiceAccountName) != info.ServiceAccountName || bound.EphemeralWriter["warmServiceAccountUid"] != info.ServiceAccountUID || bound.EphemeralWriter["warmTurnSecretUid"] != info.TurnSecretUID || bound.EphemeralWriter["podName"] != info.PodName || bound.EphemeralWriter["podUid"] != info.PodUID {
			t.Fatalf("slot %s after Helm: key=%+v writer=%v err=%v", info.SlotID, key, bound.EphemeralWriter, err)
		}
	}
	checkReconcile()
	// Leave the first slot and all its credentials bound when its wake
	// expires. The next claim must replace the entire writer identity.
	retryEpoch := reapUnreadyBinding(t, store, info)
	info.ServiceAccountUID = "sa-2"
	info.TurnSecretUID = "secret-2"
	info.SlotID = "slot789012"
	info.ServiceAccountName = sleepdriver.WarmSlotSAPrefix + info.SlotID
	info.PodName = sleepdriver.WarmSlotPodPrefix + info.SlotID
	info.PodUID = "pod-uid-replacement"
	info.TurnCapabilityKeyID = "turn-kid-2"
	info.TurnCapabilityPublicKeyPEM = "-----BEGIN PUBLIC KEY-----\nREPLACEMENT\n-----END PUBLIC KEY-----\n"
	if err := bindWarmPodSlotInStore(ctx, store, nowFn, info); err != nil {
		t.Fatal(err)
	}
	if err := unbindWarmPodSlotInStore(ctx, store, gwID, "slot123456", info.PodUID); err == nil {
		t.Fatal("retired slot unbound replacement")
	}
	if err := unbindWarmPodSlotInStore(ctx, store, gwID, info.SlotID, "previous-uid"); err == nil {
		t.Fatal("stale UID unbound same-name replacement")
	}
	if err := store.SleepState.CommitAwake(ctx, gwID, retryEpoch, "http://10.0.0.9:3001", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	checkReconcile()
}

type unreadySlotDriver struct{ stubControllerWarmDriver }

func (unreadySlotDriver) HasWarmHome(context.Context, string, string) (bool, error) { return true, nil }

func reapUnreadyBinding(t *testing.T, store *platformstate.Store, info sleepdriver.WarmPodBindInfo) int64 {
	t.Helper()
	ctx, id := t.Context(), info.GatewayID
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sleep := store.SleepState
	_, err := sleep.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "", 100)
	check(err)
	epoch, err := sleep.BeginSleepPrep(ctx, id, "leader", 200, 300)
	check(err)
	ref := "gs://homes/homes/" + id + "/sleep-e1.tar.zst"
	check(sleep.CommitSleeping(ctx, id, epoch, ref, "", 1, nil, nil, 210))
	_, err = sleep.BeginWake(ctx, id, platformstate.WarmRestoring, 400, 500)
	check(err)
	deleted := false
	version := "17"
	tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/pods"):
			items := []any{}
			if !deleted {
				labels := map[string]string{"app": "octogee-gateway", "gateway-id": id, "gateway-instance": id, "octogee.ai/pool-state": "claimed", "octogee.ai/warm-pool": "s", "octogee.ai/warm-slot": info.SlotID}
				items = append(items, map[string]any{"metadata": map[string]any{"name": info.PodName, "uid": info.PodUID, "resourceVersion": version, "labels": labels}, "status": map[string]any{"phase": "Running", "podIP": "10.0.0.4"}})
			}
			check(json.NewEncoder(rec).Encode(map[string]any{"items": items}))
		case req.Method == "DELETE" && strings.HasSuffix(req.URL.Path, "/pods/"+info.PodName):
			var opts struct{ Preconditions map[string]string }
			if json.NewDecoder(req.Body).Decode(&opts) != nil || opts.Preconditions["uid"] != info.PodUID || opts.Preconditions["resourceVersion"] != version {
				t.Fatalf("unfenced discard: %v", opts)
			}
			if version == "17" {
				version = "19"
				rec.WriteHeader(409)
				break
			}
			deleted = true
			rec.WriteHeader(200)
		default:
			rec.WriteHeader(404)
		}
		return rec.Result(), nil
	}), nil)
	check(err)
	now := time.Now().UnixMilli()
	r := loops.NewSleepReaper(loops.SleepReaperDeps{Store: &loops.PlatformSleepReaperStore{Store: store}, Driver: unreadySlotDriver{}, KubeClient: kube.NewClient("test", tr), Namespace: "test", Now: func() time.Time { return time.UnixMilli(now) }})
	for tick := range 3 {
		_, err := r.RunExpiredTransitionReaperTick(ctx)
		check(err)
		if tick == 0 && (deleted || version != "19") {
			t.Fatal("did not preserve changed pod on conflict")
		}
		now += 240_000
	}
	row, err := sleep.Get(ctx, id)
	check(err)
	if !deleted || row.SleepState != platformstate.SleepStateSleeping || value(row.SnapshotRef) != ref {
		t.Fatalf("unready slot not reaped: deleted=%t row=%+v", deleted, row)
	}
	retry, err := sleep.BeginWake(ctx, id, "next", now, now+1000)
	check(err)
	return retry
}

func TestPostgresResolveCurrentWarmPoolImagesPrefersNewestLiveSharedRelease(t *testing.T) {
	store, cleanup := openWakeTestStore(t)
	defer cleanup()

	ctx := t.Context()
	createShared := func(gwID string, createdAt int64, isoTag, edgeTag string) {
		t.Helper()
		if err := store.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId":           gwID,
			"gatewayClass":        "shared",
			"imageProfile":        "standard",
			"desiredStatus":       "running",
			"latestRelease":       0,
			"desiredRelease":      0,
			"configSchemaVersion": 1,
			"createdAt":           createdAt,
			"createdBy":           "test",
			"updatedAt":           createdAt,
			"updatedBy":           "test",
		}); err != nil {
			t.Fatalf("CreateRoot(%s): %v", gwID, err)
		}
		if _, err := store.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
			GatewayID:             gwID,
			ExpectedLatestRelease: 0,
			CreatedAt:             createdAt,
			CreatedBy:             "test",
			Payload: map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        isoTag,
				"profileImages": map[string]any{
					"isolated": map[string]any{
						"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway-builder",
						"imageTag":        isoTag,
					},
				},
				"gatewayEdgeImage": map[string]any{
					"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
					"imageTag":        edgeTag,
				},
			},
			PayloadHash: "hash-" + gwID,
			Activate:    true,
			UpdatedBy:   "test",
		}); err != nil {
			t.Fatalf("AppendRelease(%s): %v", gwID, err)
		}
		root, err := store.Gateways.GetRoot(ctx, gwID)
		if err != nil {
			t.Fatalf("GetRoot(%s): %v", gwID, err)
		}
		if err := store.Gateways.PatchRoot(ctx, gwID, map[string]any{"liveRelease": 1}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
			t.Fatalf("PatchRoot(%s): %v", gwID, err)
		}
	}

	createShared("shared-old", 1000, "sha-old", "edge-old")
	createShared("shared-new", 2000, "sha-new", "edge-new")

	staleArtifact := map[string]any{
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway-builder",
				"imageTag":        "sha-stale-env",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "edge-stale-env",
		},
	}

	gw, edge, err := resolveCurrentWarmPoolImages(ctx, store, staleArtifact)
	if err != nil {
		t.Fatalf("resolveCurrentWarmPoolImages: %v", err)
	}
	if gw != "us-docker.pkg.dev/proj/repo/octogee-gateway-builder:sha-new" || edge != "us-docker.pkg.dev/proj/repo/gateway-edge:edge-new" {
		t.Fatalf("expected newest live shared release images, got gw=%q edge=%q", gw, edge)
	}
}
