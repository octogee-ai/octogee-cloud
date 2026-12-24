package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type nsRoutingTransport struct {
	mu      sync.Mutex
	handler func(req kube.HTTPRequest) (*kube.HTTPResponse, error)
	paths   []string
}

func (t *nsRoutingTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	t.mu.Lock()
	t.paths = append(t.paths, req.Method+" "+req.Path)
	t.mu.Unlock()
	return t.handler(req)
}

type recordingRemoveRunner struct {
	helm.LoggingRunner
	mu         sync.Mutex
	removedNSs []string
}

func (r *recordingRemoveRunner) RemoveInstance(_ context.Context, ns, _ string) error {
	r.mu.Lock()
	r.removedNSs = append(r.removedNSs, ns)
	r.mu.Unlock()
	return nil
}

func TestMigrationWorkerUsesControlPlaneNamespace(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if req.Path == "/api/v1/namespaces/ctrl-ns/pods/glm-controller-0" {
				body, _ := json.Marshal(map[string]any{
					"metadata": map[string]any{"name": "glm-controller-0", "uid": "ctrl-uid-1"},
					"status": map[string]any{
						"phase": "Running",
						"containerStatuses": []map[string]any{
							{"name": "glm-controller", "restartCount": 2, "state": map[string]any{"running": map[string]any{}}},
						},
					},
				})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: body}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
		surge:            &surge.SurgeRuntimeClient{PrivateKey: "fixture-key"},
		env:              map[string]string{"POD_NAME": "glm-controller-0", "POD_UID": "ctrl-uid-1"},
		now:              time.Now,
	}

	w, err := d.migrationWorker(t.Context())
	if err != nil {
		t.Fatalf("migrationWorker failed when controller pod lives in control-plane namespace: %v", err)
	}
	if w.RestartCount != 2 {
		t.Fatalf("expected restart count 2, got %d", w.RestartCount)
	}
	if !slices.Contains(tr.paths, "GET /api/v1/namespaces/ctrl-ns/pods/glm-controller-0") {
		t.Fatalf("expected GET in ctrl-ns, got %v", tr.paths)
	}
}

func TestPriorControllerGoneUsesControlPlaneNamespace(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if req.Path == "/api/v1/namespaces/ctrl-ns/pods/glm-controller-old" {
				body, _ := json.Marshal(map[string]any{
					"metadata": map[string]any{"name": "glm-controller-old", "uid": "old-uid-1"},
					"status": map[string]any{
						"phase": "Running",
						"containerStatuses": []map[string]any{
							{"name": "glm-controller", "restartCount": 0, "state": map[string]any{"running": map[string]any{}}},
						},
					},
				})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: body}, nil
			}
			// Returning 404 in ctrl-ns-gateways would falsely report the live controller as gone.
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	restarts := 0
	task := platformstate.MigrationTransferTask{
		LeasePod:          &platformstate.MigrationTransferLeasePod{Name: "glm-controller-old", UID: "old-uid-1"},
		LeaseRestartCount: &restarts,
	}

	gone, err := d.priorControllerGone(t.Context(), task)
	if err != nil {
		t.Fatalf("priorControllerGone returned error: %v", err)
	}
	if gone {
		t.Fatal("expected live controller pod in control-plane namespace to report gone=false")
	}
	if !slices.Contains(tr.paths, "GET /api/v1/namespaces/ctrl-ns/pods/glm-controller-old") {
		t.Fatalf("expected GET in ctrl-ns, got %v", tr.paths)
	}
}

func TestStoreErasureNoPodsChecksBothGatewayAndLegacyControlPlaneNamespaces(t *testing.T) {
	legacyPodPresent := true
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if req.Path == "/api/v1/namespaces/ctrl-ns/pods" && legacyPodPresent {
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"10"},"items":[{"metadata":{"name":"octogee-gateway-gw1-0","namespace":"ctrl-ns","uid":"pod-legacy","labels":{"app":"octogee-gateway","gateway-id":"gw1"}}}]}`),
				}, nil
			}
			return &kube.HTTPResponse{
				Status: http.StatusOK,
				Body:   []byte(`{"metadata":{"resourceVersion":"10"},"items":[]}`),
			}, nil
		},
	}

	d := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	erasure := &storeErasure{d: d}

	if err := erasure.noPods(t.Context(), "gw1"); err == nil {
		t.Fatal("expected store erasure guard to refuse when legacy pod still exists in control-plane namespace")
	}

	legacyPodPresent = false
	if err := erasure.noPods(t.Context(), "gw1"); err != nil {
		t.Fatalf("expected store erasure guard to pass once both namespaces have no pods, got %v", err)
	}
}

func TestRetireLegacyGatewayCleansBothIsolatedAndControlPlaneNamespaces(t *testing.T) {
	deletedPaths := []string{}
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if strings.HasSuffix(req.Path, "/pods") {
				if req.Path == "/api/v1/namespaces/ctrl-ns/pods" {
					return &kube.HTTPResponse{
						Status: http.StatusOK,
						Body:   []byte(`{"metadata":{"resourceVersion":"11"},"items":[{"metadata":{"name":"octogee-gateway-legacy-gw-0","namespace":"ctrl-ns","uid":"legacy-pod-uid","labels":{"app":"octogee-gateway","gateway-id":"legacy-gw"}},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`),
					}, nil
				}
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"11"},"items":[]}`),
				}, nil
			}
			if req.Method == http.MethodGet {
				if strings.HasPrefix(req.Path, "/api/v1/namespaces/ctrl-ns/") {
					return &kube.HTTPResponse{
						Status: http.StatusOK,
						Body:   []byte(`{"metadata":{"uid":"legacy-res-uid","resourceVersion":"12"}}`),
					}, nil
				}
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
			if req.Method == http.MethodDelete {
				deletedPaths = append(deletedPaths, req.Path)
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{}`)}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
		},
	}

	runner := &recordingRemoveRunner{}
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
		runner:           runner,
	}

	obs, err := d.observeRetirementPods(t.Context(), "legacy-gw")
	if err != nil {
		t.Fatalf("observeRetirementPods failed: %v", err)
	}
	if obs.TotalPods != 1 || len(obs.Pods) != 1 || obs.Pods[0].Name != "octogee-gateway-legacy-gw-0" {
		t.Fatalf("expected legacy pod in ctrl-ns to be observed, got %+v", obs)
	}

	if err := d.removeRetiredInstances(t.Context(), "legacy-gw"); err != nil {
		t.Fatalf("removeRetiredInstances failed: %v", err)
	}
	if !slices.Equal(runner.removedNSs, []string{"ctrl-ns-gateways", "ctrl-ns"}) {
		t.Fatalf("expected RemoveInstance in both namespaces, got %v", runner.removedNSs)
	}

	resources := [][2]string{
		{"Secret", kube.DefaultGatewayAuthSecretName("legacy-gw")},
		{"PersistentVolumeClaim", "octogee-gateway-legacy-gw-data"},
	}
	stage := "resources"
	if err := d.deleteRetiredResources(t.Context(), "legacy-gw", false, resources, nil, &stage); err != nil {
		t.Fatalf("deleteRetiredResources failed: %v", err)
	}
	if !slices.Contains(deletedPaths, "/api/v1/namespaces/ctrl-ns/secrets/"+kube.DefaultGatewayAuthSecretName("legacy-gw")) {
		t.Fatalf("expected legacy Secret in ctrl-ns to be deleted, got %v", deletedPaths)
	}
	if !slices.Contains(deletedPaths, "/api/v1/namespaces/ctrl-ns/persistentvolumeclaims/octogee-gateway-legacy-gw-data") {
		t.Fatalf("expected legacy PVC in ctrl-ns to be deleted, got %v", deletedPaths)
	}
}

func TestCollectLiveGatewayPodHoldersIncludesLegacyNamespaceAndFailsClosed(t *testing.T) {
	failLegacy := false
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{},"items":[{"metadata":{"name":"octogee-gateway-gw-new-abc"}}]}`),
				}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				if failLegacy {
					return nil, errors.New("apiserver unavailable")
				}
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{},"items":[{"metadata":{"name":"octogee-gateway-gw-legacy-xyz"}}]}`),
				}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
			}
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	ids := map[string]bool{"gw-new": true, "gw-legacy": true}
	live := map[string]bool{}
	if err := d.collectLiveGatewayPodHolders(t.Context(), ids, live); err != nil {
		t.Fatalf("collectLiveGatewayPodHolders failed: %v", err)
	}
	if !live[hosts.GatewayKeyOwnerID("gw-new", "octogee-gateway-gw-new-abc")] {
		t.Fatalf("missing isolated-namespace holder in %v", live)
	}
	if !live[hosts.GatewayKeyOwnerID("gw-legacy", "octogee-gateway-gw-legacy-xyz")] {
		t.Fatalf("missing legacy control-plane holder in %v", live)
	}

	failLegacy = true
	if err := d.collectLiveGatewayPodHolders(t.Context(), ids, map[string]bool{}); err == nil {
		t.Fatal("expected error when legacy namespace pod listing fails")
	}
}

func TestObserveRetirementPodsSingleAndEmptyNamespace(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if req.Path == "/api/v1/namespaces/target-ns/pods" {
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"1"},"items":[]}`),
				}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"wrong ns"}`)}, nil
		},
	}

	// Single namespace must target namespaces[0] explicitly, not k8sClient.Namespace.
	single := deploymentReconciler{
		namespace: "target-ns",
		k8s:       kube.NewClient("different-client-ns", tr),
	}
	obs, err := single.observeRetirementPods(t.Context(), "gw-1")
	if err != nil || obs.Status != kube.PodStatusMissing {
		t.Fatalf("expected clean observation in target-ns, got obs=%+v err=%v", obs, err)
	}
	if !slices.Contains(tr.paths, "GET /api/v1/namespaces/target-ns/pods") {
		t.Fatalf("expected GET in target-ns, got %v", tr.paths)
	}

	// Empty namespaces with no client namespace must return an error.
	empty := deploymentReconciler{k8s: &kube.Client{}}
	if _, err := empty.observeRetirementPods(t.Context(), "gw-1"); err == nil {
		t.Fatal("expected error when no gateway namespaces are configured")
	}
}

func TestCleanupRetiredResourcesAndSAStillRunsTeardownGSAAndJoinsErrors(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			return nil, errors.New("resource delete failed")
		},
	}
	gsaCalled := false
	gsaClient := &http.Client{
		Transport: registryTransport(func(r *http.Request) (*http.Response, error) {
			gsaCalled = true
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		}),
	}
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
		env: map[string]string{
			"GOOGLE_CLOUD_PROJECT":          "proj",
			"GCP_PROJECT_ID":                "proj",
			"GKE_WORKLOAD_IDENTITY_PROJECT": "proj",
		},
		registry: &registryAuthority{
			tokens: compute.StaticTokenProvider{Token: "tok"},
			client: gsaClient,
		},
	}
	stage := "resources"
	err := d.cleanupRetiredResourcesAndSA(
		t.Context(),
		"gw-fail",
		false,
		[][2]string{{"Secret", "gateway-auth-token-gw-fail"}},
		false,
		func() error { return nil },
		&stage,
	)
	if !gsaCalled {
		t.Fatal("expected teardownGSA to run even when resource deletion failed")
	}
	if err == nil || !strings.Contains(err.Error(), "resource delete failed") || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected joined resource + GSA errors, got %v", err)
	}
}

type multiNSInventoryRunner struct {
	helm.LoggingRunner
	mu          sync.Mutex
	byNamespace map[string]map[string]helm.HelmInstance
	failNS      string
	readNSs     []string
	writes      []helm.UpsertInstanceOpts
}

func (r *multiNSInventoryRunner) ReadDeployedInstances(_ context.Context, ns string) (map[string]helm.HelmInstance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readNSs = append(r.readNSs, ns)
	if r.failNS != "" && ns == r.failNS {
		return nil, errors.New("helm list failed in " + ns)
	}
	out := map[string]helm.HelmInstance{}
	for k, v := range r.byNamespace[ns] {
		out[k] = v
	}
	return out, nil
}

func (r *multiNSInventoryRunner) UpsertInstance(_ context.Context, opts helm.UpsertInstanceOpts) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, opts)
	return nil
}

func TestReconcileInventoriesAndTargetsLegacyControlPlaneRelease(t *testing.T) {
	tagV1 := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	tagV2 := "bbbbbbb-oc2026.12.14@sha256:" + strings.Repeat("2", 64)
	payloadV1 := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tagV1,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tagV1},
	}
	payloadV2 := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tagV2,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tagV2},
	}
	replicas := 1
	live := 1
	rootLegacy := platformstate.GatewayRoot{
		GatewayID:      "gw-legacy",
		GatewayClass:   "shared",
		ImageProfile:   "standard",
		DesiredStatus:  "running",
		DesiredRelease: 1,
		LatestRelease:  1,
		LiveRelease:    &live,
		Revision:       "rev-1",
	}
	relV1 := &platformstate.GatewayRelease{
		GatewayID:   rootLegacy.GatewayID,
		Release:     1,
		Payload:     payloadV1,
		PayloadHash: helm.CanonicalFingerprint(payloadV1),
	}

	var beforeWriteNSs []string
	runner := &multiNSInventoryRunner{
		byNamespace: map[string]map[string]helm.HelmInstance{
			"ctrl-ns-gateways": {},
			"ctrl-ns":          {},
		},
	}
	d := deploymentReconciler{
		runner:           runner,
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		chart:            "/test",
		chartFP:          "fp-1",
		record:           func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil },
	}
	d.beforeWrite = func(ctx context.Context, _ platformstate.GatewayRoot) error {
		beforeWriteNSs = append(beforeWriteNSs, d.effectiveGatewayNS(ctx))
		return nil
	}

	// Build a legacy HelmInstance matching what was deployed in ctrl-ns prior to enabling GATEWAY_NAMESPACE.
	legacyOpts, _, err := d.releaseOptionsInNamespace(t.Context(), rootLegacy, relV1, "ctrl-ns")
	if err != nil {
		t.Fatalf("releaseOptionsInNamespace failed: %v", err)
	}
	runner.byNamespace["ctrl-ns"]["gw-legacy"] = helm.HelmInstance{
		Enabled:                     true,
		GatewayID:                   "gw-legacy",
		Image:                       helm.ImageSpec{Repository: legacyOpts.ImageRepository, Tag: legacyOpts.ImageTag},
		GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: legacyOpts.GatewayEdgeImageRepository, ImageTag: legacyOpts.GatewayEdgeImageTag},
		Replicas:                    &replicas,
		ChartFingerprint:            "fp-1",
		DeploymentIntentFingerprint: legacyOpts.DeploymentIntentFingerprint,
	}

	current, err := d.readDeployedInstances(t.Context())
	if err != nil {
		t.Fatalf("readDeployedInstances failed: %v", err)
	}
	if !slices.Equal(runner.readNSs, []string{"ctrl-ns-gateways", "ctrl-ns"}) {
		t.Fatalf("expected inventory across both namespaces, got %v", runner.readNSs)
	}
	inst, ok := current["gw-legacy"]
	if !ok || inst.Namespace != "ctrl-ns" {
		t.Fatalf("expected legacy instance in ctrl-ns, got %+v (ok=%v)", inst, ok)
	}

	// 1. Steady legacy release must NOT spawn a duplicate workload in ctrl-ns-gateways.
	rt := &platformstate.FleetRegistryRecord{GatewayID: "gw-legacy", Lifecycle: "serving", Release: 1}
	if err := d.reconcilePod(t.Context(), rootLegacy, relV1, &inst, rt, true); err != nil {
		t.Fatalf("reconcilePod steady failed: %v", err)
	}
	if len(runner.writes) != 0 {
		t.Fatalf("expected zero upserts for converged legacy release, got %+v", runner.writes)
	}

	// 2. Upgrading the legacy release must target ctrl-ns in place (never ctrl-ns-gateways).
	rootUpgrade := rootLegacy
	rootUpgrade.DesiredRelease = 2
	rootUpgrade.LatestRelease = 2
	relV2 := &platformstate.GatewayRelease{
		GatewayID:   rootLegacy.GatewayID,
		Release:     2,
		Payload:     payloadV2,
		PayloadHash: helm.CanonicalFingerprint(payloadV2),
	}
	if err := d.reconcilePod(t.Context(), rootUpgrade, relV2, &inst, rt, false); err != nil {
		t.Fatalf("reconcilePod upgrade failed: %v", err)
	}
	if len(runner.writes) != 1 || runner.writes[0].Namespace != "ctrl-ns" {
		t.Fatalf("expected legacy upgrade to target ctrl-ns, got %+v", runner.writes)
	}
	if !slices.Equal(beforeWriteNSs, []string{"ctrl-ns"}) {
		t.Fatalf("expected beforeWrite effective namespace to be ctrl-ns, got %v", beforeWriteNSs)
	}

	// 3. Brand-new gateway (not present in either namespace) deploys into ctrl-ns-gateways.
	rootNew := platformstate.GatewayRoot{
		GatewayID:      "gw-new",
		GatewayClass:   "shared",
		ImageProfile:   "standard",
		DesiredStatus:  "running",
		DesiredRelease: 1,
		LatestRelease:  1,
		Revision:       "rev-new",
	}
	relNew := &platformstate.GatewayRelease{
		GatewayID:   "gw-new",
		Release:     1,
		Payload:     payloadV1,
		PayloadHash: helm.CanonicalFingerprint(payloadV1),
	}
	if err := d.reconcilePod(t.Context(), rootNew, relNew, nil, nil, false); err != nil {
		t.Fatalf("reconcilePod new gateway failed: %v", err)
	}
	if len(runner.writes) != 2 || runner.writes[1].Namespace != "ctrl-ns-gateways" {
		t.Fatalf("expected new gateway to target ctrl-ns-gateways, got %+v", runner.writes)
	}

	// 4. Inventory fails closed if listing the legacy namespace fails.
	runner.failNS = "ctrl-ns"
	if _, err := d.readDeployedInstances(t.Context()); err == nil {
		t.Fatal("expected readDeployedInstances to fail closed when ctrl-ns list fails")
	}
}

func TestPodsHoldNothingChecksLegacyControlPlaneNamespaceAndFailsClosed(t *testing.T) {
	legacyResp := &kube.HTTPResponse{
		Status: http.StatusOK,
		Body:   []byte(`{"metadata":{},"items":[{"metadata":{"name":"octogee-gateway-gw1-0","labels":{"gateway-id":"gw1"}},"status":{"phase":"Running"}}]}`),
	}
	var legacyErr error
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{},"items":[]}`)}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				if legacyErr != nil {
					return nil, legacyErr
				}
				return legacyResp, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
			}
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}

	// Live legacy pod in control-plane namespace must report false even when isolated namespace is empty.
	empty, err := d.podsHoldNothing(t.Context(), "gw1")
	if err != nil || empty {
		t.Fatalf("expected podsHoldNothing=false with live legacy pod, got empty=%v err=%v", empty, err)
	}

	// Truncated legacy pod list must fail closed.
	legacyResp = &kube.HTTPResponse{
		Status: http.StatusOK,
		Body:   []byte(`{"metadata":{"continue":"next-page"},"items":[]}`),
	}
	if empty, err := d.podsHoldNothing(t.Context(), "gw1"); err == nil || empty {
		t.Fatalf("expected incomplete legacy pod list to fail closed, got empty=%v err=%v", empty, err)
	}

	// API error on legacy namespace must fail closed.
	legacyErr = errors.New("apiserver unavailable")
	if empty, err := d.podsHoldNothing(t.Context(), "gw1"); err == nil || empty {
		t.Fatalf("expected legacy list error to fail closed, got empty=%v err=%v", empty, err)
	}

	// Empty lists in both namespaces succeed.
	legacyErr = nil
	legacyResp = &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{},"items":[]}`)}
	if empty, err := d.podsHoldNothing(t.Context(), "gw1"); err != nil || !empty {
		t.Fatalf("expected podsHoldNothing=true when both namespaces empty, got empty=%v err=%v", empty, err)
	}
}

func TestProvePriorDestinationPodGoneChecksLegacyControlPlaneNamespace(t *testing.T) {
	prior := surge.SurgePod{Name: "octogee-gateway-shared-b-old", UID: "old-pod-uid"}
	legacyStatus := http.StatusOK
	legacyBody := `{"metadata":{"name":"octogee-gateway-shared-b-old","uid":"old-pod-uid"},"status":{"phase":"Running"}}`
	var legacyErr error
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods/" + prior.Name:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			case "/api/v1/namespaces/ctrl-ns/pods/" + prior.Name:
				if legacyErr != nil {
					return nil, legacyErr
				}
				return &kube.HTTPResponse{Status: legacyStatus, Body: []byte(legacyBody)}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}

	// Prior pod live only in ctrl-ns must block replacement.
	if err := d.provePriorDestinationPodGone(t.Context(), prior); !errors.Is(err, errOldDestinationPodPresent) {
		t.Fatalf("expected errOldDestinationPodPresent for live legacy pod, got %v", err)
	}

	// API error on ctrl-ns must fail closed.
	legacyErr = errors.New("timeout reading ctrl-ns")
	if err := d.provePriorDestinationPodGone(t.Context(), prior); err == nil {
		t.Fatal("expected error when ctrl-ns pod lookup fails")
	}
	legacyErr = nil

	// Verified terminal prior pod in ctrl-ns is accepted.
	legacyBody = `{"metadata":{"name":"octogee-gateway-shared-b-old","uid":"old-pod-uid"},"status":{"phase":"Failed","containerStatuses":[{"name":"gateway","state":{"terminated":{"containerID":"containerd://gw","finishedAt":"2026-12-24T10:00:00Z"}}},{"name":"gateway-edge","state":{"terminated":{"containerID":"containerd://edge","finishedAt":"2026-12-24T10:00:01Z"}}}]}}`
	if err := d.provePriorDestinationPodGone(t.Context(), prior); err != nil {
		t.Fatalf("expected verified terminal legacy pod to pass, got %v", err)
	}

	// Absent in both namespaces is accepted.
	legacyStatus = http.StatusNotFound
	legacyBody = `{"message":"not found"}`
	if err := d.provePriorDestinationPodGone(t.Context(), prior); err != nil {
		t.Fatalf("expected absent prior pod in both namespaces to pass, got %v", err)
	}
}

func TestObserveRetirementPodsTracksWorstStatusAcrossNamespaces(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"21"},"items":[{"metadata":{"name":"octogee-gateway-gw-mix-new","namespace":"ctrl-ns-gateways","uid":"uid-ready","labels":{"app":"octogee-gateway","gateway-id":"gw-mix"}},"spec":{"containers":[{"name":"gateway"}]},"status":{"phase":"Running","containerStatuses":[{"name":"gateway","ready":true}]}}]}`),
				}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"22"},"items":[{"metadata":{"name":"octogee-gateway-gw-mix-old","namespace":"ctrl-ns","uid":"uid-not-ready","labels":{"app":"octogee-gateway","gateway-id":"gw-mix"}},"spec":{"containers":[{"name":"gateway"}]},"status":{"phase":"Running","containerStatuses":[{"name":"gateway","ready":false}]}}]}`),
				}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
			}
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}

	obs, err := d.observeRetirementPods(t.Context(), "gw-mix")
	if err != nil {
		t.Fatalf("observeRetirementPods failed: %v", err)
	}
	if obs.TotalPods != 2 || obs.ReadyPods != 1 {
		t.Fatalf("expected TotalPods=2 ReadyPods=1, got %+v", obs)
	}
	if obs.Status != kube.PodStatusNotReady {
		t.Fatalf("expected worst status PodStatusNotReady when ReadyPods < TotalPods, got %q", obs.Status)
	}
}

func TestCleanupRetiredResourcesAndSAAbortsBeforeGSAOnCustodyCheckFailure(t *testing.T) {
	custodyErr := errors.New("retirement custody lost")
	gsaCalled := false
	gsaClient := &http.Client{
		Transport: registryTransport(func(r *http.Request) (*http.Response, error) {
			gsaCalled = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		}),
	}
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
		},
	}
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
		env: map[string]string{
			"GOOGLE_CLOUD_PROJECT":          "proj",
			"GCP_PROJECT_ID":                "proj",
			"GKE_WORKLOAD_IDENTITY_PROJECT": "proj",
		},
		registry: &registryAuthority{
			tokens: compute.StaticTokenProvider{Token: "tok"},
			client: gsaClient,
		},
	}
	stage := "resources"
	err := d.cleanupRetiredResourcesAndSA(
		t.Context(),
		"gw-custody",
		false,
		[][2]string{{"Secret", "gateway-auth-token-gw-custody"}},
		false,
		func() error { return custodyErr },
		&stage,
	)
	if !errors.Is(err, custodyErr) {
		t.Fatalf("expected custody error %v, got %v", custodyErr, err)
	}
	if gsaCalled {
		t.Fatal("expected teardownGSA NOT to run after custody check failure")
	}
}

func TestDeleteRetiredResourcesPreservesHomeDeleteStageAcrossNamespaces(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch {
			case req.Method == http.MethodGet && req.Path == "/api/v1/namespaces/ctrl-ns-gateways/persistentvolumeclaims/octogee-gateway-iso-home-data":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"name":"octogee-gateway-iso-home-data","namespace":"ctrl-ns-gateways","uid":"pvc-uid","resourceVersion":"5","labels":{"octogee.ai/gateway-id":"iso-home"}}}`),
				}, nil
			case req.Method == http.MethodDelete && req.Path == "/api/v1/namespaces/ctrl-ns-gateways/persistentvolumeclaims/octogee-gateway-iso-home-data":
				return nil, errors.New("pvc delete refused")
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
		},
	}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	stage := "resources"
	err := d.deleteRetiredResources(
		t.Context(),
		"iso-home",
		true,
		[][2]string{{"PersistentVolumeClaim", "octogee-gateway-iso-home-data"}},
		nil,
		&stage,
	)
	if err == nil {
		t.Fatal("expected isolated home delete error")
	}
	if stage != "home-delete" {
		t.Fatalf("expected stage to remain home-delete after failure in earlier namespace, got %q", stage)
	}
}

func TestDisruptionObserverAcceptsLegacyNamespaceEventsAndRejectsUnrelated(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	d := &deploymentReconciler{
		namespace:          "ctrl-ns",
		gatewayNamespace:   "ctrl-ns-gateways",
		releaseEnvironment: "test",
		now:                func() time.Time { return now },
	}
	metrics := adminapi.NewMetricsRegistry()
	var emitted []string
	obs := newDisruptionObserver(d, metrics, "cluster-1", func(s string) { emitted = append(emitted, s) })
	obs.pods["legacy-pod-uid"] = podView{Name: "octogee-gateway-gw1-0", UID: "legacy-pod-uid", Gateway: "gw1", Node: "node-1", last: now.UnixMilli()}
	obs.nodes["node-1"] = nodeView{name: "node-1", uid: "node-uid", capacity: "spot"}

	records := map[string]map[string]any{"gw1": {"gatewayId": "gw1"}}
	// Unrelated namespace must be ignored.
	unrelated := clusterEvent{
		Reason: "Preempting",
	}
	unrelated.Metadata.UID = "evt-unrelated"
	unrelated.InvolvedObject.Kind = "Pod"
	unrelated.InvolvedObject.Namespace = "other-ns"
	unrelated.InvolvedObject.Name = "octogee-gateway-gw1-0"
	unrelated.InvolvedObject.UID = "legacy-pod-uid"
	if err := obs.observe(t.Context(), unrelated, now.UnixMilli(), records); err != nil {
		t.Fatalf("observe unrelated failed: %v", err)
	}
	if len(emitted) != 0 {
		t.Fatalf("expected unrelated namespace event to be ignored, got %v", emitted)
	}

	// Legacy control-plane namespace event must be accepted.
	legacy := clusterEvent{
		Reason: "Preempting",
	}
	legacy.Metadata.UID = "evt-legacy"
	legacy.InvolvedObject.Kind = "Pod"
	legacy.InvolvedObject.Namespace = "ctrl-ns"
	legacy.InvolvedObject.Name = "octogee-gateway-gw1-0"
	legacy.InvolvedObject.UID = "legacy-pod-uid"
	if err := obs.observe(t.Context(), legacy, now.UnixMilli(), records); err != nil {
		t.Fatalf("observe legacy failed: %v", err)
	}
	if len(emitted) != 1 || !strings.Contains(emitted[0], `"namespace":"ctrl-ns"`) {
		t.Fatalf("expected legacy namespace event to be recorded, got %v", emitted)
	}
}
