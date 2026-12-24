package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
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
