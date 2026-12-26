package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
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

	current, conflicts, err := d.readDeployedInstances(t.Context())
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("readDeployedInstances failed: err=%v conflicts=%v", err, conflicts)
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
	if _, _, err := d.readDeployedInstances(t.Context()); err == nil {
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

	// Verified terminal prior pod in ctrl-ns (including terminated initContainer) is accepted.
	legacyBody = `{"metadata":{"name":"octogee-gateway-shared-b-old","uid":"old-pod-uid"},"status":{"phase":"Failed","initContainerStatuses":[{"name":"init-home","state":{"terminated":{"containerID":"containerd://init","finishedAt":"2026-12-24T09:59:59Z"}}}],"containerStatuses":[{"name":"gateway","state":{"terminated":{"containerID":"containerd://gw","finishedAt":"2026-12-24T10:00:00Z"}}},{"name":"gateway-edge","state":{"terminated":{"containerID":"containerd://edge","finishedAt":"2026-12-24T10:00:01Z"}}}]}}`
	if err := d.provePriorDestinationPodGone(t.Context(), prior); err != nil {
		t.Fatalf("expected verified terminal legacy pod to pass, got %v", err)
	}

	// Extra non-terminated container alongside terminated gateway/gateway-edge must be rejected.
	legacyBody = `{"metadata":{"name":"octogee-gateway-shared-b-old","uid":"old-pod-uid"},"status":{"phase":"Failed","containerStatuses":[{"name":"gateway","state":{"terminated":{"containerID":"containerd://gw","finishedAt":"2026-12-24T10:00:00Z"}}},{"name":"gateway-edge","state":{"terminated":{"containerID":"containerd://edge","finishedAt":"2026-12-24T10:00:01Z"}}},{"name":"sidecar","state":{"running":{}}}]}}`
	if err := d.provePriorDestinationPodGone(t.Context(), prior); !errors.Is(err, errOldDestinationPodPresent) {
		t.Fatalf("expected non-terminated extra container to be rejected, got %v", err)
	}

	// Non-terminated initContainer must be rejected.
	legacyBody = `{"metadata":{"name":"octogee-gateway-shared-b-old","uid":"old-pod-uid"},"status":{"phase":"Failed","initContainerStatuses":[{"name":"init-home","state":{"running":{}}}],"containerStatuses":[{"name":"gateway","state":{"terminated":{"containerID":"containerd://gw","finishedAt":"2026-12-24T10:00:00Z"}}},{"name":"gateway-edge","state":{"terminated":{"containerID":"containerd://edge","finishedAt":"2026-12-24T10:00:01Z"}}}]}}`
	if err := d.provePriorDestinationPodGone(t.Context(), prior); !errors.Is(err, errOldDestinationPodPresent) {
		t.Fatalf("expected non-terminated initContainer to be rejected, got %v", err)
	}

	// Unset zero timestamp (0001-01-01T00:00:00Z) must be rejected.
	legacyBody = `{"metadata":{"name":"octogee-gateway-shared-b-old","uid":"old-pod-uid"},"status":{"phase":"Failed","containerStatuses":[{"name":"gateway","state":{"terminated":{"containerID":"containerd://gw","finishedAt":"0001-01-01T00:00:00Z"}}},{"name":"gateway-edge","state":{"terminated":{"containerID":"containerd://edge","finishedAt":"2026-12-24T10:00:01Z"}}}]}}`
	if err := d.provePriorDestinationPodGone(t.Context(), prior); !errors.Is(err, errOldDestinationPodPresent) {
		t.Fatalf("expected zero finishedAt timestamp to be rejected, got %v", err)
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

func TestReadDeployedInstancesIsolatesDuplicateGatewayConflictFromHealthyGateways(t *testing.T) {
	tagV1 := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	tagV2 := "bbbbbbb-oc2026.12.14@sha256:" + strings.Repeat("2", 64)
	payloadV2 := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tagV2,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tagV2},
	}
	replicas := 1
	runner := &multiNSInventoryRunner{
		byNamespace: map[string]map[string]helm.HelmInstance{
			"ctrl-ns-gateways": {
				"gw-dup": {Enabled: true, GatewayID: "gw-dup"},
			},
			"ctrl-ns": {
				"gw-dup": {Enabled: true, GatewayID: "gw-dup"},
				"gw-ok": {
					Enabled:          true,
					GatewayID:        "gw-ok",
					Image:            helm.ImageSpec{Repository: "reg/octogee-gateway", Tag: tagV1},
					GatewayEdgeImage: &helm.GatewayEdgeImageSpec{ImageRepository: "reg/gateway-edge", ImageTag: tagV1},
					Replicas:         &replicas,
				},
			},
		},
	}
	d := deploymentReconciler{
		runner:           runner,
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		chart:            "/test",
		chartFP:          "fp-1",
		beforeWrite:      func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:           func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil },
	}
	current, conflicts, err := d.readDeployedInstances(t.Context())
	if err != nil {
		t.Fatalf("expected per-ID conflict rather than aborting fleet inventory, got err=%v", err)
	}
	if conflicts["gw-dup"] == nil || !strings.Contains(conflicts["gw-dup"].Error(), "multiple namespaces") {
		t.Fatalf("expected conflict error for gw-dup, got %v", conflicts)
	}
	if _, exists := current["gw-dup"]; exists {
		t.Fatalf("expected duplicated gw-dup to be omitted from current map, got %+v", current["gw-dup"])
	}
	okInst, exists := current["gw-ok"]
	if !exists || okInst.Namespace != "ctrl-ns" {
		t.Fatalf("expected healthy gw-ok in ctrl-ns to remain available, got %+v (exists=%v)", okInst, exists)
	}

	// convergeRoot holds ONLY gw-dup with helm-observation error and never upserts it.
	pending := pendingReleases{"gw-dup": {version: 1}}
	stage, convErr := d.convergeRoot(t.Context(), platformstate.GatewayRoot{GatewayID: "gw-dup"}, current, conflicts, pending, nil)
	if stage != "helm-observation" || convErr == nil || !strings.Contains(convErr.Error(), "multiple namespaces") {
		t.Fatalf("expected convergeRoot to hold duplicated gw-dup, got stage=%q err=%v", stage, convErr)
	}
	if _, stillPending := pending["gw-dup"]; stillPending {
		t.Fatal("expected pending entry for conflicted gw-dup to be cleared")
	}

	// Healthy gw-ok still reconciles and upserts into ctrl-ns.
	rootOK := platformstate.GatewayRoot{
		GatewayID:      "gw-ok",
		GatewayClass:   "shared",
		ImageProfile:   "standard",
		DesiredStatus:  "running",
		DesiredRelease: 2,
		LatestRelease:  2,
		Revision:       "rev-2",
	}
	relOK := &platformstate.GatewayRelease{
		GatewayID:   "gw-ok",
		Release:     2,
		Payload:     payloadV2,
		PayloadHash: helm.CanonicalFingerprint(payloadV2),
	}
	if err := d.reconcilePod(t.Context(), rootOK, relOK, &okInst, nil, false); err != nil {
		t.Fatalf("expected healthy gw-ok to reconcile despite gw-dup conflict, got %v", err)
	}
	if len(runner.writes) != 1 || runner.writes[0].GatewayID != "gw-ok" || runner.writes[0].Namespace != "ctrl-ns" {
		t.Fatalf("expected only healthy gw-ok upsert in ctrl-ns, got %+v", runner.writes)
	}
}

type multiNSSharedInstallRunner struct {
	helm.Runner
	byNamespace map[string]*helm.SharedInstallationObservation
}

func (r *multiNSSharedInstallRunner) ReadSharedInstallation(_ context.Context, ns, _ string, _ bool) (*helm.SharedInstallationObservation, error) {
	return r.byNamespace[ns], nil
}

func (r *multiNSSharedInstallRunner) MatchesDeployedManifest(_ context.Context, _ helm.UpsertInstanceOpts, revision int) (bool, error) {
	return revision == 2, nil
}

func TestInstalledSharedReleaseResolvesLegacyControlPlaneNamespace(t *testing.T) {
	const (
		id      = "shared-legacy"
		gateway = "registry/octogee-gateway"
		edge    = "registry/gateway-edge"
	)
	tag := "abcdef0-oc2026.12.13@sha256:" + strings.Repeat("a", 64)
	root := platformstate.GatewayRoot{
		GatewayID:      id,
		GatewayClass:   "shared",
		DesiredStatus:  "running",
		LatestRelease:  1,
		LiveRelease:    new(1),
		DesiredRelease: 1,
	}
	payload := map[string]any{
		"imageTag":          tag,
		"imageRepository":   gateway,
		"gatewayEdgeImage":  map[string]any{"imageTag": tag, "imageRepository": edge},
		"openclawSourceSha": strings.Repeat("b", 40),
	}
	rel := platformstate.GatewayRelease{
		GatewayID:   id,
		Release:     1,
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}
	chartFP := strings.Repeat("c", 64)

	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if req.Path == "/apis/apps/v1/namespaces/ctrl-ns/deployments/octogee-gateway-"+id {
				body, _ := json.Marshal(kube.K8sObject{
					APIVersion: "apps/v1",
					Kind:       "Deployment",
					Metadata:   kube.ObjectMeta{Name: "octogee-gateway-" + id, Namespace: "ctrl-ns"},
					Spec: map[string]any{
						"template": map[string]any{
							"metadata": map[string]any{
								"labels": map[string]any{"gateway-id": id, "gateway-class": "shared"},
							},
							"spec": map[string]any{
								"containers": []any{
									map[string]any{"name": "gateway", "image": gateway + ":" + tag},
									map[string]any{"name": "gateway-edge", "image": edge + ":" + tag},
								},
							},
						},
					},
				})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: body}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
		},
	}

	// Informer cache watches ctrl-ns-gateways (empty for this legacy gateway), so
	// liveSharedSoftware must resolve ctrl-ns from inst.Namespace and fall back to k8s.Get.
	cache := kube.NewFleetInformerCache(kube.NewClient("ctrl-ns-gateways", tr), time.Now)
	cache.ApplyWatchEvent("Deployment", kube.WatchEvent[kube.K8sObject]{Type: "DELETED", Object: kube.K8sObject{Metadata: kube.ObjectMeta{Name: "dummy"}}})

	runner := &multiNSSharedInstallRunner{byNamespace: map[string]*helm.SharedInstallationObservation{}}
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		runner:           runner,
		cache:            cache,
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
		chartFP:          chartFP,
	}
	legacyOpts, _, err := d.releaseOptionsInNamespace(t.Context(), root, &rel, "ctrl-ns")
	if err != nil {
		t.Fatalf("releaseOptionsInNamespace failed: %v", err)
	}
	intent := helm.SharedRuntimeIntentForValues(helm.SharedRuntimeInputs{
		GatewayClass:                legacyOpts.GatewayClass,
		ImageTag:                    legacyOpts.ImageTag,
		GatewayEdgeImageTag:         legacyOpts.GatewayEdgeImageTag,
		ChartFingerprint:            legacyOpts.ChartFingerprint,
		DeploymentIntentFingerprint: legacyOpts.DeploymentIntentFingerprint,
	}, nil, false)
	obs := &helm.SharedInstallationObservation{
		SoftwareMatches: new(true),
		ManifestDigest:  strings.Repeat("f", 64),
		Instance: helm.HelmInstance{
			GatewayID:                   id,
			GatewayClass:                "shared",
			Replicas:                    legacyOpts.Replicas,
			ServiceAccountName:          legacyOpts.ServiceAccountName,
			ImageProfile:                legacyOpts.ImageProfile,
			ChartFingerprint:            chartFP,
			DeploymentIntentFingerprint: legacyOpts.DeploymentIntentFingerprint,
			SharedRuntimeIntent:         &helm.SharedRuntimeIntentReceipt{HelmRevision: 2, Fingerprint: intent},
			Image:                       helm.ImageSpec{Repository: gateway, Tag: tag},
			GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: edge, ImageTag: tag},
		},
	}
	runner.byNamespace["ctrl-ns"] = obs

	if got := d.installedSharedRelease(t.Context(), root, rel); got != adminapi.SharedInstallationVerified {
		t.Fatalf("expected SharedInstallationVerified for legacy control-plane shared instance, got %v (paths=%v)", got, tr.paths)
	}
	if !slices.Contains(tr.paths, "GET /apis/apps/v1/namespaces/ctrl-ns/deployments/octogee-gateway-"+id) {
		t.Fatalf("expected Deployment GET in ctrl-ns, got %v", tr.paths)
	}

	// Duplicate installation in both namespaces must fail closed to unknown.
	runner.byNamespace["ctrl-ns-gateways"] = obs
	if got := d.installedSharedRelease(t.Context(), root, rel); got != adminapi.SharedInstallationUnknown {
		t.Fatalf("expected SharedInstallationUnknown on duplicate namespace installation, got %v", got)
	}
}

func TestCurrentSharedTargetPodUsesLegacyControlPlaneNamespace(t *testing.T) {
	const gw = "shared-legacy-pod"
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	edgeTag := "876d077@sha256:" + strings.Repeat("3", 64)

	dep := sharedFixtureDeployment(gw, "dep-uid", "2", 2, 2)
	dep.Metadata.Namespace = "ctrl-ns"
	rs1 := sharedFixtureRS(gw, "rs-1", "rs-1-uid", "dep-uid", "1", "hash-1")
	rs1.Metadata.Namespace = "ctrl-ns"
	rs2 := sharedFixtureRS(gw, "rs-2", "rs-2-uid", "dep-uid", "2", "hash-2")
	rs2.Metadata.Namespace = "ctrl-ns"
	pod1 := sharedFixturePod(gw, "pod-1", "uid-1", "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, true)
	pod1.Metadata.Namespace = "ctrl-ns"
	pod2 := sharedFixturePod(gw, "pod-2", "uid-2", "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
	pod2.Metadata.Namespace = "ctrl-ns"

	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/apis/apps/v1/namespaces/ctrl-ns/deployments/octogee-gateway-" + gw:
				b, _ := json.Marshal(dep)
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			case "/apis/apps/v1/namespaces/ctrl-ns/replicasets":
				b, _ := json.Marshal(kube.K8sList[kube.K8sObject]{Items: []kube.K8sObject{rs1, rs2}})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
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

	// Both via pod metadata namespace and via explicit context namespace, ctrl-ns Deployment + RS are resolved.
	uid, err := d.currentSharedTargetPod(t.Context(), gw, []kube.K8sObject{pod1, pod2})
	if err != nil || uid != "uid-2" {
		t.Fatalf("expected target pod uid-2 from legacy ctrl-ns, got uid=%q err=%v paths=%v", uid, err, tr.paths)
	}
	uidCtx, err := d.currentSharedTargetPod(withGatewayNamespace(t.Context(), "ctrl-ns"), gw, []kube.K8sObject{pod1, pod2})
	if err != nil || uidCtx != "uid-2" {
		t.Fatalf("expected target pod uid-2 with explicit ctrl-ns context, got uid=%q err=%v", uidCtx, err)
	}
	if !slices.Contains(tr.paths, "GET /apis/apps/v1/namespaces/ctrl-ns/deployments/octogee-gateway-"+gw) ||
		!slices.Contains(tr.paths, "GET /apis/apps/v1/namespaces/ctrl-ns/replicasets") {
		t.Fatalf("expected Deployment and ReplicaSet reads in ctrl-ns, got %v", tr.paths)
	}
}

type recordingProbeRunner struct {
	mu      sync.Mutex
	invoked [][]string
	proof   string
}

func (r *recordingProbeRunner) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	r.mu.Lock()
	r.invoked = append(r.invoked, slices.Clone(args))
	r.mu.Unlock()
	return r.proof, "", nil
}

func TestMoveAndMeasureSharedPairAcrossLegacyAndIsolatedNamespaces(t *testing.T) {
	const (
		fromGW = "shared-legacy-src"
		toGW   = "shared-iso-dst"
	)
	var rawLayer, gzLayer bytes.Buffer
	tw := tar.NewWriter(&rawLayer)
	_ = tw.WriteHeader(&tar.Header{Name: "usr/local/bin/node", Size: 4, Mode: 0644})
	_, _ = tw.Write([]byte("same"))
	_ = tw.Close()
	gw := gzip.NewWriter(&gzLayer)
	_, _ = gw.Write(rawLayer.Bytes())
	_ = gw.Close()
	layerBytes := gzLayer.Bytes()
	layerDigest := contentDigest(layerBytes)
	diffID := contentDigest(rawLayer.Bytes())

	cfgBody := []byte(`{"architecture":"amd64","os":"linux","config":{"Env":["BUILD_SHA=same"],"Entrypoint":["/entrypoint"]},"rootfs":{"type":"layers","diff_ids":["` + diffID + `"]}}`)
	cfgDigest := contentDigest(cfgBody)
	manifestBody := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"` + cfgDigest + `","size":` + strconv.Itoa(len(cfgBody)) + `},"layers":[{"digest":"` + layerDigest + `","size":` + strconv.Itoa(len(layerBytes)) + `}]}`)
	digest := contentDigest(manifestBody)
	edgeDigest := "sha256:" + strings.Repeat("2", 64)
	gwImage := "us-central1-docker.pkg.dev/test/repo/octogee-gateway:tag@" + digest
	edgeImage := "us-central1-docker.pkg.dev/test/repo/gateway-edge:tag@" + edgeDigest

	makePod := func(ns, gw, name, uid, ip, cID, eID string) kube.K8sObject {
		return kube.K8sObject{
			Metadata: kube.ObjectMeta{
				Name:      name,
				Namespace: ns,
				UID:       uid,
				Labels:    map[string]string{"app": "octogee-gateway", "gateway-id": gw},
			},
			Spec: map[string]any{
				"containers": []any{
					map[string]any{"name": "gateway", "image": gwImage},
					map[string]any{"name": "gateway-edge", "image": edgeImage},
				},
			},
			Status: map[string]any{
				"phase": "Running",
				"podIP": ip,
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
				},
				"containerStatuses": []any{
					map[string]any{"name": "gateway", "ready": true, "containerID": cID, "imageID": "us-central1-docker.pkg.dev/test/repo/octogee-gateway@" + digest, "state": map[string]any{"running": map[string]any{}}},
					map[string]any{"name": "gateway-edge", "ready": true, "containerID": eID, "imageID": "us-central1-docker.pkg.dev/test/repo/gateway-edge@" + edgeDigest, "state": map[string]any{"running": map[string]any{}}},
				},
			},
		}
	}

	srcObj := makePod("ctrl-ns", fromGW, "octogee-gateway-"+fromGW+"-0", "src-uid", "10.0.1.10", "containerd://src-gw", "containerd://src-edge")
	dstObj := makePod("ctrl-ns-gateways", toGW, "octogee-gateway-"+toGW+"-0", "dst-uid", "10.0.2.20", "containerd://dst-gw", "containerd://dst-edge")

	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			sel := req.Query["labelSelector"]
			switch {
			case req.Path == "/api/v1/namespaces/ctrl-ns/pods" && sel == "app=octogee-gateway,gateway-id="+fromGW:
				b, _ := json.Marshal(kube.K8sList[kube.K8sObject]{Items: []kube.K8sObject{srcObj}})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			case req.Path == "/api/v1/namespaces/ctrl-ns-gateways/pods" && sel == "app=octogee-gateway,gateway-id="+toGW:
				b, _ := json.Marshal(kube.K8sList[kube.K8sObject]{Items: []kube.K8sObject{dstObj}})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			case strings.HasSuffix(req.Path, "/pods"):
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{},"items":[]}`)}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
			}
		},
	}

	blobs := map[string][]byte{
		digest:      manifestBody,
		cfgDigest:   cfgBody,
		layerDigest: layerBytes,
	}
	regTransport := registryTransport(func(req *http.Request) (*http.Response, error) {
		key := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		if body, ok := blobs[key]; ok {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	})
	probes := &recordingProbeRunner{proof: strings.Repeat("a", 64)}

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
		probeRunner:      probes,
		registry: &registryAuthority{
			cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "repo"},
			tokens: compute.StaticTokenProvider{Token: "fixture"},
			client: &http.Client{Transport: regTransport},
		},
	}

	// Source lives in legacy ctrl-ns; destination lives in isolated ctrl-ns-gateways.
	src, err := d.movePod(t.Context(), fromGW)
	if err != nil || src.UID != "src-uid" {
		t.Fatalf("expected movePod to locate legacy source in ctrl-ns, got src=%+v err=%v", src, err)
	}
	dst, err := d.movePod(t.Context(), toGW)
	if err != nil || dst.UID != "dst-uid" {
		t.Fatalf("expected movePod to locate isolated destination in ctrl-ns-gateways, got dst=%+v err=%v", dst, err)
	}

	state := migration.MoveState{
		Request: migration.HandoffRequest{From: fromGW, To: toGW},
	}
	if err := d.measureSharedPair(t.Context(), state, src, dst); err != nil {
		t.Fatalf("expected measureSharedPair across ctrl-ns -> ctrl-ns-gateways to succeed, got %v", err)
	}

	sawSrcProbe, sawDstProbe := false, false
	for _, args := range probes.invoked {
		joined := strings.Join(args, " ")
		if strings.HasPrefix(joined, "-n ctrl-ns exec pod/"+src.Name+" ") {
			sawSrcProbe = true
		}
		if strings.HasPrefix(joined, "-n ctrl-ns-gateways exec pod/"+dst.Name+" ") {
			sawDstProbe = true
		}
	}
	if !sawSrcProbe || !sawDstProbe {
		t.Fatalf("expected per-gateway namespaces in probe execs (src=%v dst=%v), got %v", sawSrcProbe, sawDstProbe, probes.invoked)
	}
}

func TestPodBlockerFindsLegacyPVCAndEventsInControlPlaneNamespace(t *testing.T) {
	const id = "iso-legacy-pvc"
	const pvcName = "octogee-gateway-" + id + "-data"
	now := time.Date(2026, 12, 24, 12, 10, 0, 0, time.UTC)

	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/persistentvolumeclaims/" + pvcName:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			case "/api/v1/namespaces/ctrl-ns/persistentvolumeclaims/" + pvcName:
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"name":"` + pvcName + `","namespace":"ctrl-ns","uid":"pvc-legacy-uid","creationTimestamp":"2026-12-24T12:00:00Z"},"status":{"phase":"Pending"}}`),
				}, nil
			case "/api/v1/namespaces/ctrl-ns/events":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"items":[{"type":"Warning","reason":"ProvisioningFailed","message":"zone quota exceeded","involvedObject":{"uid":"pvc-legacy-uid"}}]}`),
				}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"items":[]}`)}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
		},
	}

	k8s := kube.NewClient("ctrl-ns-gateways", tr)
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              k8s,
		cache:            kube.NewFleetInformerCache(k8s, func() time.Time { return now }),
		now:              func() time.Time { return now },
	}
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", DesiredStatus: "running"}
	msg, err := d.podBlocker(t.Context(), root)
	if err != nil {
		t.Fatalf("podBlocker failed for legacy control-plane PVC: %v", err)
	}
	if !strings.Contains(msg, "ProvisioningFailed: zone quota exceeded") {
		t.Fatalf("expected legacy Pending PVC warning message, got %q (paths=%v)", msg, tr.paths)
	}
	if !slices.Contains(tr.paths, "GET /api/v1/namespaces/ctrl-ns/events") {
		t.Fatalf("expected PVC events query in ctrl-ns, got %v", tr.paths)
	}
}

func TestPodBlockerEphemeralHomeChecksLegacyNamespaceAndFailsClosedOnContinue(t *testing.T) {
	const id = "iso-ephemeral-legacy"
	ephemeralGiB := 10
	legacyPodsBody := `{"metadata":{},"items":[{"metadata":{"name":"octogee-gateway-` + id + `-0","namespace":"ctrl-ns","labels":{"gateway-id":"` + id + `","gateway-instance":"` + id + `"}},"status":{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"insufficient cpu"}]}}]}`
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(legacyPodsBody)}, nil
			case "/api/v1/nodes":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"items":[{"metadata":{"name":"amd64-node"}}]}`)}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
		},
	}

	k8s := kube.NewClient("ctrl-ns-gateways", tr)
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              k8s,
		cache:            kube.NewFleetInformerCache(k8s, time.Now),
		now:              time.Now,
	}
	root := platformstate.GatewayRoot{
		GatewayID:     id,
		GatewayClass:  "isolated",
		DesiredStatus: "running",
		Allocation:    &platformstate.IsolatedGatewayAllocation{EphemeralHomeGiB: &ephemeralGiB},
	}
	msg, err := d.podBlocker(t.Context(), root)
	if err != nil {
		t.Fatalf("podBlocker failed for ephemeral-home legacy pod: %v", err)
	}
	if !strings.Contains(msg, "insufficient cpu") {
		t.Fatalf("expected Unschedulable message from legacy ctrl-ns pod, got %q (paths=%v)", msg, tr.paths)
	}

	// Non-empty continue token on direct pod list must fail closed.
	legacyPodsBody = `{"metadata":{"continue":"page-2"},"items":[]}`
	if _, err := d.podBlocker(t.Context(), root); err == nil {
		t.Fatal("expected podBlocker to fail closed on non-empty continue token")
	}
}

func TestProcessRestartResolvesLegacyControlPlaneNamespacePod(t *testing.T) {
	const id = "gw-restart-legacy"
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{},"items":[]}`)}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{},"items":[{"metadata":{"name":"octogee-gateway-` + id + `-0","namespace":"ctrl-ns","uid":"restart-pod-uid","labels":{"app":"octogee-gateway","gateway-id":"` + id + `"}},"status":{"phase":"Running"}}]}`),
				}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
			}
		},
	}

	d := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	r := processRestart{d: d, op: platformstate.OperationRecord{ID: "op-restart-1"}, id: id, audit: "audit-1"}
	pod, err := r.pod(t.Context())
	if err != nil {
		t.Fatalf("processRestart.pod failed for legacy control-plane pod: %v", err)
	}
	if pod.Name != "octogee-gateway-"+id+"-0" || pod.UID != "restart-pod-uid" || pod.Namespace != "ctrl-ns" {
		t.Fatalf("unexpected resolved pod metadata: %+v", pod)
	}
	args := r.sendArgs(pod, "boot-1", 123456789)
	if len(args) < 4 || args[0] != "-n" || args[1] != "ctrl-ns" || args[2] != "exec" || args[3] != pod.Name {
		t.Fatalf("expected restart exec args to target ctrl-ns, got %v", args)
	}
}

func TestSourceRepairResolvesLegacyControlPlaneNamespace(t *testing.T) {
	const gw = "shared-repair-legacy"
	tag := "abcdef0-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	edgeTag := "abcdef0@sha256:" + strings.Repeat("2", 64)
	gwImage := "reg/octogee-gateway:" + tag
	edgeImage := "reg/gateway-edge:" + edgeTag
	ctrlTrue := true

	dep := kube.K8sObject{
		Metadata: kube.ObjectMeta{Name: "octogee-gateway-" + gw, Namespace: "ctrl-ns", UID: "dep-uid", ResourceVersion: "10"},
		Spec: map[string]any{
			"replicas": float64(1),
			"strategy": map[string]any{
				"type":          "RollingUpdate",
				"rollingUpdate": map[string]any{"maxSurge": float64(1), "maxUnavailable": float64(0)},
			},
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{"name": "gateway", "image": gwImage},
						map[string]any{"name": "gateway-edge", "image": edgeImage},
					},
				},
			},
		},
	}
	rs := kube.K8sObject{
		Metadata: kube.ObjectMeta{
			Name:            "octogee-gateway-" + gw + "-rs1",
			Namespace:       "ctrl-ns",
			UID:             "rs-uid",
			ResourceVersion: "11",
			OwnerReferences: []kube.OwnerReference{{Kind: "Deployment", Name: dep.Metadata.Name, UID: dep.Metadata.UID, Controller: &ctrlTrue}},
		},
		Spec: map[string]any{"replicas": float64(1)},
	}
	pod := kube.K8sObject{
		Metadata: kube.ObjectMeta{
			Name:            "octogee-gateway-" + gw + "-rs1-pod",
			Namespace:       "ctrl-ns",
			UID:             "pod-uid",
			ResourceVersion: "12",
			Labels:          map[string]string{"app": "octogee-gateway", "gateway-id": gw},
			OwnerReferences: []kube.OwnerReference{{Kind: "ReplicaSet", Name: rs.Metadata.Name, UID: rs.Metadata.UID, Controller: &ctrlTrue}},
		},
		Status: map[string]any{"phase": "Running"},
	}

	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{},"items":[]}`)}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				b, _ := json.Marshal(kube.K8sList[kube.K8sObject]{Items: []kube.K8sObject{pod}})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			case "/apis/apps/v1/namespaces/ctrl-ns/replicasets/" + rs.Metadata.Name:
				b, _ := json.Marshal(rs)
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			case "/apis/apps/v1/namespaces/ctrl-ns/deployments/" + dep.Metadata.Name:
				b, _ := json.Marshal(dep)
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
		},
	}

	patchRunner := &recordingProbeRunner{proof: "deployment.apps/" + dep.Metadata.Name}
	d := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	r := &sourceRepair{
		d:      d,
		gw:     gw,
		images: recoveryMap{"gateway": gwImage, "gateway-edge": edgeImage},
		run:    patchRunner,
	}

	w, err := r.workload(t.Context())
	if err != nil {
		t.Fatalf("sourceRepair.workload failed for legacy control-plane gateway: %v", err)
	}
	if r.ns != "ctrl-ns" || w.dep.Metadata.Namespace != "ctrl-ns" || w.rs.Metadata.Namespace != "ctrl-ns" || w.pod.Metadata.Namespace != "ctrl-ns" {
		t.Fatalf("expected sourceRepair to pin ctrl-ns, got r.ns=%q workload=%+v", r.ns, w)
	}
	if err := r.patchObject(t.Context(), "deployment", w.dep, []recoveryMap{{"op": "add", "path": "/spec/paused", "value": true}}); err != nil {
		t.Fatalf("sourceRepair.patchObject failed: %v", err)
	}
	if len(patchRunner.invoked) != 1 || len(patchRunner.invoked[0]) < 3 || patchRunner.invoked[0][0] != "-n" || patchRunner.invoked[0][1] != "ctrl-ns" || patchRunner.invoked[0][2] != "patch" {
		t.Fatalf("expected kubectl patch in ctrl-ns, got %v", patchRunner.invoked)
	}
	receipt := recoveryMap{"workload": w.identity()}
	if err := r.checkResumed(w.dep, receipt); err != nil {
		t.Fatalf("expected checkResumed to accept unpaused legacy deployment in ctrl-ns, got %v", err)
	}
}

func TestHeartbeatPollerResolvesPerGatewayNamespace(t *testing.T) {
	runner := &multiNSInventoryRunner{
		byNamespace: map[string]map[string]helm.HelmInstance{
			"ctrl-ns-gateways": {
				"gw-iso": {Enabled: true, GatewayID: "gw-iso"},
			},
			"ctrl-ns": {
				"gw-legacy": {Enabled: true, GatewayID: "gw-legacy"},
			},
		},
	}
	d := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		runner:           runner,
	}
	discovered := d.discoverGatewayNamespaces(t.Context())
	if discovered["gw-legacy"] != "ctrl-ns" || discovered["gw-iso"] != "ctrl-ns-gateways" {
		t.Fatalf("unexpected discovered namespaces from Helm inventory: %v", discovered)
	}
	legacyURL := fleetURL(platformstate.FleetRegistryRecord{GatewayID: "gw-legacy"}, discovered["gw-legacy"], "3003")
	isoURL := fleetURL(platformstate.FleetRegistryRecord{GatewayID: "gw-iso"}, discovered["gw-iso"], "3003")
	if legacyURL != "http://octogee-gateway-gw-legacy.ctrl-ns.svc.cluster.local:3003" {
		t.Fatalf("unexpected legacy heartbeat URL: %s", legacyURL)
	}
	if isoURL != "http://octogee-gateway-gw-iso.ctrl-ns-gateways.svc.cluster.local:3003" {
		t.Fatalf("unexpected isolated heartbeat URL: %s", isoURL)
	}

	// Also verify pod-based fallback discovery when Helm runner is absent.
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"items":[{"metadata":{"name":"octogee-gateway-gw-iso-0","labels":{"gateway-id":"gw-iso"}}}]}`)}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"items":[{"metadata":{"name":"octogee-gateway-gw-legacy-0","labels":{"gateway-id":"gw-legacy"}}}]}`)}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound}, nil
			}
		},
	}
	dPodsOnly := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns-gateways", tr),
	}
	podDiscovered := dPodsOnly.discoverGatewayNamespaces(t.Context())
	if podDiscovered["gw-legacy"] != "ctrl-ns" || podDiscovered["gw-iso"] != "ctrl-ns-gateways" {
		t.Fatalf("unexpected discovered namespaces from pod fallback: %v", podDiscovered)
	}
}

func TestConvergeRootReadsFailedAndPendingLegacyHelmReleaseDirectly(t *testing.T) {
	const id = "gw-legacy-failed"
	releaseName := helm.ReleaseNameForGateway(id)
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tag,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag},
	}

	encodeRelease := func(status string, version int) string {
		raw, _ := json.Marshal(map[string]any{
			"name":    releaseName,
			"version": version,
			"info":    map[string]any{"status": status},
		})
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write(raw)
		_ = gz.Close()
		inner := base64.StdEncoding.EncodeToString(gzBuf.Bytes())
		return base64.StdEncoding.EncodeToString([]byte(inner))
	}

	legacySecretPayload := encodeRelease("failed", 3)
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if req.Path == "/api/v1/namespaces/ctrl-ns/secrets" {
				body, _ := json.Marshal(kube.K8sList[kube.K8sObject]{
					Items: []kube.K8sObject{
						{
							Metadata: kube.ObjectMeta{
								Name:      "sh.helm.release.v1." + releaseName + ".v3",
								Namespace: "ctrl-ns",
								Labels:    map[string]string{"owner": "helm", "status": "failed", "name": releaseName, "version": "3"},
							},
							Data: map[string]any{"release": legacySecretPayload},
						},
					},
				})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: body}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{},"items":[]}`)}, nil
		},
	}

	k8s := kube.NewClient("ctrl-ns-gateways", tr)
	// Informer cache is bound to ctrl-ns-gateways and has no release for gw-legacy-failed.
	cache := kube.NewFleetInformerCache(k8s, time.Now)
	cache.ApplyWatchEvent("Pod", kube.WatchEvent[kube.K8sObject]{Type: "DELETED", Object: kube.K8sObject{Metadata: kube.ObjectMeta{Name: "dummy"}}})

	runner := &multiNSInventoryRunner{byNamespace: map[string]map[string]helm.HelmInstance{}}
	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              k8s,
		cache:            cache,
		runner:           runner,
		chart:            "/test",
		chartFP:          "fp-1",
		now:              time.Now,
		beforeWrite:      func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:           func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil },
	}

	live := 1
	replicas := 1
	root := platformstate.GatewayRoot{
		GatewayID:      id,
		GatewayClass:   "shared",
		ImageProfile:   "standard",
		DesiredStatus:  "running",
		DesiredRelease: 1,
		LatestRelease:  1,
		LiveRelease:    &live,
		Revision:       "rev-1",
	}
	rel := &platformstate.GatewayRelease{
		GatewayID:   id,
		Release:     1,
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}
	legacyOpts, _, err := d.releaseOptionsInNamespace(t.Context(), root, rel, "ctrl-ns")
	if err != nil {
		t.Fatalf("releaseOptionsInNamespace failed: %v", err)
	}
	inst := helm.HelmInstance{
		Enabled:                     true,
		GatewayID:                   id,
		Namespace:                   "ctrl-ns",
		Image:                       helm.ImageSpec{Repository: legacyOpts.ImageRepository, Tag: legacyOpts.ImageTag},
		GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: legacyOpts.GatewayEdgeImageRepository, ImageTag: legacyOpts.GatewayEdgeImageTag},
		Replicas:                    &replicas,
		ChartFingerprint:            "fp-1",
		DeploymentIntentFingerprint: legacyOpts.DeploymentIntentFingerprint,
	}

	// 1. Direct fallback reads the failed release in ctrl-ns (bypassing the ctrl-ns-gateways cache).
	decoded, found, err := d.readHelmReleaseForNamespace(t.Context(), "ctrl-ns", releaseName)
	if err != nil || !found || decoded == nil || decoded.Status != "failed" || decoded.Version != 3 {
		t.Fatalf("expected failed release v3 from ctrl-ns, got decoded=%+v found=%v err=%v", decoded, found, err)
	}
	if !slices.Contains(tr.paths, "GET /api/v1/namespaces/ctrl-ns/secrets") {
		t.Fatalf("expected direct Secret list in ctrl-ns, got %v", tr.paths)
	}

	// Clearing inst.Image.Tag on failed status forces reconcilePod to retry UpsertInstance in ctrl-ns
	// even when values already match the desired image.
	if decoded.Status == "failed" {
		inst.Image.Tag = ""
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: id, Lifecycle: "serving", Release: 1}
	if err := d.reconcilePod(t.Context(), root, rel, &inst, rt, true); err != nil {
		t.Fatalf("reconcilePod failed-release retry failed: %v", err)
	}
	if len(runner.writes) != 1 || runner.writes[0].Namespace != "ctrl-ns" || runner.writes[0].GatewayID != id {
		t.Fatalf("expected failed legacy release to retry upsert in ctrl-ns, got %+v", runner.writes)
	}

	// 2. Pending release in ctrl-ns is observed by convergeRoot and held as pending-helm.
	legacySecretPayload = encodeRelease("pending-upgrade", 3)
	current := map[string]helm.HelmInstance{id: inst}
	rootPaused := root
	rootPaused.DesiredStatus = "paused"
	pending := pendingReleases{}
	stage, err := d.convergeRoot(t.Context(), rootPaused, current, nil, pending, nil)
	if stage != "pending-helm" || err != nil {
		t.Fatalf("expected convergeRoot to hold pending-upgrade legacy release, got stage=%q err=%v", stage, err)
	}
}

func TestObserveGatewayPodsAggregatesLegacyAndIsolatedNamespaces(t *testing.T) {
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns-gateways/pods":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"31"},"items":[{"metadata":{"name":"octogee-gateway-gw-dual-iso","namespace":"ctrl-ns-gateways","uid":"uid-iso","labels":{"app":"octogee-gateway","gateway-id":"gw-dual"}},"spec":{"containers":[{"name":"gateway"}]},"status":{"phase":"Running","containerStatuses":[{"name":"gateway","ready":true,"restartCount":2}]}}]}`),
				}, nil
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"resourceVersion":"32"},"items":[{"metadata":{"name":"octogee-gateway-gw-dual-legacy","namespace":"ctrl-ns","uid":"uid-legacy","labels":{"app":"octogee-gateway","gateway-id":"gw-dual"}},"spec":{"containers":[{"name":"gateway"}]},"status":{"phase":"Running","containerStatuses":[{"name":"gateway","ready":true,"restartCount":1}]}}]}`),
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
	obs, err := d.observeGatewayPods(t.Context(), "gw-dual")
	if err != nil {
		t.Fatalf("observeGatewayPods failed: %v", err)
	}
	if obs.TotalPods != 2 || obs.ReadyPods != 2 || obs.TotalRestarts != 3 || obs.Status != kube.PodStatusReady {
		t.Fatalf("expected aggregated observation of both pods, got %+v", obs)
	}
	names := []string{obs.Pods[0].Name, obs.Pods[1].Name}
	if !slices.Contains(names, "octogee-gateway-gw-dual-iso") || !slices.Contains(names, "octogee-gateway-gw-dual-legacy") {
		t.Fatalf("expected pods from both namespaces, got %v", names)
	}
}

func TestObserveReconcilePodsAndReplicasFallBackToLegacyControlPlaneNamespace(t *testing.T) {
	const id = "gw-legacy-live"
	legacyPodsBody := `{"metadata":{"resourceVersion":"41"},"items":[{"metadata":{"name":"octogee-gateway-` + id + `-0","namespace":"ctrl-ns","uid":"legacy-live-uid","labels":{"app":"octogee-gateway","gateway-id":"` + id + `"}},"status":{"phase":"Running"}}]}`
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Path {
			case "/api/v1/namespaces/ctrl-ns/pods":
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(legacyPodsBody)}, nil
			case "/apis/apps/v1/namespaces/ctrl-ns/deployments/octogee-gateway-" + id:
				return &kube.HTTPResponse{
					Status: http.StatusOK,
					Body:   []byte(`{"metadata":{"name":"octogee-gateway-` + id + `","namespace":"ctrl-ns"},"spec":{"replicas":1},"status":{"availableReplicas":1}}`),
				}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			}
		},
	}

	k8s := kube.NewClient("ctrl-ns-gateways", tr)
	// Informer cache watches ctrl-ns-gateways and has no entries for gw-legacy-live.
	cache := kube.NewFleetInformerCache(k8s, time.Now)
	cache.ApplyWatchEvent("Pod", kube.WatchEvent[kube.K8sObject]{Type: "DELETED", Object: kube.K8sObject{Metadata: kube.ObjectMeta{Name: "dummy"}}})

	d := deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              k8s,
		cache:            cache,
	}

	// Legacy release resolves targetNS=ctrl-ns, bypassing the ctrl-ns-gateways cache and reading live pods + deployment.
	current := map[string]helm.HelmInstance{
		id: {Enabled: true, GatewayID: id, Namespace: "ctrl-ns"},
	}
	inst := current[id]
	targetNS := d.targetNamespaceFor(&inst)
	if targetNS != "ctrl-ns" {
		t.Fatalf("expected targetNS=ctrl-ns, got %q", targetNS)
	}
	pods, err := d.observeReconcilePods(t.Context(), targetNS, id)
	if err != nil {
		t.Fatalf("observeReconcilePods failed for legacy ctrl-ns: %v", err)
	}
	if len(pods) != 1 || pods[0].Metadata.UID != "legacy-live-uid" {
		t.Fatalf("expected live pod from ctrl-ns, got %+v", pods)
	}
	desired, available, ready, ok, err := d.readDeploymentReplicasForNamespace(t.Context(), targetNS, "octogee-gateway-"+id)
	if err != nil || !ok || desired != 1 || available != 1 || !ready {
		t.Fatalf("expected ready 1/1 legacy deployment in ctrl-ns, got desired=%d available=%d ready=%v ok=%v err=%v", desired, available, ready, ok, err)
	}

	// Non-empty continue token on live pod fallback must fail closed.
	legacyPodsBody = `{"metadata":{"continue":"page-2"},"items":[]}`
	if _, err := d.observeReconcilePods(t.Context(), targetNS, id); err == nil {
		t.Fatal("expected observeReconcilePods to fail closed on non-empty continue token")
	}
}

func TestReconcilerSyncsRotatedSharedSecretsIndependentlyOfUpserts(t *testing.T) {
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	sourceSecrets := map[string]map[string]string{
		"octogee-fleet-controller": {"private-key": enc("priv"), "public-key": enc("fleet-pub-v1")},
		"agent-control-router":     {"secret": enc("priv"), "public-key": enc("router-pub-v1")},
		"byot-sync-internal":       {"secret": enc("priv"), "public-key": enc("byot-pub-v1")},
	}
	projected := map[string]map[string]any{}
	patches := 0
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			switch req.Method {
			case http.MethodGet:
				for name, data := range sourceSecrets {
					if req.Path == "/api/v1/namespaces/ctrl-ns/secrets/"+name {
						b, _ := json.Marshal(map[string]any{
							"apiVersion": "v1", "kind": "Secret",
							"metadata": map[string]any{"name": name, "namespace": "ctrl-ns"},
							"data":     data,
						})
						return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
					}
				}
				if doc, ok := projected[req.Path]; ok {
					b, _ := json.Marshal(doc)
					return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
				}
				return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
			case http.MethodPatch, http.MethodPut:
				var doc map[string]any
				_ = json.Unmarshal(req.Body, &doc)
				projected[req.Path] = doc
				patches++
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{}`)}, nil
			case http.MethodDelete:
				delete(projected, req.Path)
				return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{}`)}, nil
			default:
				return &kube.HTTPResponse{Status: http.StatusMethodNotAllowed}, nil
			}
		},
	}
	k8s := kube.NewClient("ctrl-ns", tr)
	d := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		sharedSecrets:    &kube.SharedGatewaySecretsEnsurer{Client: k8s},
	}

	// First reconcile tick projects all required public-key secrets without any gateway upsert.
	if err := d.syncSharedGatewaySecrets(t.Context()); err != nil {
		t.Fatalf("initial syncSharedGatewaySecrets: %v", err)
	}
	if patches != 3 {
		t.Fatalf("expected 3 initial secret projections, got %d", patches)
	}

	// Steady tick with unchanged source secrets performs zero writes.
	patches = 0
	if err := d.syncSharedGatewaySecrets(t.Context()); err != nil {
		t.Fatalf("steady syncSharedGatewaySecrets: %v", err)
	}
	if patches != 0 {
		t.Fatalf("expected 0 writes on steady tick, got %d", patches)
	}

	// Rotating a control-plane public key propagates on the next tick without any gateway upsert.
	sourceSecrets["byot-sync-internal"]["public-key"] = enc("byot-pub-v2")
	if err := d.syncSharedGatewaySecrets(t.Context()); err != nil {
		t.Fatalf("rotated syncSharedGatewaySecrets: %v", err)
	}
	if patches != 1 {
		t.Fatalf("expected 1 write for rotated secret, got %d", patches)
	}
	rotDoc := projected["/api/v1/namespaces/ctrl-ns-gateways/secrets/byot-sync-internal"]
	rotData, _ := rotDoc["data"].(map[string]any)
	if rotData["public-key"] != enc("byot-pub-v2") {
		t.Fatalf("expected rotated public key, got %v", rotData)
	}
}

func TestRuntimeSecretsReadsGatewayNamespaceAndFallsBackToControlPlane(t *testing.T) {
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	secrets := map[string]map[string]string{
		"/api/v1/namespaces/ctrl-ns-gateways/secrets/gateway-auth-token-gw-new": {
			"token":           enc("new-gw-token"),
			"agent-store-dsn": enc("postgres://gw-new:new-gw-token@db/store"),
		},
		"/api/v1/namespaces/ctrl-ns/secrets/gateway-auth-token-gw-legacy": {
			"token":           enc("legacy-gw-token"),
			"agent-store-dsn": enc("postgres://gw-legacy:legacy-gw-token@db/store"),
		},
		"/api/v1/namespaces/ctrl-ns-gateways/secrets/octogee-fleet-controller": {
			"public-key": enc("projected-fleet-pub"),
		},
		"/api/v1/namespaces/ctrl-ns/secrets/octogee-fleet-controller": {
			"public-key": enc("ctrl-fleet-pub"),
		},
		"/api/v1/namespaces/ctrl-ns/secrets/byot-sync-internal": {
			"public-key": enc("ctrl-byot-pub"),
		},
	}
	tr := &nsRoutingTransport{
		handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if data, ok := secrets[req.Path]; ok {
				b, _ := json.Marshal(map[string]any{
					"apiVersion": "v1", "kind": "Secret",
					"data": data,
				})
				return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
		},
	}
	d := &deploymentReconciler{
		namespace:        "ctrl-ns",
		gatewayNamespace: "ctrl-ns-gateways",
		k8s:              kube.NewClient("ctrl-ns", tr),
	}

	read := d.runtimeSecrets("ctrl-ns-gateways")

	// New isolated VM secret created only in gatewayNamespace resolves both keys from one cached GET.
	tok, err := read(t.Context(), "gateway-auth-token-gw-new", "token")
	if err != nil || tok != "new-gw-token" {
		t.Fatalf("new gateway token: got (%q, %v)", tok, err)
	}
	dsn, err := read(t.Context(), "gateway-auth-token-gw-new", "agent-store-dsn")
	if err != nil || dsn != "postgres://gw-new:new-gw-token@db/store" {
		t.Fatalf("new gateway dsn: got (%q, %v)", dsn, err)
	}

	// Pre-migration VM secret still living in control-plane namespace falls back cleanly.
	legacyDsn, err := read(t.Context(), "gateway-auth-token-gw-legacy", "agent-store-dsn")
	if err != nil || legacyDsn != "postgres://gw-legacy:legacy-gw-token@db/store" {
		t.Fatalf("legacy gateway dsn: got (%q, %v)", legacyDsn, err)
	}

	// Shared secret prefers gatewayNamespace projection when present, and falls back to control-plane when absent.
	fleetPub, err := read(t.Context(), "octogee-fleet-controller", "public-key")
	if err != nil || fleetPub != "projected-fleet-pub" {
		t.Fatalf("projected fleet key: got (%q, %v)", fleetPub, err)
	}
	byotPub, err := read(t.Context(), "byot-sync-internal", "public-key")
	if err != nil || byotPub != "ctrl-byot-pub" {
		t.Fatalf("fallback byot key: got (%q, %v)", byotPub, err)
	}

	// Missing secret returns ErrSecretNotFound.
	if _, err := read(t.Context(), "gateway-auth-token-missing", "token"); !errors.Is(err, helm.ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound, got %v", err)
	}

	// Verify gateway-auth-token-gw-new never queried ctrl-ns and was cached on the second key read.
	var newCalls int
	for _, p := range tr.paths {
		if strings.Contains(p, "gateway-auth-token-gw-new") {
			newCalls++
			if !strings.Contains(p, "/namespaces/ctrl-ns-gateways/") {
				t.Fatalf("unexpected fallback lookup for secret present in gatewayNamespace: %s", p)
			}
		}
	}
	if newCalls != 1 {
		t.Fatalf("expected 1 cached GET for gateway-auth-token-gw-new, got %d (%v)", newCalls, tr.paths)
	}
}
