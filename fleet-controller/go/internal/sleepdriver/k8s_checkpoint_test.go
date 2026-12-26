package sleepdriver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestK8sCheckpointKubeletProxyFreezeRestoreAndDelete(t *testing.T) {
	var mu sync.Mutex
	replicas := 1
	var checkpointPostPath string
	var checkpointDeletePath string
	var checkpointDeleteRef string
	var patches []string

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/eks-prod/pods/octogee-gateway-gw-eks-1-pod":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-eks-1-pod", "uid": "uid-1"},
				"spec":     map[string]any{"nodeName": "ip-10-0-1-20.ec2.internal"},
				"status":   map[string]any{"phase": "Running", "podIP": "10.0.1.50"},
			})

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
			checkpointPostPath = r.URL.Path
			writeJSONResp(w, http.StatusOK, map[string]any{
				"items": []string{"/var/lib/kubelet/checkpoints/checkpoint-octogee-gateway-gw-eks-1-pod_eks-prod-gateway-2026.tar"},
			})

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
			checkpointDeletePath = r.URL.Path
			checkpointDeleteRef = r.URL.Query().Get("ref")
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/eks-prod/deployments/octogee-gateway-gw-eks-1":
			raw, _ := io.ReadAll(r.Body)
			patches = append(patches, string(raw))
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			if spec, ok := p["spec"].(map[string]any); ok {
				if rep, ok := spec["replicas"].(float64); ok {
					replicas = int(rep)
				}
			}
			writeJSONResp(w, http.StatusOK, map[string]any{})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/eks-prod/pods":
			if replicas == 0 {
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
				return
			}
			if checkpointPostPath == "" {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-eks-1-pod", "uid": "uid-1"},
							"spec":     map[string]any{"nodeName": "ip-10-0-1-20.ec2.internal"},
							"status":   map[string]any{"phase": "Running", "podIP": "10.0.1.50"},
						},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-eks-1-restored", "uid": "uid-2"},
						"spec":     map[string]any{"nodeName": "ip-10-0-1-20.ec2.internal"},
						"status": map[string]any{
							"phase":      "Running",
							"podIP":      "10.0.1.99",
							"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
						},
					},
				},
			})

		default:
			t.Errorf("unexpected K8s request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	k8sClient := newFakeKubeClient(t, k8sHandler, "eks-prod")
	drv, err := NewK8sCheckpointDriver(K8sCheckpointConfig{
		Client:       k8sClient,
		HTTPClient:   &http.Client{Transport: &fakeEdgeRoundTripper{}},
		PollInterval: 2 * time.Millisecond,
		Now:          func() time.Time { return time.UnixMilli(1798217000000) },
	})
	if err != nil {
		t.Fatalf("NewK8sCheckpointDriver: %v", err)
	}
	if drv.Name() != K8sCheckpointDriverName {
		t.Fatalf("Name() = %q, want %q", drv.Name(), K8sCheckpointDriverName)
	}

	target := GatewaySleepTarget{
		GatewayID:   "gw-eks-1",
		Namespace:   "eks-prod",
		PodName:     "octogee-gateway-gw-eks-1-pod",
		Release:     3,
		PayloadHash: "sha256:eks-hash",
		SleepEpoch:  9,
		WakeMode:    "snapshot",
	}

	ref, err := drv.Freeze(context.Background(), target)
	if err != nil {
		t.Fatalf("Freeze err = %v", err)
	}
	wantPostPath := "/api/v1/nodes/ip-10-0-1-20.ec2.internal/proxy/checkpoint/eks-prod/octogee-gateway-gw-eks-1-pod/gateway"
	if checkpointPostPath != wantPostPath {
		t.Fatalf("checkpoint POST path = %q, want %q", checkpointPostPath, wantPostPath)
	}
	if ref.Driver != K8sCheckpointDriverName ||
		ref.ID != "/var/lib/kubelet/checkpoints/checkpoint-octogee-gateway-gw-eks-1-pod_eks-prod-gateway-2026.tar" ||
		ref.NodeHint != "ip-10-0-1-20.ec2.internal" || ref.PayloadHash != "sha256:eks-hash" || ref.Release != 3 {
		t.Fatalf("unexpected SnapshotRef: %+v", ref)
	}

	// Restore with matching ref annotates checkpoint ref and scales to 1.
	wakeRes, err := drv.Restore(context.Background(), target, ref)
	if err != nil {
		t.Fatalf("Restore err = %v", err)
	}
	if wakeRes.Origin != "http://10.0.1.99:3001" || wakeRes.PodName != "octogee-gateway-gw-eks-1-restored" ||
		wakeRes.PodUID != "uid-2" || wakeRes.CacheTier != "warm" {
		t.Fatalf("unexpected WakeResult: %+v", wakeRes)
	}
	if len(patches) != 2 || !strings.Contains(patches[1], ref.ID) {
		t.Fatalf("restore patch missing checkpoint ref: %v", patches)
	}

	// Cold upgrade clears annotation.
	coldTarget := target
	coldTarget.Release = 4
	coldRes, err := drv.Restore(context.Background(), coldTarget, ref)
	if err != nil {
		t.Fatalf("cold Restore err = %v", err)
	}
	if coldRes.CacheTier != "cold_upgrade" {
		t.Fatalf("cold CacheTier = %q, want cold_upgrade", coldRes.CacheTier)
	}
	if !strings.Contains(patches[2], `"octogee.ai/k8s-checkpoint-ref":null`) {
		t.Fatalf("cold restore patch did not clear annotation: %s", patches[2])
	}

	// DeleteSnapshot calls kubelet proxy DELETE with ref query param.
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("DeleteSnapshot err = %v", err)
	}
	if checkpointDeletePath != wantPostPath || checkpointDeleteRef != ref.ID {
		t.Fatalf("DELETE = (%q, ref=%q), want (%q, ref=%q)", checkpointDeletePath, checkpointDeleteRef, wantPostPath, ref.ID)
	}
}

func TestK8sCheckpointCustomEndpointAndIdempotentDelete(t *testing.T) {
	var mu sync.Mutex
	var customPostPath string
	var customDeleteCalls int
	deleteStatus := http.StatusNotFound

	checkpointHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			customPostPath = r.URL.Path
			writeJSONResp(w, http.StatusOK, map[string]any{
				"checkpointRef": "oci://registry.internal/checkpoints/gw-bm-1:e2",
				"sizeBytes":     64000000,
			})
		case http.MethodDelete:
			customDeleteCalls++
			w.WriteHeader(deleteStatus)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/baremetal/pods":
			if r.URL.Query().Get("labelSelector") != "" {
				// First call discovers pod during Freeze; after scale to 0 returns empty.
				mu.Lock()
				hasCreated := customPostPath != ""
				mu.Unlock()
				if !hasCreated {
					writeJSONResp(w, http.StatusOK, map[string]any{
						"items": []any{
							map[string]any{
								"metadata": map[string]any{"name": "octogee-gateway-gw-bm-1-0", "uid": "uid-bm"},
								"spec":     map[string]any{"nodeName": "bm-node-3"},
								"status": map[string]any{
									"phase":      "Running",
									"podIP":      "10.9.0.12",
									"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
								},
							},
						},
					})
					return
				}
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/baremetal/deployments/octogee-gateway-gw-bm-1":
			writeJSONResp(w, http.StatusOK, map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	drv, err := NewK8sCheckpointDriver(K8sCheckpointConfig{
		Client:             newFakeKubeClient(t, k8sHandler, "baremetal"),
		CheckpointEndpoint: "https://checkpoint.test.local/v1/nodes/{node}/checkpoint/{ns}/{pod}/{container}",
		HTTPClient:         &http.Client{Transport: handlerRoundTripper{handler: checkpointHandler}},
		PollInterval:       2 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewK8sCheckpointDriver: %v", err)
	}

	target := GatewaySleepTarget{
		GatewayID:   "gw-bm-1",
		Namespace:   "baremetal",
		Release:     1,
		PayloadHash: "sha256:bm",
		SleepEpoch:  2,
		WakeMode:    "snapshot",
	}

	ref, err := drv.Freeze(context.Background(), target)
	if err != nil {
		t.Fatalf("Freeze err = %v", err)
	}
	if customPostPath != "/v1/nodes/bm-node-3/checkpoint/baremetal/octogee-gateway-gw-bm-1-0/gateway" {
		t.Fatalf("customPostPath = %q", customPostPath)
	}
	if ref.ID != "oci://registry.internal/checkpoints/gw-bm-1:e2" || ref.SizeBytes != 64000000 {
		t.Fatalf("unexpected ref: %+v", ref)
	}

	// 404 on DELETE is idempotent success.
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("DeleteSnapshot 404 err = %v, want nil", err)
	}
	if customDeleteCalls != 1 {
		t.Fatalf("customDeleteCalls = %d, want 1", customDeleteCalls)
	}

	// 500 on DELETE fails closed.
	mu.Lock()
	deleteStatus = http.StatusInternalServerError
	mu.Unlock()
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
		t.Fatal("expected DeleteSnapshot to fail closed on HTTP 500")
	}
}

func TestK8sCheckpointFreezePodUIDFenceAndScaleFailureCleanup(t *testing.T) {
	var mu sync.Mutex
	var deleteCalls int
	var patchCalls int
	var podsListCalls int
	podUID := "uid-actual"
	scaleStatus := http.StatusOK

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/eks/pods/octogee-gateway-gw-1-p":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-1-p", "uid": podUID},
				"spec":     map[string]any{"nodeName": "node-1"},
				"status":   map[string]any{"phase": "Running"},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []string{"/ckpt/gw-1.tar"}})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
			deleteCalls++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/eks/deployments/octogee-gateway-gw-1":
			patchCalls++
			if scaleStatus != http.StatusOK {
				w.WriteHeader(scaleStatus)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/eks/deployments/octogee-gateway-gw-1":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-1"},
				"spec":     map[string]any{"replicas": 1},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/eks/pods":
			podsListCalls++
			writeJSONResp(w, http.StatusOK, map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-1-p", "uid": podUID},
						"spec":     map[string]any{"nodeName": "node-1"},
						"status":   map[string]any{"phase": "Running"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	drv, err := NewK8sCheckpointDriver(K8sCheckpointConfig{
		Client:       newFakeKubeClient(t, k8sHandler, "eks"),
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. PodUID mismatch fails closed before checkpointing.
	_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID: "gw-1", Namespace: "eks", PodName: "octogee-gateway-gw-1-p", PodUID: "uid-stale",
	})
	if err == nil || !strings.Contains(err.Error(), "UID mismatch") {
		t.Fatalf("expected UID mismatch error, got %v", err)
	}

	// 2. Deterministic 403 rejection cleans up newly created checkpoint.
	mu.Lock()
	scaleStatus = http.StatusForbidden
	mu.Unlock()
	_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID: "gw-1", Namespace: "eks", PodName: "octogee-gateway-gw-1-p", PodUID: "uid-actual",
	})
	if err == nil {
		t.Fatal("expected Freeze to fail on 403 rejection")
	}
	mu.Lock()
	if deleteCalls != 1 {
		mu.Unlock()
		t.Fatalf("deleteCalls = %d, want 1 orphan checkpoint cleanup", deleteCalls)
	}
	// 3. Ambiguous 504 scale error preserves checkpoint.
	scaleStatus = http.StatusGatewayTimeout
	mu.Unlock()

	_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID: "gw-1", Namespace: "eks", PodName: "octogee-gateway-gw-1-p", PodUID: "uid-actual",
	})
	if err == nil {
		t.Fatal("expected Freeze to fail on ambiguous 504 scale error")
	}
	mu.Lock()
	if deleteCalls != 1 {
		mu.Unlock()
		t.Fatalf("deleteCalls = %d, want 1 (must preserve checkpoint on ambiguous scale error)", deleteCalls)
	}
	// 4. 404 on scale PATCH (concurrent Deployment deletion) preserves checkpoint.
	scaleStatus = http.StatusNotFound
	mu.Unlock()

	_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID: "gw-1", Namespace: "eks", PodName: "octogee-gateway-gw-1-p", PodUID: "uid-actual",
	})
	if err == nil {
		t.Fatal("expected Freeze to fail on 404 deployment not found")
	}
	mu.Lock()
	if deleteCalls != 1 {
		mu.Unlock()
		t.Fatalf("deleteCalls = %d, want 1 (must preserve checkpoint on 404 concurrent deployment deletion)", deleteCalls)
	}
	// 5. Once scale-to-zero commits, waitForZeroRunningPods timeout preserves the checkpoint.
	scaleStatus = http.StatusOK
	prevPatchCalls := patchCalls
	podsListCalls = 0
	mu.Unlock()

	waitCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = drv.Freeze(waitCtx, GatewaySleepTarget{
		GatewayID: "gw-1", Namespace: "eks", PodName: "octogee-gateway-gw-1-p", PodUID: "uid-actual",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded waiting for zero running pods, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if patchCalls != prevPatchCalls+1 || podsListCalls == 0 {
		t.Fatalf("expected PATCH and pod-list polling to execute (patchCalls=%d prev=%d podsListCalls=%d)",
			patchCalls, prevPatchCalls, podsListCalls)
	}
	if deleteCalls != 1 {
		t.Fatalf("deleteCalls = %d, want 1 (must preserve checkpoint after scale-to-zero committed)", deleteCalls)
	}
}
