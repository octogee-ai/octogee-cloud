package sleepdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type fakeEdgeRoundTripper struct {
	mu           sync.Mutex
	calls        int
	failAttempts int
	seenURLs     []string
}

func (f *fakeEdgeRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls++
	attempt := f.calls
	f.seenURLs = append(f.seenURLs, r.URL.String())
	failAttempts := f.failAttempts
	f.mu.Unlock()

	if attempt <= failAttempts {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Body:       io.NopCloser(strings.NewReader("warming")),
			Header:     make(http.Header),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("ok")),
		Header:     make(http.Header),
	}, nil
}

type handlerRoundTripper struct {
	handler http.Handler
}

func (h handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func newFakeKubeClient(t *testing.T, handler http.Handler, ns string) *kube.Client {
	t.Helper()
	tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", handlerRoundTripper{handler: handler}, nil)
	if err != nil {
		t.Fatalf("NewRoundTripperTransport: %v", err)
	}
	return kube.NewClient(ns, tr)
}

func newTestKubeClient(t *testing.T, serverURL, ns string) *kube.Client {
	t.Helper()
	tr, err := kube.NewRoundTripperTransport(serverURL, "test-token", nil, nil)
	if err != nil {
		t.Fatalf("NewRoundTripperTransport: %v", err)
	}
	return kube.NewClient(ns, tr)
}

func writeJSONResp(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func applyFakeTriggerPatch(w http.ResponseWriter, r *http.Request, trig map[string]any, rev *int) bool {
	if trig == nil {
		w.WriteHeader(http.StatusNotFound)
		return false
	}
	var patch map[string]any
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	pMeta, _ := patch["metadata"].(map[string]any)
	tMeta, _ := trig["metadata"].(map[string]any)
	if pMeta["resourceVersion"] != tMeta["resourceVersion"] {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
		return false
	}
	if pUID, _ := pMeta["uid"].(string); pUID != "" && pUID != tMeta["uid"] {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
		return false
	}
	ann, _ := tMeta["annotations"].(map[string]any)
	if ann == nil {
		ann = map[string]any{}
		tMeta["annotations"] = ann
	}
	if pAnn, ok := pMeta["annotations"].(map[string]any); ok {
		for k, v := range pAnn {
			ann[k] = v
		}
	}
	*rev++
	tMeta["resourceVersion"] = fmt.Sprintf("trig-rv-%d", *rev)
	writeJSONResp(w, http.StatusOK, trig)
	return true
}

func checkFakeTriggerDeletePreconditions(w http.ResponseWriter, r *http.Request, trig map[string]any) bool {
	if r.Body == nil {
		return true
	}
	var opts struct {
		PropagationPolicy string `json:"propagationPolicy"`
		Preconditions     *struct {
			UID             string `json:"uid"`
			ResourceVersion string `json:"resourceVersion"`
		} `json:"preconditions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&opts); err != nil && !errors.Is(err, io.EOF) {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	if opts.Preconditions != nil && trig != nil {
		tMeta, _ := trig["metadata"].(map[string]any)
		if (opts.Preconditions.UID != "" && opts.Preconditions.UID != tMeta["uid"]) ||
			(opts.Preconditions.ResourceVersion != "" && opts.Preconditions.ResourceVersion != tMeta["resourceVersion"]) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
			return false
		}
	}
	return true
}

func TestGKEPodSnapshotFreezeAndRestoreHappyPath(t *testing.T) {
	var mu sync.Mutex
	var createdTrigger map[string]any
	var triggerPolls, triggerRev int
	var snapPolls int
	var podListPolls int
	var deploymentPatches []map[string]any
	replicas := 1
	restoredNode := "gke-n2-spot-node-1"

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
			if err := json.NewDecoder(r.Body).Decode(&createdTrigger); err != nil {
				t.Errorf("decode trigger: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			triggerRev = 1
			createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-starter-42"
			createdTrigger["metadata"].(map[string]any)["resourceVersion"] = "trig-rv-1"
			writeJSONResp(w, http.StatusCreated, createdTrigger)

		case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-starter-1-e42":
			applyFakeTriggerPatch(w, r, createdTrigger, &triggerRev)

		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-starter-1-e42":
			if createdTrigger == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			triggerPolls++
			status := map[string]any{}
			if triggerPolls >= 2 {
				status["snapshotCreated"] = map[string]any{"name": "ps-gw-starter-1-42"}
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"apiVersion": "podsnapshot.gke.io/v1",
				"kind":       "PodSnapshotManualTrigger",
				"metadata":   createdTrigger["metadata"],
				"spec":       createdTrigger["spec"],
				"status":     status,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-starter-1-42":
			snapPolls++
			writeJSONResp(w, http.StatusOK, map[string]any{
				"apiVersion": "podsnapshot.gke.io/v1",
				"kind":       "PodSnapshot",
				"metadata":   map[string]any{"name": "ps-gw-starter-1-42", "namespace": "prod"},
				"status": map[string]any{
					"ready":     snapPolls >= 2,
					"nodeName":  "gke-n2-spot-node-1",
					"sizeBytes": 128000000,
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots":
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})

		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-starter-1":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{
					"name":            "octogee-gateway-gw-starter-1",
					"uid":             "dep-starter-1",
					"resourceVersion": "1001",
				},
				"spec": map[string]any{"replicas": replicas},
			})

		case serveOwnedReplicaSet(w, r, "gw-starter-1", "dep-starter-1"):

		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-starter-1":
			var patch map[string]any
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				t.Errorf("decode deployment patch: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			deploymentPatches = append(deploymentPatches, patch)
			if spec, ok := patch["spec"].(map[string]any); ok {
				if rep, ok := spec["replicas"].(float64); ok {
					replicas = int(rep)
					podListPolls = 0
				}
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-starter-1"}})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			if len(deploymentPatches) == 0 {
				// Pre-freeze pod discovery / pre-scale workload re-inspection.
				pod := testOwnedPod(testReadyPodItem("octogee-gateway-gw-starter-1-abc", "uid-old", "10.4.2.10"), "gw-starter-1")
				pod["spec"] = map[string]any{"nodeName": "gke-n2-spot-node-1"}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
				return
			}
			podListPolls++
			if replicas == 0 {
				if podListPolls == 1 {
					// First poll: pod still terminating/running.
					writeJSONResp(w, http.StatusOK, map[string]any{
						"items": []any{
							map[string]any{
								"metadata": map[string]any{"name": "octogee-gateway-gw-starter-1-abc", "uid": "uid-old"},
								"status":   map[string]any{"phase": "Running"},
							},
						},
					})
					return
				}
				// Second poll: stopped pod (Succeeded) / 0 running pods.
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-starter-1-abc", "uid": "uid-old"},
							"status":   map[string]any{"phase": "Succeeded"},
						},
					},
				})
				return
			}
			// Restore scale 0 -> 1: first poll Pending, second poll Running + Ready + PodIP.
			if podListPolls == 1 {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-starter-1-new", "uid": "uid-new"},
							"spec":     map[string]any{"nodeName": restoredNode},
							"status":   map[string]any{"phase": "Pending"},
						},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-starter-1-new", "uid": "uid-new"},
						"spec":     map[string]any{"nodeName": restoredNode},
						"status": map[string]any{
							"phase": "Running",
							"podIP": "10.4.2.19",
							"conditions": []any{
								map[string]any{"type": "Ready", "status": "True"},
							},
						},
					},
				},
			})

		default:
			t.Errorf("unexpected K8s request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	edgeRT := &fakeEdgeRoundTripper{failAttempts: 1}
	nowVal := time.UnixMilli(1798216000000)
	drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client:            newFakeKubeClient(t, k8sHandler, "prod"),
		StorageConfigName: "octogee-gateway-snapshots",
		HTTPClient:        &http.Client{Transport: edgeRT},
		PollInterval:      2 * time.Millisecond,
		Now: func() time.Time {
			nowVal = nowVal.Add(50 * time.Millisecond)
			return nowVal
		},
	})
	if err != nil {
		t.Fatalf("NewGKEPodSnapshotDriver: %v", err)
	}
	if drv.Name() != GKEPodSnapshotDriverName {
		t.Fatalf("Name() = %q, want %q", drv.Name(), GKEPodSnapshotDriverName)
	}

	target := GatewaySleepTarget{
		GatewayID:   "gw-starter-1",
		Namespace:   "prod",
		PodName:     "octogee-gateway-gw-starter-1-abc",
		Release:     7,
		PayloadHash: "sha256:abc123",
		SleepEpoch:  42,
		WakeMode:    "snapshot",
	}

	ref, err := drv.Freeze(context.Background(), target)
	if err != nil {
		t.Fatalf("Freeze err = %v", err)
	}
	if ref.Driver != GKEPodSnapshotDriverName || ref.ID != "ps-gw-starter-1-42" ||
		ref.PayloadHash != "sha256:abc123" || ref.Release != 7 ||
		ref.NodeHint != "gke-n2-spot-node-1" || ref.SizeBytes != 128000000 {
		t.Fatalf("unexpected SnapshotRef: %+v", ref)
	}
	spec, _ := createdTrigger["spec"].(map[string]any)
	if spec["targetPod"] != "octogee-gateway-gw-starter-1-abc" {
		t.Fatalf("trigger targetPod = %v, want octogee-gateway-gw-starter-1-abc", spec["targetPod"])
	}

	// Restore with matching ref should annotate podsnapshot.gke.io/ps-name and scale to 1.
	wakeRes, err := drv.Restore(context.Background(), target, ref)
	if err != nil {
		t.Fatalf("Restore err = %v", err)
	}
	if wakeRes.Origin != "http://10.4.2.19:3001" || wakeRes.PodName != "octogee-gateway-gw-starter-1-new" ||
		wakeRes.PodUID != "uid-new" || wakeRes.CacheTier != "warm" {
		t.Fatalf("unexpected WakeResult: %+v", wakeRes)
	}
	if len(edgeRT.seenURLs) != 2 || edgeRT.seenURLs[0] != "http://10.4.2.19:3001/health" {
		t.Fatalf("edge health URLs = %v, want 2 checks to http://10.4.2.19:3001/health", edgeRT.seenURLs)
	}

	// Verify scale-to-0 patch bound to inspected Deployment UID & resourceVersion
	// atomically cleared stale ps-name annotation while scaling to 0, and restore
	// patch carried ps-name annotation without a post-wake clearing rollout.
	if len(deploymentPatches) != 2 {
		t.Fatalf("deploymentPatches len = %d, want 2", len(deploymentPatches))
	}
	scaleMeta, _ := deploymentPatches[0]["metadata"].(map[string]any)
	if scaleMeta["uid"] != "dep-starter-1" || scaleMeta["resourceVersion"] != "1001" {
		t.Fatalf("scale-to-0 patch metadata = %v, want uid=dep-starter-1 resourceVersion=1001", scaleMeta)
	}
	scaleSpec := deploymentPatches[0]["spec"].(map[string]any)
	scaleAnn := scaleSpec["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if val, exists := scaleAnn[GKEPodSnapshotAnnotation]; !exists || val != nil {
		t.Fatalf("scale-to-0 patch should clear ps-name annotation while scaled down, got (%v, exists=%v)", val, exists)
	}
	restoreSpec := deploymentPatches[1]["spec"].(map[string]any)
	tmpl := restoreSpec["template"].(map[string]any)
	meta := tmpl["metadata"].(map[string]any)
	ann := meta["annotations"].(map[string]any)
	if ann[GKEPodSnapshotAnnotation] != "ps-gw-starter-1-42" {
		t.Fatalf("restore annotation = %v, want ps-gw-starter-1-42", ann[GKEPodSnapshotAnnotation])
	}

	// Cross-node snapshot restore reports gcs_stream cache tier.
	mu.Lock()
	restoredNode = "gke-n2-spot-node-2"
	mu.Unlock()
	wakeCross, err := drv.Restore(context.Background(), target, ref)
	if err != nil {
		t.Fatalf("cross-node Restore err = %v", err)
	}
	if wakeCross.CacheTier != "gcs_stream" {
		t.Fatalf("cross-node CacheTier = %q, want gcs_stream", wakeCross.CacheTier)
	}
}

func TestGKEPodSnapshotRestoreColdFallbackClearsAnnotation(t *testing.T) {
	cases := []struct {
		name     string
		target   GatewaySleepTarget
		ref      SnapshotRef
		wantTier string
	}{
		{
			name: "empty snapshot id cold_boot",
			target: GatewaySleepTarget{
				GatewayID: "gw-1", Namespace: "prod", Release: 5, PayloadHash: "h1", WakeMode: "snapshot",
			},
			ref:      SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "", Release: 5, PayloadHash: "h1"},
			wantTier: "cold_boot",
		},
		{
			name: "payload hash mismatch triggers cold_upgrade",
			target: GatewaySleepTarget{
				GatewayID: "gw-1", Namespace: "prod", Release: 5, PayloadHash: "h-new", WakeMode: "snapshot",
			},
			ref:      SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-1", Release: 5, PayloadHash: "h-old"},
			wantTier: "cold_upgrade",
		},
		{
			name: "release mismatch triggers cold_upgrade",
			target: GatewaySleepTarget{
				GatewayID: "gw-1", Namespace: "prod", Release: 6, PayloadHash: "h1", WakeMode: "snapshot",
			},
			ref:      SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-1", Release: 5, PayloadHash: "h1"},
			wantTier: "cold_upgrade",
		},
		{
			name: "explicit cold_upgrade wakeMode clears annotation even when ref matches",
			target: GatewaySleepTarget{
				GatewayID: "gw-1", Namespace: "prod", Release: 5, PayloadHash: "h1", WakeMode: "cold_upgrade",
			},
			ref:      SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-1", Release: 5, PayloadHash: "h1"},
			wantTier: "cold_upgrade",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPatchRaw []byte
			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-1":
					gotPatchRaw, _ = io.ReadAll(r.Body)
					writeJSONResp(w, http.StatusOK, map[string]any{})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
					writeJSONResp(w, http.StatusOK, map[string]any{
						"items": []any{
							map[string]any{
								"metadata": map[string]any{"name": "octogee-gateway-gw-1-cold", "uid": "uid-cold"},
								"status": map[string]any{
									"phase":      "Running",
									"podIP":      "10.4.2.55",
									"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
								},
							},
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
				Client:       newFakeKubeClient(t, k8sHandler, "prod"),
				HTTPClient:   &http.Client{Transport: &fakeEdgeRoundTripper{}},
				PollInterval: 2 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}

			res, err := drv.Restore(context.Background(), tc.target, tc.ref)
			if err != nil {
				t.Fatalf("Restore err = %v", err)
			}
			if res.CacheTier != tc.wantTier {
				t.Fatalf("CacheTier = %q, want %q", res.CacheTier, tc.wantTier)
			}
			// JSON merge patch MUST explicitly set annotation key to null to clear it.
			if !strings.Contains(string(gotPatchRaw), `"podsnapshot.gke.io/ps-name":null`) {
				t.Fatalf("deployment patch did not clear ps-name annotation: %s", string(gotPatchRaw))
			}
		})
	}
}

func TestGKEPodSnapshotFreezeIdempotentTriggerAndTimeout(t *testing.T) {
	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-1-xyz", "uid": "uid-xyz"},
						"status":   map[string]any{"phase": "Running"},
					},
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/podsnapshotmanualtriggers"):
			writeJSONResp(w, http.StatusConflict, map[string]any{"reason": "AlreadyExists", "message": "already exists"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/podsnapshotmanualtriggers/"):
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{
					"name":        "snap-gw-1-e3",
					"uid":         "trig-uid-e3",
					"labels":      map[string]any{"gateway-id": "gw-1", "octogee.ai/sleep-epoch": "3"},
					"annotations": map[string]any{annotationSourcePodUID: "uid-xyz"},
				},
				"spec":   map[string]any{"targetPod": "octogee-gateway-gw-1-xyz"},
				"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-slow"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/podsnapshots/ps-slow"):
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "ps-slow"},
				"status":   map[string]any{"ready": false},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client:       newFakeKubeClient(t, k8sHandler, "prod"),
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()

	_, err = drv.Freeze(ctx, GatewaySleepTarget{
		GatewayID:  "gw-1",
		Namespace:  "prod",
		PodName:    "octogee-gateway-gw-1-xyz",
		SleepEpoch: 3,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for PodSnapshot ready") {
		t.Fatalf("Freeze err = %v, want timeout waiting for PodSnapshot ready", err)
	}
}

func TestGKEPodSnapshotDeleteSnapshotIdempotentAndFailsClosed(t *testing.T) {
	var mu sync.Mutex
	var deletedPaths []string
	statusByPath := map[string]int{
		"/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":                 http.StatusOK,
		"/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5": http.StatusNotFound,
	}

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			deletedPaths = append(deletedPaths, r.URL.Path)
			code := statusByPath[r.URL.Path]
			if code == 0 {
				code = http.StatusNotFound
			}
			w.WriteHeader(code)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client: newFakeKubeClient(t, k8sHandler, "prod"),
	})
	if err != nil {
		t.Fatal(err)
	}

	target := GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5}
	ref := SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"}

	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("DeleteSnapshot err = %v, want nil (404 treated as idempotent)", err)
	}
	if len(deletedPaths) != 2 {
		t.Fatalf("deletedPaths = %v, want 2 deletes", deletedPaths)
	}

	// 500 Internal Server Error must fail closed.
	mu.Lock()
	statusByPath["/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5"] = http.StatusInternalServerError
	mu.Unlock()

	if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
		t.Fatal("expected DeleteSnapshot to fail closed on HTTP 500")
	}
}

func TestGKEPodSnapshotFreezePodUIDFenceAndScaleFailureCleanup(t *testing.T) {
	t.Run("rejects PodUID mismatch before creating trigger", func(t *testing.T) {
		var triggerCreated bool
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-1-abc", "uid": "uid-actual"},
							"status":   map[string]any{"phase": "Running"},
						},
					},
				})
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "podsnapshotmanualtriggers"):
				triggerCreated = true
				w.WriteHeader(http.StatusCreated)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:       newFakeKubeClient(t, k8sHandler, "prod"),
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-1", Namespace: "prod", PodName: "octogee-gateway-gw-1-abc", PodUID: "uid-expected", SleepEpoch: 7,
		})
		if err == nil || !strings.Contains(err.Error(), "UID mismatch") {
			t.Fatalf("Freeze err = %v, want UID mismatch error", err)
		}
		if triggerCreated {
			t.Fatal("PodSnapshotManualTrigger must not be created on PodUID mismatch")
		}
	})

	t.Run("rejects rollout when competing ready replacement pod exists regardless of order or preferredPodName", func(t *testing.T) {
		unreadyExpected := map[string]any{
			"metadata": map[string]any{"name": "octogee-gateway-gw-roll-old", "uid": "uid-expected"},
			"status":   map[string]any{"phase": "Running", "podIP": "10.4.2.10"},
		}
		readyExpected := map[string]any{
			"metadata": map[string]any{"name": "octogee-gateway-gw-roll-old", "uid": "uid-expected"},
			"status": map[string]any{
				"phase":      "Running",
				"podIP":      "10.4.2.10",
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			},
		}
		readyOther := map[string]any{
			"metadata": map[string]any{"name": "octogee-gateway-gw-roll-new", "uid": "uid-other"},
			"status": map[string]any{
				"phase":      "Running",
				"podIP":      "10.4.2.11",
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			},
		}

		for _, tc := range []struct {
			name    string
			podName string
			items   []any
		}{
			{"unready-expected then ready-other", "", []any{unreadyExpected, readyOther}},
			{"ready-other then unready-expected", "", []any{readyOther, unreadyExpected}},
			{"both ready expected-first", "", []any{readyExpected, readyOther}},
			{"both ready replacement-first", "", []any{readyOther, readyExpected}},
			{"preferredPodName+expectedUID with competing ready replacement", "octogee-gateway-gw-roll-old", []any{readyExpected, readyOther}},
			{"preferredPodName+expectedUID replacement-first", "octogee-gateway-gw-roll-old", []any{readyOther, readyExpected}},
			{"preferredPodName+expectedUID unready-expected with competing ready replacement", "octogee-gateway-gw-roll-old", []any{unreadyExpected, readyOther}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var triggerCreated bool
				k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
						writeJSONResp(w, http.StatusOK, map[string]any{"items": tc.items})
					case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "podsnapshotmanualtriggers"):
						triggerCreated = true
						w.WriteHeader(http.StatusCreated)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
					Client:       newFakeKubeClient(t, k8sHandler, "prod"),
					PollInterval: 2 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
					GatewayID: "gw-roll", Namespace: "prod", PodName: tc.podName, PodUID: "uid-expected", SleepEpoch: 8,
				})
				if err == nil || !strings.Contains(err.Error(), "rollout in progress") {
					t.Fatalf("Freeze err = %v, want rollout fencing error", err)
				}
				if triggerCreated {
					t.Fatal("PodSnapshotManualTrigger must not be created when another ready pod is serving")
				}
			})
		}

		for _, tc := range []struct {
			name    string
			podName string
			items   []any
		}{
			{"preferredPodName without UID rejects competing ready pod", "octogee-gateway-gw-roll-old", []any{readyOther, unreadyExpected}},
			{"neither name nor UID rejects two competing ready pods", "", []any{readyExpected, readyOther}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var triggerCreated bool
				k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
						writeJSONResp(w, http.StatusOK, map[string]any{"items": tc.items})
					case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "podsnapshotmanualtriggers"):
						triggerCreated = true
						w.WriteHeader(http.StatusCreated)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
					Client:       newFakeKubeClient(t, k8sHandler, "prod"),
					PollInterval: 2 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				_, err = drv.Freeze(ctx, GatewaySleepTarget{
					GatewayID: "gw-roll", Namespace: "prod", PodName: tc.podName, SleepEpoch: 8,
				})
				if err == nil || !strings.Contains(err.Error(), "rollout in progress") {
					t.Fatalf("Freeze err = %v, want rollout fencing error", err)
				}
				if triggerCreated {
					t.Fatal("PodSnapshotManualTrigger must not be created during rollout")
				}
			})
		}
	})

	t.Run("preserves ready snapshot and invalidates trigger on deterministic 4xx scale rejection", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		var createdTrigger map[string]any
		triggerRev := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-2", "dep-gw-2"):
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						testOwnedPod(map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-2-abc", "uid": "uid-2"},
							"status":   map[string]any{"phase": "Running"},
						}, "gw-2"),
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				triggerRev = 1
				createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-gw-2-e9"
				createdTrigger["metadata"].(map[string]any)["resourceVersion"] = "trig-rv-1"
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-2-e9":
				applyFakeTriggerPatch(w, r, createdTrigger, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-2-e9":
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": createdTrigger["metadata"],
					"spec":     createdTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-2-9"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-2-9":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"ready": true},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-2", "uid": "dep-gw-2", "resourceVersion": "2001"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("forbidden"))
			case r.Method == http.MethodDelete:
				if !checkFakeTriggerDeletePreconditions(w, r, createdTrigger) {
					return
				}
				deleted = append(deleted, r.URL.Path+"?"+r.URL.RawQuery)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:       newFakeKubeClient(t, k8sHandler, "prod"),
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-2", Namespace: "prod", PodName: "octogee-gateway-gw-2-abc", PodUID: "uid-2", SleepEpoch: 9,
		})
		if err == nil {
			t.Fatal("expected Freeze to fail on 403 scale rejection")
		}
		mu.Lock()
		defer mu.Unlock()
		wantTrig := podSnapshotTriggerPath("prod", manualTriggerName("gw-2", 9)) + "?propagationPolicy=Orphan"
		if len(deleted) != 1 || deleted[0] != wantTrig {
			t.Fatalf("expected only trigger deleted with propagationPolicy=Orphan, got deleted=%v want [%s]", deleted, wantTrig)
		}
	})

	t.Run("preserves ready snapshot on ambiguous/timed-out scale error even if GET still sees replicas=1", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		var createdTrigger map[string]any
		triggerRev := 0
		// Server still reports replicas=1 when client times out (simulating a delayed
		// PATCH that commits at the API server moments later).
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-2b", "dep-gw-2b"):
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						testOwnedPod(map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-2b-abc", "uid": "uid-2b"},
							"status":   map[string]any{"phase": "Running"},
						}, "gw-2b"),
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				triggerRev = 1
				createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-gw-2b-e11"
				createdTrigger["metadata"].(map[string]any)["resourceVersion"] = "trig-rv-1"
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-2b-e11":
				applyFakeTriggerPatch(w, r, createdTrigger, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-2b-e11":
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": createdTrigger["metadata"],
					"spec":     createdTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-2b-11"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-2b-11":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"ready": true},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2b":
				w.WriteHeader(http.StatusGatewayTimeout)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2b":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-2b", "uid": "dep-gw-2b", "resourceVersion": "2002"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodDelete:
				deleted = append(deleted, r.URL.Path)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:       newFakeKubeClient(t, k8sHandler, "prod"),
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-2b", Namespace: "prod", PodName: "octogee-gateway-gw-2b-abc", PodUID: "uid-2b", SleepEpoch: 11,
		})
		if err == nil {
			t.Fatal("expected Freeze to fail on ambiguous 504 scale error")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deleted) != 0 {
			t.Fatalf("expected snapshot preserved on ambiguous 504 scale error, but deleted %v", deleted)
		}
	})

	newSnapshotFreezeHandler := func(gwID, snapName string, epoch int64, patchStatus int, patchReached *bool, deleted *[]string, mu *sync.Mutex) http.HandlerFunc {
		trigPath := podSnapshotTriggerPath("prod", manualTriggerName(gwID, epoch))
		depPath := "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-" + gwID
		var createdTrigger map[string]any
		triggerRev := 0
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, gwID, "dep-"+gwID):
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID + "-abc", "uid": "uid-" + gwID}, "status": map[string]any{"phase": "Running"}}, gwID),
				}})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				triggerRev = 1
				createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-" + gwID
				createdTrigger["metadata"].(map[string]any)["resourceVersion"] = "trig-rv-1"
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodPatch && r.URL.Path == trigPath:
				applyFakeTriggerPatch(w, r, createdTrigger, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == trigPath:
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": createdTrigger["metadata"],
					"spec":     createdTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": snapName}},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", snapName):
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
			case r.Method == http.MethodPatch && r.URL.Path == depPath:
				if patchReached != nil {
					*patchReached = true
				}
				if patchStatus == http.StatusOK {
					writeJSONResp(w, http.StatusOK, map[string]any{})
				} else {
					w.WriteHeader(patchStatus)
				}
			case r.Method == http.MethodGet && r.URL.Path == depPath:
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID, "uid": "dep-" + gwID, "resourceVersion": "2003"}, "spec": map[string]any{"replicas": 1}})
			case r.Method == http.MethodDelete:
				*deleted = append(*deleted, r.URL.Path)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}

	t.Run("preserves ready snapshot on 404 concurrent Deployment deletion", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		patchReached := false
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:       newFakeKubeClient(t, newSnapshotFreezeHandler("gw-404", "ps-gw-404-12", 12, http.StatusNotFound, &patchReached, &deleted, &mu), "prod"),
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = drv.Freeze(context.Background(), GatewaySleepTarget{GatewayID: "gw-404", Namespace: "prod", PodName: "octogee-gateway-gw-404-abc", PodUID: "uid-gw-404", SleepEpoch: 12})
		if err == nil || !kube.IsNotFoundError(err) {
			t.Fatalf("Freeze err = %v, want Kubernetes 404 NotFound error", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !patchReached || len(deleted) != 0 {
			t.Fatalf("patchReached=%v deleted=%v, want true and empty", patchReached, deleted)
		}
	})

	t.Run("preserves ready snapshot when waitForZeroRunningPods times out after scale-to-zero", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:       newFakeKubeClient(t, newSnapshotFreezeHandler("gw-3", "ps-gw-3-10", 10, http.StatusOK, nil, &deleted, &mu), "prod"),
			PollInterval: 5 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if _, err := drv.Freeze(ctx, GatewaySleepTarget{GatewayID: "gw-3", Namespace: "prod", PodName: "octogee-gateway-gw-3-abc", PodUID: "uid-gw-3", SleepEpoch: 10}); err == nil {
			t.Fatal("expected Freeze timeout waiting for zero running pods")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deleted) != 0 {
			t.Fatalf("expected snapshot preserved after scale-to-zero, deleted %v", deleted)
		}
	})
}

func testReadyPodItem(name, uid, ip string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "uid": uid},
		"status":   map[string]any{"phase": "Running", "podIP": ip, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}
}

func testOwnedPod(item map[string]any, gwID string) map[string]any {
	meta := item["metadata"].(map[string]any)
	meta["ownerReferences"] = []any{
		map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "ReplicaSet",
			"name":       "octogee-gateway-" + gwID + "-rs",
			"uid":        "rs-uid-" + gwID,
			"controller": true,
		},
	}
	return item
}

func serveOwnedReplicaSet(w http.ResponseWriter, r *http.Request, gwID, depUID string) bool {
	rsName := "octogee-gateway-" + gwID + "-rs"
	if r.Method != http.MethodGet || r.URL.Path != "/apis/apps/v1/namespaces/prod/replicasets/"+rsName {
		return false
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"metadata": map[string]any{
			"name": rsName,
			"uid":  "rs-uid-" + gwID,
			"ownerReferences": []any{
				map[string]any{
					"apiVersion": "apps/v1",
					"kind":       "Deployment",
					"name":       "octogee-gateway-" + gwID,
					"uid":        depUID,
					"controller": true,
				},
			},
		},
	})
	return true
}

func TestInspectGatewayWorkloadAndScaleToZero(t *testing.T) {
	var mu sync.Mutex
	depExists, depUID, depRV, replicas := true, "dep-uid-1", "1001", 1
	podRunning, podReady := true, true
	scalePatches, postPatchPodPolls := 0, 0
	depPath := "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-insp"

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case serveOwnedReplicaSet(w, r, "gw-insp", depUID):
		case r.Method == http.MethodGet && r.URL.Path == depPath:
			if !depExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-insp", "uid": depUID, "resourceVersion": depRV},
				"spec":     map[string]any{"replicas": replicas},
			})
		case r.Method == http.MethodPatch && r.URL.Path == depPath:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode patch: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			spec, _ := body["spec"].(map[string]any)
			if rep, ok := spec["replicas"].(float64); !ok || int(rep) != 0 {
				t.Errorf("unexpected scale PATCH payload: %v", body)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			meta, _ := body["metadata"].(map[string]any)
			if meta["uid"] != depUID || meta["resourceVersion"] != depRV {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
				return
			}
			scalePatches++
			if !depExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			replicas, depRV = 0, "1002"
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			if replicas == 0 && podRunning {
				postPatchPodPolls++
				if postPatchPodPolls >= 2 {
					podRunning, podReady = false, false
				}
			}
			if !podRunning {
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
				return
			}
			conds := []any{}
			if podReady {
				conds = append(conds, map[string]any{"type": "Ready", "status": "True"})
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{testOwnedPod(map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-insp-pod", "uid": "uid-insp"},
				"status":   map[string]any{"phase": "Running", "podIP": "10.4.2.50", "conditions": conds},
			}, "gw-insp")}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	client := newFakeKubeClient(t, k8sHandler, "prod")
	st, err := InspectGatewayWorkload(context.Background(), client, "prod", "gw-insp", 3001)
	if err != nil || !st.DeploymentExists || st.DeploymentUID != "dep-uid-1" || st.DeploymentResourceVersion != "1001" ||
		st.Replicas != 1 || st.ActivePods != 1 || st.IsFullyStopped() ||
		st.ReadyPod == nil || st.ReadyPod.Origin != "http://10.4.2.50:3001" || st.ReadyPod.UID != "uid-insp" {
		t.Fatalf("running status = (%+v, %v)", st, err)
	}
	if err := ScaleGatewayToZero(context.Background(), client, "prod", "gw-insp", 2*time.Millisecond); err != nil {
		t.Fatalf("ScaleGatewayToZero: %v", err)
	}
	mu.Lock()
	gotPostPatchPolls := postPatchPodPolls
	mu.Unlock()
	if gotPostPatchPolls < 2 {
		t.Fatalf("postPatchPodPolls = %d, want >= 2", gotPostPatchPolls)
	}
	if st, err = InspectGatewayWorkload(context.Background(), client, "prod", "gw-insp", 3001); err != nil || !st.IsFullyStopped() || st.ReadyPod != nil || scalePatches != 1 {
		t.Fatalf("stopped status = (%+v, %v) patches=%d", st, err, scalePatches)
	}

	t.Run("ScaleGatewayToZeroBound rejects replaced Deployment with 409 Conflict", func(t *testing.T) {
		var rMu sync.Mutex
		currentUID, currentRV, currentReplicas, patchCalls := "dep-uid-new", "2002", 1, 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			if r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-repl" {
				patchCalls++
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				meta, _ := body["metadata"].(map[string]any)
				if meta["uid"] != currentUID || meta["resourceVersion"] != currentRV {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
					return
				}
				currentReplicas = 0
				writeJSONResp(w, http.StatusOK, map[string]any{})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		err := ScaleGatewayToZeroBound(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-repl", 2*time.Millisecond, "dep-uid-old", "2001")
		if err == nil || !kube.IsConflictError(err) || patchCalls != 1 || currentReplicas != 1 {
			t.Fatalf("ScaleGatewayToZeroBound = %v patches=%d rep=%d", err, patchCalls, currentReplicas)
		}
	})

	mu.Lock()
	depExists = false
	mu.Unlock()
	if err := ScaleGatewayToZero(context.Background(), client, "prod", "gw-insp", 2*time.Millisecond); err != nil {
		t.Fatalf("ScaleGatewayToZero on missing deployment: %v", err)
	}
	if st, err = InspectGatewayWorkload(context.Background(), client, "prod", "gw-insp", 3001); err != nil || !st.IsFullyStopped() || st.DeploymentExists {
		t.Fatalf("missing deployment status = (%+v, %v)", st, err)
	}

	t.Run("recheck Deployment catches concurrent scale-up after initial replicas=0", func(t *testing.T) {
		var rMu sync.Mutex
		depGets, simReplicas, simRV, podListed, getAfterPodList := 0, 0, "3001", false, false
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			switch r.URL.Path {
			case "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-race-up":
				depGets++
				if podListed {
					getAfterPodList = true
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-race-up", "uid": "uid-race-up", "resourceVersion": simRV}, "spec": map[string]any{"replicas": simReplicas}})
			case "/api/v1/namespaces/prod/pods":
				podListed, simReplicas, simRV = true, 1, "3002"
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		raceSt, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-race-up", 3001)
		if err != nil || raceSt.IsFullyStopped() || !raceSt.DeploymentExists || raceSt.Replicas != 1 || depGets < 2 || !podListed || !getAfterPodList {
			t.Fatalf("concurrent scale-up = (%+v, %v) depGets=%d podListed=%v after=%v", raceSt, err, depGets, podListed, getAfterPodList)
		}
	})

	t.Run("recheck Deployment RV change after scale-up then scale-down repeats inspection and catches started pod", func(t *testing.T) {
		var rMu sync.Mutex
		podLists, simRV := 0, "4001"
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			switch r.URL.Path {
			case "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-bounce":
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-bounce", "uid": "uid-bounce", "resourceVersion": simRV}, "spec": map[string]any{"replicas": 0}})
			case "/api/v1/namespaces/prod/pods":
				podLists++
				if podLists == 1 {
					simRV = "4003"
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-bounce-pod", "uid": "uid-bounce-pod"}, "status": map[string]any{"phase": "Running", "podIP": "10.4.2.90"}}}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		bounceSt, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-bounce", 3001)
		if err != nil || bounceSt.IsFullyStopped() || bounceSt.ActivePods != 1 || podLists != 2 {
			t.Fatalf("scale-bounce = (%+v, %v) podLists=%d", bounceSt, err, podLists)
		}
	})

	oldReady := testReadyPodItem("octogee-gateway-gw-roll-old", "uid-old", "10.4.2.51")
	newReady := testReadyPodItem("octogee-gateway-gw-roll-new", "uid-new", "10.4.2.52")
	for _, tc := range []struct {
		name  string
		items []any
	}{{"old-then-new", []any{oldReady, newReady}}, {"new-then-old", []any{newReady, oldReady}}} {
		t.Run("ambiguous rollout "+tc.name, func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-roll":
					writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-roll"}, "spec": map[string]any{"replicas": 1}})
				case "/api/v1/namespaces/prod/pods":
					writeJSONResp(w, http.StatusOK, map[string]any{"items": tc.items})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			rollSt, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-roll", 3001)
			if err != nil || !rollSt.AmbiguousRollout || rollSt.ReadyPod != nil || rollSt.ActivePod != nil || rollSt.ActivePods != 2 || rollSt.IsFullyStopped() {
				t.Fatalf("ambiguous rollout = (%+v, %v)", rollSt, err)
			}
		})
	}

	t.Run("Deployment replaced during live pod LIST repeats inspection and returns consistent Deployment B identity", func(t *testing.T) {
		var rMu sync.Mutex
		depUID, depRV, podLists := "dep-uid-A", "5001", 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-swap-live", depUID):
			case r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-swap-live":
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-swap-live", "uid": depUID, "resourceVersion": depRV}, "spec": map[string]any{"replicas": 1}})
			case r.URL.Path == "/api/v1/namespaces/prod/pods":
				podLists++
				if podLists == 1 {
					depUID, depRV = "dep-uid-B", "5002"
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{testOwnedPod(testReadyPodItem("octogee-gateway-gw-swap-live-pod-b", "uid-pod-b", "10.4.2.95"), "gw-swap-live")}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		swapSt, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-swap-live", 3001)
		if err != nil || swapSt.DeploymentUID != "dep-uid-B" || swapSt.DeploymentResourceVersion != "5002" || swapSt.ReadyPod == nil || swapSt.ReadyPod.UID != "uid-pod-b" || podLists != 2 {
			t.Fatalf("live replacement = (%+v, %v) podLists=%d", swapSt, err, podLists)
		}
	})

	t.Run("orphan pod with no ownerReferences is flagged ambiguous against Deployment", func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-orphan":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-orphan", "uid": "dep-uid-orphan", "resourceVersion": "6100"},
					"spec":     map[string]any{"replicas": 1},
				})
			case "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testReadyPodItem("octogee-gateway-gw-orphan-pod", "uid-orphan", "10.4.2.98"),
				}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		st, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-orphan", 3001)
		if err != nil {
			t.Fatalf("InspectGatewayWorkload err = %v", err)
		}
		if !st.AmbiguousRollout || st.ReadyPod != nil || st.ActivePod != nil {
			t.Fatalf("expected orphan pod flagged AmbiguousRollout=true ReadyPod=nil ActivePod=nil, got %+v", st)
		}
	})

	t.Run("Ready pod owned by old ReplicaSet or missing ReplicaSet is flagged ambiguous against replacement Deployment", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			rsName        string
			rsUID         string
			rsOwnerDepUID string
			rsFound       bool
			wantAmbiguous bool
		}{
			{
				name:          "stale RS owned by old Deployment UID",
				rsName:        "octogee-gateway-gw-own-oldrs",
				rsUID:         "rs-uid-old",
				rsOwnerDepUID: "dep-uid-old",
				rsFound:       true,
				wantAmbiguous: true,
			},
			{
				name:          "owning RS deleted (404)",
				rsName:        "octogee-gateway-gw-own-gone",
				rsUID:         "rs-uid-gone",
				rsFound:       false,
				wantAmbiguous: true,
			},
			{
				name:          "matching RS owned by current Deployment UID",
				rsName:        "octogee-gateway-gw-own-newrs",
				rsUID:         "rs-uid-new",
				rsOwnerDepUID: "dep-uid-new",
				rsFound:       true,
				wantAmbiguous: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-own":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "resourceVersion": "6001"},
							"spec":     map[string]any{"replicas": 1},
						})
					case "/api/v1/namespaces/prod/pods":
						pod := testReadyPodItem("octogee-gateway-gw-own-pod", "uid-pod-own", "10.4.2.96")
						pod["metadata"].(map[string]any)["ownerReferences"] = []any{
							map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": tc.rsName, "uid": tc.rsUID, "controller": true},
						}
						writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
					case "/apis/apps/v1/namespaces/prod/replicasets/" + tc.rsName:
						if !tc.rsFound {
							w.WriteHeader(http.StatusNotFound)
							return
						}
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{
								"name": tc.rsName,
								"uid":  tc.rsUID,
								"ownerReferences": []any{
									map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": tc.rsOwnerDepUID, "controller": true},
								},
							},
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				ownSt, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-own", 3001)
				if err != nil {
					t.Fatalf("InspectGatewayWorkload err = %v", err)
				}
				if ownSt.AmbiguousRollout != tc.wantAmbiguous {
					t.Fatalf("AmbiguousRollout = %v, want %v (status=%+v)", ownSt.AmbiguousRollout, tc.wantAmbiguous, ownSt)
				}
				if tc.wantAmbiguous && (ownSt.ReadyPod != nil || ownSt.ActivePod != nil) {
					t.Fatalf("expected ReadyPod=nil and ActivePod=nil when ambiguous, got ready=%+v active=%+v", ownSt.ReadyPod, ownSt.ActivePod)
				}
				if !tc.wantAmbiguous && (ownSt.ReadyPod == nil || ownSt.ReadyPod.UID != "uid-pod-own") {
					t.Fatalf("expected ReadyPod uid-pod-own, got %+v", ownSt.ReadyPod)
				}
			})
		}

		for _, tc := range []struct {
			name      string
			podOwners []any
			rsOwners  []any
		}{
			{
				name: "pod controlled by StatefulSet with noncontrolling ReplicaSet ref",
				podOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-gw-own-mixed", "uid": "rs-uid-mixed", "controller": false},
					map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "other-sts", "uid": "sts-uid-1", "controller": true},
				},
				rsOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "controller": true},
				},
			},
			{
				name: "pod with only noncontrolling ReplicaSet ref",
				podOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-gw-own-mixed", "uid": "rs-uid-mixed", "controller": false},
				},
				rsOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "controller": true},
				},
			},
			{
				name: "ReplicaSet with noncontrolling Deployment ref",
				podOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-gw-own-mixed", "uid": "rs-uid-mixed", "controller": true},
				},
				rsOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "controller": false},
				},
			},
			{
				name: "pod with blank ReplicaSet owner UID",
				podOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-gw-own-mixed", "uid": "", "controller": true},
				},
				rsOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "controller": true},
				},
			},
			{
				name: "pod with whitespace-padded ReplicaSet owner UID",
				podOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-gw-own-mixed", "uid": " rs-uid-mixed ", "controller": true},
				},
				rsOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "controller": true},
				},
			},
			{
				name: "ReplicaSet with whitespace-padded Deployment owner UID",
				podOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-gw-own-mixed", "uid": "rs-uid-mixed", "controller": true},
				},
				rsOwners: []any{
					map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-gw-own", "uid": " dep-uid-new ", "controller": true},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-own":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-own", "uid": "dep-uid-new", "resourceVersion": "6001"},
							"spec":     map[string]any{"replicas": 1},
						})
					case "/api/v1/namespaces/prod/pods":
						pod := testReadyPodItem("octogee-gateway-gw-own-pod", "uid-pod-mixed", "10.4.2.97")
						pod["metadata"].(map[string]any)["ownerReferences"] = tc.podOwners
						writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
					case "/apis/apps/v1/namespaces/prod/replicasets/octogee-gateway-gw-own-mixed":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{
								"name":            "octogee-gateway-gw-own-mixed",
								"uid":             "rs-uid-mixed",
								"ownerReferences": tc.rsOwners,
							},
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				mixedSt, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-own", 3001)
				if err != nil {
					t.Fatalf("InspectGatewayWorkload err = %v", err)
				}
				if !mixedSt.AmbiguousRollout || mixedSt.ReadyPod != nil || mixedSt.ActivePod != nil {
					t.Fatalf("expected AmbiguousRollout=true, ReadyPod=nil, ActivePod=nil for %s, got %+v", tc.name, mixedSt)
				}
			})
		}

		t.Run("valid Ready pod alongside unowned active pod clears ReadyPod and ActivePod", func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case serveOwnedReplicaSet(w, r, "gw-own-extra", "dep-uid-extra"):
				case r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-own-extra":
					writeJSONResp(w, http.StatusOK, map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-own-extra", "uid": "dep-uid-extra", "resourceVersion": "6201"},
						"spec":     map[string]any{"replicas": 1},
					})
				case r.URL.Path == "/api/v1/namespaces/prod/pods":
					validReady := testOwnedPod(testReadyPodItem("octogee-gateway-gw-own-extra-pod-a", "uid-extra-a", "10.4.2.99"), "gw-own-extra")
					unownedPending := map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-own-extra-orphan", "uid": "uid-extra-orphan"},
						"status":   map[string]any{"phase": "Pending"},
					}
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{validReady, unownedPending}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			st, err := InspectGatewayWorkload(context.Background(), newFakeKubeClient(t, h, "prod"), "prod", "gw-own-extra", 3001)
			if err != nil {
				t.Fatalf("InspectGatewayWorkload err = %v", err)
			}
			if !st.AmbiguousRollout || st.ReadyPod != nil || st.ActivePod != nil {
				t.Fatalf("expected AmbiguousRollout=true ReadyPod=nil ActivePod=nil, got %+v", st)
			}
		})
	})
}

func TestGKEPodSnapshotFreezeTriggerFencingAndRecoveryRegressions(t *testing.T) {
	t.Run("0-pod Ready trigger is rejected when Deployment has replicas=1", func(t *testing.T) {
		triggerName := manualTriggerName("gw-wake-race", 15)
		var patches, creates int
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":        triggerName,
						"labels":      map[string]any{"gateway-id": "gw-wake-race", "octogee.ai/sleep-epoch": "15"},
						"annotations": map[string]any{annotationSourcePodUID: "uid-orig-15"},
					},
					"spec":   map[string]any{"targetPod": "octogee-gateway-gw-wake-race-pod"},
					"status": map[string]any{"snapshotName": "snap-gw-wake-race-15"},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-wake-race-15"):
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-wake-race-15"},
					"status":   map[string]any{"ready": true, "nodeName": "gke-node-1"},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-wake-race":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-wake-race", "uid": "dep-uid-wake", "resourceVersion": "7001"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
			case r.Method == http.MethodPatch:
				patches++
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodPost:
				creates++
				writeJSONResp(w, http.StatusCreated, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		_, err := drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-wake-race", Namespace: "prod", PodName: "octogee-gateway-gw-wake-race-pod", PodUID: "uid-orig-15", SleepEpoch: 15,
		})
		if err == nil || patches != 0 || creates != 0 {
			t.Fatalf("expected 0-pod recovery rejection while replicas=1, got err=%v patches=%d creates=%d", err, patches, creates)
		}
	})

	t.Run("AlreadyExists pending trigger for replaced pod A is rejected even if snapshot becomes ready", func(t *testing.T) {
		triggerName := manualTriggerName("gw-pending-repl", 16)
		var mu sync.Mutex
		postTriggerCalls, post409Gets, patches, replicas := 0, 0, 0, 1
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-pending-repl", "dep-pending-repl"):
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-pending-repl":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-pending-repl", "uid": "dep-pending-repl", "resourceVersion": "7100"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if postTriggerCalls == 0 {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				post409Gets++
				status := map[string]any{}
				if post409Gets >= 2 {
					status["snapshotCreated"] = map[string]any{"name": "snap-pod-a"}
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            triggerName,
						"uid":             "trig-uid-pod-a",
						"resourceVersion": "trig-rv-1",
						"labels":          map[string]any{"gateway-id": "gw-pending-repl", "octogee.ai/sleep-epoch": "16"},
						"annotations":     map[string]any{annotationSourcePodUID: "uid-pod-a"},
					},
					"spec":   map[string]any{"targetPod": "octogee-gateway-gw-pending-repl-a"},
					"status": status,
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-pod-a"):
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				postTriggerCalls++
				writeJSONResp(w, http.StatusConflict, map[string]any{"reason": "AlreadyExists"})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-pending-repl-b", "uid-pod-b", "10.4.2.77"), "gw-pending-repl"),
				}})
			case r.Method == http.MethodPatch:
				patches++
				replicas = 0
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := drv.Freeze(ctx, GatewaySleepTarget{
			GatewayID: "gw-pending-repl", Namespace: "prod", SleepEpoch: 16,
		})
		if err == nil || !strings.Contains(err.Error(), "does not match live pod") || patches != 0 || postTriggerCalls < 1 {
			t.Fatalf("expected AlreadyExists trigger identity mismatch error with 0 patches and postTriggerCalls>=1, got err=%v patches=%d posts=%d", err, patches, postTriggerCalls)
		}
	})

	t.Run("legacy unannotated Ready trigger accepted for pre-existing live pod and rejected for newer pod", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			podCreated  string
			wantErr     bool
			wantPatches int
		}{
			{"pre-existing pod accepted", "2026-12-26T10:00:00Z", false, 1},
			{"equal timestamp rejected", "2026-12-26T10:00:05Z", true, 0},
			{"pod created after trigger rejected", "2026-12-26T10:00:10Z", true, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				triggerName := manualTriggerName("gw-legacy", 17)
				var mu sync.Mutex
				replicas, patches := 1, 0
				triggerRV := "trig-rv-17"
				triggerAnn := map[string]any{}
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					switch {
					case serveOwnedReplicaSet(w, r, "gw-legacy", "dep-legacy"):
					case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
						meta := map[string]any{
							"name":              triggerName,
							"uid":               "trig-uid-17",
							"resourceVersion":   triggerRV,
							"creationTimestamp": "2026-12-26T10:00:05Z",
							"labels":            map[string]any{"gateway-id": "gw-legacy", "octogee.ai/sleep-epoch": "17"},
						}
						if len(triggerAnn) > 0 {
							meta["annotations"] = triggerAnn
						}
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": meta,
							"spec":     map[string]any{"targetPod": "octogee-gateway-gw-legacy-pod"},
							"status":   map[string]any{"snapshotName": "snap-gw-legacy-17"},
						})
					case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
						var body map[string]any
						_ = json.NewDecoder(r.Body).Decode(&body)
						meta, _ := body["metadata"].(map[string]any)
						if meta["resourceVersion"] != triggerRV {
							w.WriteHeader(http.StatusConflict)
							return
						}
						if ann, ok := meta["annotations"].(map[string]any); ok {
							for k, v := range ann {
								triggerAnn[k] = v
							}
						}
						triggerRV = triggerRV + "-next"
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{
								"name":              triggerName,
								"uid":               "trig-uid-17",
								"resourceVersion":   triggerRV,
								"creationTimestamp": "2026-12-26T10:00:05Z",
								"labels":            map[string]any{"gateway-id": "gw-legacy", "octogee.ai/sleep-epoch": "17"},
								"annotations":       triggerAnn,
							},
						})
					case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-legacy-17"):
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "snap-gw-legacy-17"},
							"status":   map[string]any{"ready": true, "nodeName": "gke-legacy-node"},
						})
					case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-legacy":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-legacy", "uid": "dep-legacy", "resourceVersion": "8001"},
							"spec":     map[string]any{"replicas": replicas},
						})
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
						if replicas == 0 {
							writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
							return
						}
						pod := testOwnedPod(testReadyPodItem("octogee-gateway-gw-legacy-pod", "uid-legacy-17", "10.4.2.80"), "gw-legacy")
						pod["metadata"].(map[string]any)["creationTimestamp"] = tc.podCreated
						writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
					case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-legacy":
						patches++
						replicas = 0
						writeJSONResp(w, http.StatusOK, map[string]any{})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
				ref, err := drv.Freeze(context.Background(), GatewaySleepTarget{
					GatewayID: "gw-legacy", Namespace: "prod", PodName: "octogee-gateway-gw-legacy-pod", PodUID: "uid-legacy-17", SleepEpoch: 17,
				})
				if (err != nil) != tc.wantErr || patches != tc.wantPatches {
					t.Fatalf("err=%v wantErr=%v patches=%d wantPatches=%d ref=%+v", err, tc.wantErr, patches, tc.wantPatches, ref)
				}
				if !tc.wantErr && (ref.ID != "snap-gw-legacy-17" || triggerAnn[annotationSourcePodUID] != "uid-legacy-17") {
					t.Fatalf("ref.ID = %q ann=%v, want snap-gw-legacy-17 and persisted UID", ref.ID, triggerAnn)
				}
			})
		}
	})

	t.Run("adopted legacy trigger persists UID before scale so 0-pod retry recovers after lost scale response", func(t *testing.T) {
		triggerName := manualTriggerName("gw-legacy-rec", 22)
		var mu sync.Mutex
		replicas, depPatches, trigPatches := 1, 0, 0
		triggerRV := "trig-rv-22"
		triggerAnn := map[string]any{}

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-legacy-rec", "dep-legacy-rec"):
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				meta := map[string]any{
					"name":              triggerName,
					"uid":               "trig-uid-22",
					"resourceVersion":   triggerRV,
					"creationTimestamp": "2026-12-26T10:00:05Z",
					"labels":            map[string]any{"gateway-id": "gw-legacy-rec", "octogee.ai/sleep-epoch": "22"},
				}
				if len(triggerAnn) > 0 {
					meta["annotations"] = triggerAnn
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": meta,
					"spec":     map[string]any{"targetPod": "octogee-gateway-gw-legacy-rec-pod"},
					"status":   map[string]any{"snapshotName": "snap-gw-legacy-rec-22"},
				})
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				trigPatches++
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				meta, _ := body["metadata"].(map[string]any)
				if meta["resourceVersion"] != triggerRV {
					w.WriteHeader(http.StatusConflict)
					return
				}
				if ann, ok := meta["annotations"].(map[string]any); ok {
					for k, v := range ann {
						triggerAnn[k] = v
					}
				}
				triggerRV = fmt.Sprintf("trig-rv-%d", 22+trigPatches)
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":              triggerName,
						"uid":               "trig-uid-22",
						"resourceVersion":   triggerRV,
						"creationTimestamp": "2026-12-26T10:00:05Z",
						"labels":            map[string]any{"gateway-id": "gw-legacy-rec", "octogee.ai/sleep-epoch": "22"},
						"annotations":       triggerAnn,
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-legacy-rec-22"):
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-legacy-rec-22"},
					"status":   map[string]any{"ready": true, "nodeName": "gke-legacy-rec-node"},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-legacy-rec":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-legacy-rec", "uid": "dep-legacy-rec", "resourceVersion": "8201"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				pod := testOwnedPod(testReadyPodItem("octogee-gateway-gw-legacy-rec-pod", "uid-legacy-22", "10.4.2.85"), "gw-legacy-rec")
				pod["metadata"].(map[string]any)["creationTimestamp"] = "2026-12-26T10:00:00Z"
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-legacy-rec":
				depPatches++
				// Scale-down commits at API server, but response is lost (504).
				replicas = 0
				w.WriteHeader(http.StatusGatewayTimeout)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		tgt := GatewaySleepTarget{GatewayID: "gw-legacy-rec", Namespace: "prod", PodName: "octogee-gateway-gw-legacy-rec-pod", PodUID: "uid-legacy-22", SleepEpoch: 22}
		if _, err := drv.Freeze(context.Background(), tgt); err == nil {
			t.Fatal("expected first Freeze to fail on lost 504 scale response")
		}
		ref, err := drv.Freeze(context.Background(), tgt)
		if err != nil || ref.ID != "snap-gw-legacy-rec-22" || trigPatches < 1 || depPatches != 1 {
			t.Fatalf("0-pod retry after legacy adoption = (%+v, %v) trigPatches=%d depPatches=%d", ref, err, trigPatches, depPatches)
		}
	})

	t.Run("rejected 403 scale invalidates trigger while preserving PodSnapshot so retry captures fresh snapshot", func(t *testing.T) {
		triggerName := manualTriggerName("gw-stale-retry", 23)
		var mu sync.Mutex
		var deleted []string
		var activeTrigger map[string]any
		attempt, replicas, depPatches, triggerRev := 0, 1, 0, 0
		depRV := "8301"

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-stale-retry", "dep-stale-retry"):
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				if activeTrigger != nil {
					writeJSONResp(w, http.StatusConflict, map[string]any{"reason": "AlreadyExists"})
					return
				}
				attempt++
				triggerRev++
				_ = json.NewDecoder(r.Body).Decode(&activeTrigger)
				meta := activeTrigger["metadata"].(map[string]any)
				meta["resourceVersion"] = fmt.Sprintf("trig-rv-%d", triggerRev)
				if attempt == 1 {
					meta["uid"] = "trig-uid-1"
					meta["creationTimestamp"] = "2026-12-26T10:00:00Z"
				} else {
					meta["uid"] = "trig-uid-2"
					meta["creationTimestamp"] = "2026-12-26T10:05:00Z"
				}
				writeJSONResp(w, http.StatusCreated, activeTrigger)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, activeTrigger, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if activeTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				snapName := "ps-stale-a"
				if attempt >= 2 {
					snapName = "ps-fresh-b"
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": activeTrigger["metadata"],
					"spec":     activeTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": snapName}},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotCollectionPath("prod"):
				// Stale snapshot A remains present in the cluster (never deleted).
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name":              "ps-stale-a",
								"creationTimestamp": "2026-12-26T10:00:01Z",
								"ownerReferences":   []any{map[string]any{"name": triggerName, "uid": "trig-uid-1"}},
							},
							"spec":   map[string]any{"podName": "octogee-gateway-gw-stale-retry-pod"},
							"status": map[string]any{"ready": true},
						},
					},
				})
			case r.Method == http.MethodGet && (r.URL.Path == podSnapshotPath("prod", "ps-stale-a") || r.URL.Path == podSnapshotPath("prod", "ps-fresh-b")):
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
			case r.Method == http.MethodDelete && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if !checkFakeTriggerDeletePreconditions(w, r, activeTrigger) {
					return
				}
				deleted = append(deleted, r.URL.Path+"?"+r.URL.RawQuery)
				activeTrigger = nil
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodDelete:
				deleted = append(deleted, r.URL.Path+"?"+r.URL.RawQuery)
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stale-retry":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-stale-retry", "uid": "dep-stale-retry", "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-stale-retry-pod", "uid-stale-23", "10.4.2.86"), "gw-stale-retry"),
				}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stale-retry":
				depPatches++
				if depPatches == 1 {
					// Also simulate an unrelated status-only RV bump between rejection and cleanup.
					depRV = "8301-status-bump"
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte("forbidden"))
					return
				}
				replicas, depRV = 0, "8302"
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		tgt := GatewaySleepTarget{GatewayID: "gw-stale-retry", Namespace: "prod", PodName: "octogee-gateway-gw-stale-retry-pod", PodUID: "uid-stale-23", SleepEpoch: 23}
		if _, err := drv.Freeze(context.Background(), tgt); err == nil {
			t.Fatal("expected first Freeze to fail on 403 scale rejection")
		}
		mu.Lock()
		deletedAfterFirst := append([]string(nil), deleted...)
		mu.Unlock()
		wantTrigPath := podSnapshotTriggerPath("prod", triggerName) + "?propagationPolicy=Orphan"
		if len(deletedAfterFirst) != 1 || deletedAfterFirst[0] != wantTrigPath {
			t.Fatalf("after 403+RV-bump expected only trigger deleted with propagationPolicy=Orphan, got %v", deletedAfterFirst)
		}

		// Pod resumes writes; same-epoch retry must create a fresh trigger and return ps-fresh-b.
		ref, err := drv.Freeze(context.Background(), tgt)
		if err != nil || ref.ID != "ps-fresh-b" || attempt != 2 {
			t.Fatalf("retry Freeze = (%+v, %v) attempt=%d, want ps-fresh-b on attempt 2", ref, err, attempt)
		}
	})

	t.Run("409 scale conflict on status-only RV bump invalidates trigger with Orphan policy so retry captures new snapshot", func(t *testing.T) {
		triggerName := manualTriggerName("gw-409-retry", 25)
		var mu sync.Mutex
		var deleted []string
		var activeTrigger map[string]any
		attempt, replicas, depPatches, triggerRev := 0, 1, 0, 0
		depRV := "8501"

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-409-retry", "dep-409-retry"):
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				if activeTrigger != nil {
					writeJSONResp(w, http.StatusConflict, map[string]any{"reason": "AlreadyExists"})
					return
				}
				attempt++
				triggerRev++
				_ = json.NewDecoder(r.Body).Decode(&activeTrigger)
				meta := activeTrigger["metadata"].(map[string]any)
				meta["resourceVersion"] = fmt.Sprintf("trig-rv-%d", triggerRev)
				if attempt == 1 {
					meta["uid"] = "trig-409-uid-1"
					meta["creationTimestamp"] = "2026-12-26T10:20:00Z"
				} else {
					meta["uid"] = "trig-409-uid-2"
					meta["creationTimestamp"] = "2026-12-26T10:21:00Z"
				}
				writeJSONResp(w, http.StatusCreated, activeTrigger)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, activeTrigger, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if activeTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				snapName := "ps-409-old"
				if attempt >= 2 {
					snapName = "ps-409-new"
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": activeTrigger["metadata"],
					"spec":     activeTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": snapName}},
				})
			case r.Method == http.MethodGet && (r.URL.Path == podSnapshotPath("prod", "ps-409-old") || r.URL.Path == podSnapshotPath("prod", "ps-409-new")):
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
			case r.Method == http.MethodDelete && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if !checkFakeTriggerDeletePreconditions(w, r, activeTrigger) {
					return
				}
				deleted = append(deleted, r.URL.Path+"?"+r.URL.RawQuery)
				activeTrigger = nil
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodDelete:
				deleted = append(deleted, r.URL.Path+"?"+r.URL.RawQuery)
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-409-retry":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-409-retry", "uid": "dep-409-retry", "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-409-retry-pod", "uid-409-25", "10.4.2.88"), "gw-409-retry"),
				}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-409-retry":
				depPatches++
				if depPatches == 1 {
					// Concurrent status-only Deployment update causes 409 Conflict while replicas stays 1.
					depRV = "8502"
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
					return
				}
				replicas, depRV = 0, "8503"
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		tgt := GatewaySleepTarget{GatewayID: "gw-409-retry", Namespace: "prod", PodName: "octogee-gateway-gw-409-retry-pod", PodUID: "uid-409-25", SleepEpoch: 25}
		if _, err := drv.Freeze(context.Background(), tgt); err == nil || !kube.IsConflictError(err) {
			t.Fatalf("expected 409 Conflict on first Freeze, got %v", err)
		}
		wantTrigPath := podSnapshotTriggerPath("prod", triggerName) + "?propagationPolicy=Orphan"
		mu.Lock()
		deletedAfter409 := append([]string(nil), deleted...)
		mu.Unlock()
		if len(deletedAfter409) != 1 || deletedAfter409[0] != wantTrigPath {
			t.Fatalf("after 409 expected only trigger deleted with propagationPolicy=Orphan, got %v", deletedAfter409)
		}

		ref, err := drv.Freeze(context.Background(), tgt)
		if err != nil || ref.ID != "ps-409-new" || attempt != 2 {
			t.Fatalf("retry after 409 = (%+v, %v) attempt=%d, want ps-409-new on attempt 2", ref, err, attempt)
		}
	})

	t.Run("trigger recreated with new UID during snapshot readiness wait is rejected before scale patch", func(t *testing.T) {
		triggerName := manualTriggerName("gw-trig-swap", 26)
		var mu sync.Mutex
		var createdTrigger map[string]any
		trigUID := "trig-uid-orig"
		snapPolls, patches := 0, 0

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-trig-swap", "dep-trig-swap"):
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				createdTrigger["metadata"].(map[string]any)["uid"] = trigUID
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				meta := map[string]any{}
				for k, v := range createdTrigger["metadata"].(map[string]any) {
					meta[k] = v
				}
				meta["uid"] = trigUID
				status := map[string]any{}
				if trigUID == "trig-uid-orig" {
					status["snapshotCreated"] = map[string]any{"name": "ps-invalidated"}
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": meta,
					"spec":     createdTrigger["spec"],
					"status":   status,
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "ps-invalidated"):
				snapPolls++
				if snapPolls >= 2 {
					// Trigger was deleted and recreated with a new UID while snapshot finished.
					trigUID = "trig-uid-recreated"
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": snapPolls >= 2}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-trig-swap":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-trig-swap", "uid": "dep-trig-swap", "resourceVersion": "9601"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-trig-swap-pod", "uid-trig-swap-26", "10.4.2.89"), "gw-trig-swap"),
				}})
			case r.Method == http.MethodPatch:
				patches++
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		_, err := drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-trig-swap", Namespace: "prod", PodName: "octogee-gateway-gw-trig-swap-pod", PodUID: "uid-trig-swap-26", SleepEpoch: 26,
		})
		if err == nil || !strings.Contains(err.Error(), "UID mismatch") || patches != 0 {
			t.Fatalf("expected trigger UID mismatch error with 0 patches, got err=%v patches=%d", err, patches)
		}
	})

	t.Run("ownerless same-second snapshot does not match recreated trigger by pod name alone", func(t *testing.T) {
		sameSecondOwnerless := map[string]any{
			"metadata": map[string]any{
				"name":              "ps-ownerless-same-sec",
				"creationTimestamp": "2026-12-26T10:30:00Z",
			},
			"spec":   map[string]any{"podName": "octogee-gateway-gw-ss-pod"},
			"status": map[string]any{"ready": true},
		}
		laterOwnerless := map[string]any{
			"metadata": map[string]any{
				"name":              "ps-ownerless-later",
				"creationTimestamp": "2026-12-26T10:30:01Z",
			},
			"spec":   map[string]any{"podName": "octogee-gateway-gw-ss-pod"},
			"status": map[string]any{"ready": true},
		}
		if podSnapshotMatchesTarget(sameSecondOwnerless, "octogee-gateway-gw-ss-pod", "snap-gw-ss-e27", "trig-uid-new", "2026-12-26T10:30:00Z") {
			t.Fatal("same-second ownerless snapshot must not match recreated trigger")
		}
		if !podSnapshotMatchesTarget(laterOwnerless, "octogee-gateway-gw-ss-pod", "snap-gw-ss-e27", "trig-uid-new", "2026-12-26T10:30:00Z") {
			t.Fatal("strictly newer ownerless snapshot should match trigger")
		}
	})

	t.Run("attempt B claiming and scaling between attempt A inspection and Orphan DELETE gets 409 and preserves trigger for retry", func(t *testing.T) {
		triggerName := manualTriggerName("gw-claim-fence", 28)
		var mu sync.Mutex
		replicas, depPatches, triggerRev, deleteConflicts := 1, 0, 1, 0
		depRV := "9801"
		trig := map[string]any{
			"metadata": map[string]any{
				"name":            triggerName,
				"uid":             "trig-uid-claim-28",
				"resourceVersion": "trig-rv-1",
				"labels":          map[string]any{"gateway-id": "gw-claim-fence", "octogee.ai/sleep-epoch": "28"},
				"annotations":     map[string]any{annotationSourcePodUID: "uid-claim-28"},
			},
			"spec":   map[string]any{"targetPod": "octogee-gateway-gw-claim-fence-pod"},
			"status": map[string]any{"snapshotName": "snap-claim-28"},
		}
		aBeforeDelete := make(chan struct{})
		releaseA := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseA) }) }
		defer release()

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && r.URL.Path == podSnapshotTriggerPath("prod", triggerName) {
				// Pause A's DELETE right after A's post-409 workload inspection so B can
				// claim the trigger (bumping trigger RV) and commit scale-to-0 first.
				close(aBeforeDelete)
				<-releaseA
				mu.Lock()
				defer mu.Unlock()
				if !checkFakeTriggerDeletePreconditions(w, r, trig) {
					deleteConflicts++
					return
				}
				trig = nil
				w.WriteHeader(http.StatusOK)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-claim-fence", "dep-claim-fence"):
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if trig == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, trig)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, trig, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-claim-28"):
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "snap-claim-28"}, "status": map[string]any{"ready": true, "nodeName": "gke-claim-node"}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-claim-fence":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-claim-fence", "uid": "dep-claim-fence", "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-claim-fence-pod", "uid-claim-28", "10.4.2.90"), "gw-claim-fence"),
				}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-claim-fence":
				depPatches++
				if depPatches == 1 {
					// Attempt A gets 409 from an unrelated status-only Deployment update while replicas stays 1.
					depRV = "9802"
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
					return
				}
				// Attempt B commits scale-to-0.
				replicas, depRV = 0, "9803"
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		tgt := GatewaySleepTarget{GatewayID: "gw-claim-fence", Namespace: "prod", PodName: "octogee-gateway-gw-claim-fence-pod", PodUID: "uid-claim-28", SleepEpoch: 28}

		aDone := make(chan error, 1)
		go func() {
			_, err := drv.Freeze(context.Background(), tgt)
			aDone <- err
		}()

		select {
		case <-aBeforeDelete:
		case err := <-aDone:
			t.Fatalf("attempt A exited before reaching trigger DELETE: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for attempt A to reach trigger DELETE")
		}

		// Attempt B runs while A is paused right before DELETE: B claims the trigger
		// (advancing triggerRV) and scales the Deployment to 0.
		refB, errB := drv.Freeze(context.Background(), tgt)
		if errB != nil || refB.ID != "snap-claim-28" {
			t.Fatalf("attempt B Freeze = (%+v, %v), want snap-claim-28", refB, errB)
		}
		release()

		select {
		case errA := <-aDone:
			if errA == nil || !kube.IsConflictError(errA) {
				t.Fatalf("attempt A err = %v, want 409 Conflict", errA)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for attempt A completion")
		}

		mu.Lock()
		gotConflicts, trigStillPresent := deleteConflicts, trig != nil
		mu.Unlock()
		if gotConflicts != 1 || !trigStillPresent {
			t.Fatalf("deleteConflicts=%d trigStillPresent=%v, want 1 and true", gotConflicts, trigStillPresent)
		}

		// Subsequent 0-pod retry recovers the preserved trigger & Ready snapshot cleanly.
		refRetry, errRetry := drv.Freeze(context.Background(), tgt)
		if errRetry != nil || refRetry.ID != "snap-claim-28" {
			t.Fatalf("0-pod retry after fenced DELETE = (%+v, %v), want snap-claim-28", refRetry, errRetry)
		}
	})

	t.Run("terminating trigger with deletionTimestamp is rejected with 0 scale patches", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			replicas int
			pods     []any
		}{
			{"live pod", 1, []any{testOwnedPod(testReadyPodItem("octogee-gateway-gw-term-trig-pod", "uid-term-trig", "10.4.2.91"), "gw-term-trig")}},
			{"0-pod stopped", 0, []any{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				triggerName := manualTriggerName("gw-term-trig", 29)
				var depPatches, trigPatches int
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case serveOwnedReplicaSet(w, r, "gw-term-trig", "dep-term-trig"):
					case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{
								"name":              triggerName,
								"uid":               "trig-uid-term-29",
								"resourceVersion":   "trig-rv-1",
								"deletionTimestamp": "2026-12-26T10:35:00Z",
								"labels":            map[string]any{"gateway-id": "gw-term-trig", "octogee.ai/sleep-epoch": "29"},
								"annotations":       map[string]any{annotationSourcePodUID: "uid-term-trig"},
							},
							"spec":   map[string]any{"targetPod": "octogee-gateway-gw-term-trig-pod"},
							"status": map[string]any{"snapshotName": "snap-term-trig-29"},
						})
					case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-term-trig-29"):
						writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
					case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-term-trig":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-term-trig", "uid": "dep-term-trig", "resourceVersion": "9901"},
							"spec":     map[string]any{"replicas": tc.replicas},
						})
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
						writeJSONResp(w, http.StatusOK, map[string]any{"items": tc.pods})
					case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/deployments/"):
						depPatches++
						writeJSONResp(w, http.StatusOK, map[string]any{})
					case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/podsnapshotmanualtriggers/"):
						trigPatches++
						writeJSONResp(w, http.StatusOK, map[string]any{})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
				_, err := drv.Freeze(context.Background(), GatewaySleepTarget{
					GatewayID: "gw-term-trig", Namespace: "prod", PodName: "octogee-gateway-gw-term-trig-pod", PodUID: "uid-term-trig", SleepEpoch: 29,
				})
				if err == nil || !strings.Contains(err.Error(), "terminating") || depPatches != 0 || trigPatches != 0 {
					t.Fatalf("expected terminating trigger rejection with 0 patches, got err=%v depPatches=%d trigPatches=%d", err, depPatches, trigPatches)
				}
			})
		}
	})

	t.Run("409 conflict with replacement Deployment B at replicas=0 returns error instead of succeeding", func(t *testing.T) {
		triggerName := manualTriggerName("gw-409-repl-dep", 30)
		var mu sync.Mutex
		depUID, depRV, replicas, triggerRev := "dep-uid-A", "10001", 1, 1
		trig := map[string]any{
			"metadata": map[string]any{
				"name":            triggerName,
				"uid":             "trig-uid-repl-dep-30",
				"resourceVersion": "trig-rv-1",
				"labels":          map[string]any{"gateway-id": "gw-409-repl-dep", "octogee.ai/sleep-epoch": "30"},
				"annotations":     map[string]any{annotationSourcePodUID: "uid-repl-dep-30"},
			},
			"spec":   map[string]any{"targetPod": "octogee-gateway-gw-409-repl-dep-pod"},
			"status": map[string]any{"snapshotName": "snap-409-repl-dep-30"},
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-409-repl-dep", depUID):
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				writeJSONResp(w, http.StatusOK, trig)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, trig, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-409-repl-dep-30"):
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-409-repl-dep":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-409-repl-dep", "uid": depUID, "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-409-repl-dep-pod", "uid-repl-dep-30", "10.4.2.92"), "gw-409-repl-dep"),
				}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-409-repl-dep":
				// Deployment A was replaced by Deployment B (different UID, replicas=0).
				depUID, depRV, replicas = "dep-uid-B", "10002", 0
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		_, err := drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-409-repl-dep", Namespace: "prod", PodName: "octogee-gateway-gw-409-repl-dep-pod", PodUID: "uid-repl-dep-30", SleepEpoch: 30,
		})
		if err == nil || !kube.IsConflictError(err) {
			t.Fatalf("expected 409 Conflict when replacement Deployment B has different UID at replicas=0, got %v", err)
		}
	})

	t.Run("attempt B overwriting attempt A scale-claim skips trigger deletion on 409 so A snapshot remains recoverable", func(t *testing.T) {
		triggerName := manualTriggerName("gw-rev-claim", 31)
		var mu sync.Mutex
		replicas, triggerRev, deleteCalls := 1, 2, 0
		depRV := "10101"
		// Trigger already carries attempt A's active scale-claim annotation.
		trig := map[string]any{
			"metadata": map[string]any{
				"name":            triggerName,
				"uid":             "trig-uid-rev-31",
				"resourceVersion": "trig-rv-2",
				"labels":          map[string]any{"gateway-id": "gw-rev-claim", "octogee.ai/sleep-epoch": "31"},
				"annotations": map[string]any{
					annotationSourcePodUID: "uid-rev-31",
					annotationScaleClaim:   "claim-from-attempt-A",
				},
			},
			"spec":   map[string]any{"targetPod": "octogee-gateway-gw-rev-claim-pod"},
			"status": map[string]any{"snapshotName": "snap-rev-claim-31"},
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-rev-claim", "dep-rev-claim"):
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				writeJSONResp(w, http.StatusOK, trig)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, trig, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-rev-claim-31"):
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true, "nodeName": "gke-rev-node"}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rev-claim":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-rev-claim", "uid": "dep-rev-claim", "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-rev-claim-pod", "uid-rev-31", "10.4.2.93"), "gw-rev-claim"),
				}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rev-claim":
				depRV = "10102"
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
			case r.Method == http.MethodDelete:
				deleteCalls++
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		tgt := GatewaySleepTarget{GatewayID: "gw-rev-claim", Namespace: "prod", PodName: "octogee-gateway-gw-rev-claim-pod", PodUID: "uid-rev-31", SleepEpoch: 31}
		if _, err := drv.Freeze(context.Background(), tgt); err == nil || !kube.IsConflictError(err) {
			t.Fatalf("expected 409 Conflict for attempt B, got %v", err)
		}
		mu.Lock()
		gotDeletes := deleteCalls
		// Attempt A now finishes its scale-down to 0.
		replicas, depRV = 0, "10103"
		mu.Unlock()
		if gotDeletes != 0 {
			t.Fatalf("attempt B overwrote an existing scale-claim and must not delete trigger, deleteCalls=%d", gotDeletes)
		}
		// 0-pod recovery still finds A's preserved trigger & snapshot cleanly.
		ref, err := drv.Freeze(context.Background(), tgt)
		if err != nil || ref.ID != "snap-rev-claim-31" {
			t.Fatalf("0-pod recovery after B skipped delete = (%+v, %v), want snap-rev-claim-31", ref, err)
		}
	})

	t.Run("Ready trigger reuse preserves livePod.NodeName when snapshot has no nodeName", func(t *testing.T) {
		triggerName := manualTriggerName("gw-nodehint", 18)
		var mu sync.Mutex
		replicas, triggerRev := 1, 1
		trig := map[string]any{
			"metadata": map[string]any{
				"name":            triggerName,
				"uid":             "trig-uid-nodehint-18",
				"resourceVersion": "trig-rv-1",
				"labels":          map[string]any{"gateway-id": "gw-nodehint", "octogee.ai/sleep-epoch": "18"},
				"annotations":     map[string]any{annotationSourcePodUID: "uid-nodehint-18"},
			},
			"spec":   map[string]any{"targetPod": "octogee-gateway-gw-nodehint-pod"},
			"status": map[string]any{"snapshotName": "snap-gw-nodehint-18"},
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-nodehint", "dep-nh"):
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				writeJSONResp(w, http.StatusOK, trig)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, trig, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-nodehint-18"):
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-nodehint-18"},
					"status":   map[string]any{"ready": true},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-nodehint":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-nodehint", "uid": "dep-nh", "resourceVersion": "9001"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				pod := testOwnedPod(testReadyPodItem("octogee-gateway-gw-nodehint-pod", "uid-nodehint-18", "10.4.2.81"), "gw-nodehint")
				pod["spec"] = map[string]any{"nodeName": "gke-live-node-3"}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-nodehint":
				replicas = 0
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		ref, err := drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-nodehint", Namespace: "prod", PodName: "octogee-gateway-gw-nodehint-pod", PodUID: "uid-nodehint-18", SleepEpoch: 18,
		})
		if err != nil {
			t.Fatalf("Freeze err = %v", err)
		}
		if ref.NodeHint != "gke-live-node-3" {
			t.Fatalf("NodeHint = %q, want gke-live-node-3", ref.NodeHint)
		}
	})

	t.Run("creator getting 403 does not delete snapshot after overlapping retry scaled Deployment to 0", func(t *testing.T) {
		triggerName := manualTriggerName("gw-overlap", 19)
		var mu sync.Mutex
		var createdTrigger map[string]any
		var deleted []string
		replicas, patchCount, triggerRev := 1, 0, 0
		depRV := "9100"
		creatorAtPatch := make(chan struct{})
		releaseCreator := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCreator) }) }
		defer release()

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-overlap" {
				mu.Lock()
				patchCount++
				callNum := patchCount
				mu.Unlock()
				if callNum == 1 {
					// First PATCH belongs to the creator: pause while overlapping retry succeeds.
					close(creatorAtPatch)
					<-releaseCreator
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte("forbidden"))
					return
				}
				mu.Lock()
				replicas, depRV = 0, "9101"
				mu.Unlock()
				writeJSONResp(w, http.StatusOK, map[string]any{})
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-overlap", "dep-overlap"):
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				if createdTrigger != nil {
					writeJSONResp(w, http.StatusConflict, map[string]any{"reason": "AlreadyExists"})
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				triggerRev = 1
				createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-overlap-19"
				createdTrigger["metadata"].(map[string]any)["resourceVersion"] = "trig-rv-1"
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, createdTrigger, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": createdTrigger["metadata"],
					"spec":     createdTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": "snap-gw-overlap-19"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-overlap-19"):
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "snap-gw-overlap-19"}, "status": map[string]any{"ready": true}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-overlap":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-overlap", "uid": "dep-overlap", "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-overlap-pod", "uid-overlap-19", "10.4.2.82"), "gw-overlap"),
				}})
			case r.Method == http.MethodDelete:
				deleted = append(deleted, r.URL.Path)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		tgt := GatewaySleepTarget{GatewayID: "gw-overlap", Namespace: "prod", PodName: "octogee-gateway-gw-overlap-pod", PodUID: "uid-overlap-19", SleepEpoch: 19}

		creatorDone := make(chan error, 1)
		go func() {
			_, err := drv.Freeze(context.Background(), tgt)
			creatorDone <- err
		}()

		select {
		case <-creatorAtPatch:
		case err := <-creatorDone:
			t.Fatalf("creator exited before reaching scale PATCH: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for creator to reach scale PATCH")
		}
		retryRef, retryErr := drv.Freeze(context.Background(), tgt)
		if retryErr != nil || retryRef.ID != "snap-gw-overlap-19" {
			t.Fatalf("overlapping retry Freeze = (%+v, %v), want snap-gw-overlap-19", retryRef, retryErr)
		}
		release()

		select {
		case creatorErr := <-creatorDone:
			if creatorErr == nil {
				t.Fatal("expected creator Freeze to fail on 403")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for creator Freeze completion")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deleted) != 0 {
			t.Fatalf("creator must not delete trigger or snapshot after retry scaled Deployment to 0, deleted=%v", deleted)
		}
	})

	t.Run("overlapping scale-to-0 while captured pod is terminating skips patch and waits for zero pods", func(t *testing.T) {
		triggerName := manualTriggerName("gw-term-wait", 24)
		var mu sync.Mutex
		var createdTrigger map[string]any
		replicas, patches, termPolls := 1, 0, 0

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-term-wait", "dep-term-wait"):
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-term-24"
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": createdTrigger["metadata"],
					"spec":     createdTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": "snap-term-24"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-term-24"):
				// Overlapping Freeze commits replicas=0 right as snapshot becomes Ready.
				replicas = 0
				writeJSONResp(w, http.StatusOK, map[string]any{"status": map[string]any{"ready": true}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-term-wait":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-term-wait", "uid": "dep-term-wait", "resourceVersion": "9401"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					termPolls++
					if termPolls >= 3 {
						writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
						return
					}
					pod := testOwnedPod(testReadyPodItem("octogee-gateway-gw-term-wait-pod", "uid-term-24", "10.4.2.87"), "gw-term-wait")
					pod["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-26T10:10:00Z"
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{pod}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-term-wait-pod", "uid-term-24", "10.4.2.87"), "gw-term-wait"),
				}})
			case r.Method == http.MethodPatch:
				patches++
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ref, err := drv.Freeze(ctx, GatewaySleepTarget{
			GatewayID: "gw-term-wait", Namespace: "prod", PodName: "octogee-gateway-gw-term-wait-pod", PodUID: "uid-term-24", SleepEpoch: 24,
		})
		if err != nil || ref.ID != "snap-term-24" || patches != 0 || termPolls < 3 {
			t.Fatalf("Freeze = (%+v, %v) patches=%d termPolls=%d, want snap-term-24 patches=0 termPolls>=3", ref, err, patches, termPolls)
		}
	})

	t.Run("pod replaced between trigger creation and snapshot readiness aborts before scale patch", func(t *testing.T) {
		triggerName := manualTriggerName("gw-midwait-swap", 20)
		var mu sync.Mutex
		var createdTrigger map[string]any
		snapPolls, patches, replicas := 0, 0, 1
		podSwapped := false

		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-midwait-swap", "dep-midwait"):
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				_ = json.NewDecoder(r.Body).Decode(&createdTrigger)
				createdTrigger["metadata"].(map[string]any)["uid"] = "trig-uid-midwait-20"
				writeJSONResp(w, http.StatusCreated, createdTrigger)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": createdTrigger["metadata"],
					"spec":     createdTrigger["spec"],
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": "snap-midwait-a"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-midwait-a"):
				snapPolls++
				if snapPolls >= 2 {
					podSwapped = true
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-midwait-a"},
					"status":   map[string]any{"ready": snapPolls >= 2},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-midwait-swap":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-midwait-swap", "uid": "dep-midwait", "resourceVersion": "9201"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				if podSwapped {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
						testOwnedPod(testReadyPodItem("octogee-gateway-gw-midwait-swap-b", "uid-midwait-b", "10.4.2.84"), "gw-midwait-swap"),
					}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{
					testOwnedPod(testReadyPodItem("octogee-gateway-gw-midwait-swap-a", "uid-midwait-a", "10.4.2.83"), "gw-midwait-swap"),
				}})
			case r.Method == http.MethodPatch:
				patches++
				replicas = 0
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := drv.Freeze(ctx, GatewaySleepTarget{
			GatewayID: "gw-midwait-swap", Namespace: "prod", PodName: "octogee-gateway-gw-midwait-swap-a", PodUID: "uid-midwait-a", SleepEpoch: 20,
		})
		if err == nil || !strings.Contains(err.Error(), "replaced captured pod") || patches != 0 {
			t.Fatalf("expected Freeze abort with 0 scale patches when pod A replaced by pod B during wait, got err=%v patches=%d", err, patches)
		}
	})

	t.Run("0-pod stopped recovery rejects unannotated legacy trigger when caller supplies PodUID", func(t *testing.T) {
		triggerName := manualTriggerName("gw-legacy-stopped", 21)
		var patches int
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":   triggerName,
						"labels": map[string]any{"gateway-id": "gw-legacy-stopped", "octogee.ai/sleep-epoch": "21"},
					},
					"spec":   map[string]any{"targetPod": "octogee-gateway-gw-legacy-stopped-pod"},
					"status": map[string]any{"snapshotName": "snap-gw-legacy-stopped-21"},
				})
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-legacy-stopped-21"):
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "snap-gw-legacy-stopped-21"}, "status": map[string]any{"ready": true}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-legacy-stopped":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-legacy-stopped", "uid": "dep-leg-stop", "resourceVersion": "9301"},
					"spec":     map[string]any{"replicas": 0},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
			case r.Method == http.MethodPatch:
				patches++
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, h, "prod"), PollInterval: 2 * time.Millisecond})
		_, err := drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID: "gw-legacy-stopped", Namespace: "prod", PodName: "octogee-gateway-gw-legacy-stopped-pod", PodUID: "uid-expected-21", SleepEpoch: 21,
		})
		if err == nil || patches != 0 {
			t.Fatalf("expected unannotated 0-pod trigger rejected when PodUID supplied, got err=%v patches=%d", err, patches)
		}
	})
}

func TestGKEPodSnapshotFreezeRecoversExistingReadyTriggerAfterPodGone(t *testing.T) {
	triggerName := manualTriggerName("gw-retry-snap", 9)
	mkHandler := func(depReplicas int, pods []any, patchStatus int, deleted *[]string, scalePatches, triggerCreates *int) http.HandlerFunc {
		var mu sync.Mutex
		triggerRev := 1
		trig := map[string]any{
			"metadata": map[string]any{
				"name":            triggerName,
				"uid":             "trig-uid-retry-9",
				"resourceVersion": "trig-rv-1",
				"labels":          map[string]any{"gateway-id": "gw-retry-snap", "octogee.ai/sleep-epoch": "9"},
				"annotations":     map[string]any{annotationSourcePodUID: "uid-orig-9"},
			},
			"spec":   map[string]any{"targetPod": "octogee-gateway-gw-retry-snap-pod"},
			"status": map[string]any{"snapshotName": "snap-gw-retry-9"},
		}
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case serveOwnedReplicaSet(w, r, "gw-retry-snap", "dep-retry-9"):
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				writeJSONResp(w, http.StatusOK, trig)
			case r.Method == http.MethodPatch && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
				applyFakeTriggerPatch(w, r, trig, &triggerRev)
			case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-retry-9"):
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "snap-gw-retry-9"}, "status": map[string]any{"nodeName": "gke-node-7", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}})
			case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
				*triggerCreates++
				writeJSONResp(w, http.StatusCreated, map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-retry-snap":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-retry-snap", "uid": "dep-retry-9", "resourceVersion": "9009"},
					"spec":     map[string]any{"replicas": depReplicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-retry-snap":
				*scalePatches++
				if patchStatus == http.StatusOK {
					writeJSONResp(w, http.StatusOK, map[string]any{})
				} else {
					w.WriteHeader(patchStatus)
				}
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{"items": pods})
			case r.Method == http.MethodDelete:
				if !checkFakeTriggerDeletePreconditions(w, r, trig) {
					return
				}
				*deleted = append(*deleted, r.URL.Path+"?"+r.URL.RawQuery)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}
	baseTgt := GatewaySleepTarget{GatewayID: "gw-retry-snap", Namespace: "prod", PodName: "octogee-gateway-gw-retry-snap-pod", PodUID: "uid-orig-9", SleepEpoch: 9, Release: 3, PayloadHash: "hash-3"}
	orig := testOwnedPod(testReadyPodItem("octogee-gateway-gw-retry-snap-pod", "uid-orig-9", "10.4.2.98"), "gw-retry-snap")

	t.Run("recovers when source pod is gone, deployment is stopped, and UID matches without issuing scale patch", func(t *testing.T) {
		var deleted []string
		var patches, creates int
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, mkHandler(0, []any{}, http.StatusOK, &deleted, &patches, &creates), "prod"), PollInterval: 2 * time.Millisecond, Now: func() time.Time { return time.UnixMilli(1_800_000_000_000) }})
		ref, err := drv.Freeze(context.Background(), baseTgt)
		if err != nil || ref.ID != "snap-gw-retry-9" || ref.NodeHint != "gke-node-7" || creates != 0 || patches != 0 {
			t.Fatalf("ref=(%+v,%v) creates=%d patches=%d", ref, err, creates, patches)
		}
	})

	t.Run("recovered trigger does not delete PodSnapshot on 403 scale retry", func(t *testing.T) {
		var deleted []string
		var patches, creates int
		drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, mkHandler(1, []any{orig}, http.StatusForbidden, &deleted, &patches, &creates), "prod"), PollInterval: 2 * time.Millisecond})
		wantTrig := podSnapshotTriggerPath("prod", triggerName) + "?propagationPolicy=Orphan"
		if _, err := drv.Freeze(context.Background(), baseTgt); err == nil || patches != 1 || creates != 0 || len(deleted) != 1 || deleted[0] != wantTrig {
			t.Fatalf("err=%v patches=%d creates=%d deleted=%v want [%s]", err, patches, creates, deleted, wantTrig)
		}
	})

	t.Run("rejects existing Ready trigger when live replacement pod has different UID or competing pod", func(t *testing.T) {
		repl := testOwnedPod(testReadyPodItem("octogee-gateway-gw-retry-snap-new", "uid-repl-9", "10.4.2.99"), "gw-retry-snap")
		for _, tc := range []struct {
			name string
			pods []any
			tgt  GatewaySleepTarget
		}{
			{"replacement-only", []any{repl}, baseTgt},
			{"competing-ready", []any{orig, repl}, baseTgt},
			{"replacement-no-target-uid", []any{repl}, GatewaySleepTarget{GatewayID: "gw-retry-snap", Namespace: "prod", SleepEpoch: 9}},
		} {
			var deleted []string
			var patches, creates int
			drv, _ := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, mkHandler(1, tc.pods, http.StatusOK, &deleted, &patches, &creates), "prod"), PollInterval: 2 * time.Millisecond})
			if _, err := drv.Freeze(context.Background(), tc.tgt); err == nil || patches != 0 || creates != 0 {
				t.Fatalf("%s: err=%v patches=%d creates=%d", tc.name, err, patches, creates)
			}
		}
	})
}

func TestGKEPodSnapshotClearRestoreAnnotationAndGCSDeletion(t *testing.T) {
	var mu sync.Mutex
	var patches []map[string]any
	var deletedCRPaths []string
	var gcsDeletes []string
	var gcsFail error
	depReplicas := 0
	depAnnotation := "ps-gw-1-5"
	depRV := "4001"
	patchConflict := false
	activePods := []any{}

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-1":
			annotations := map[string]any{}
			if depAnnotation != "" {
				annotations[GKEPodSnapshotAnnotation] = depAnnotation
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{
					"name":            "octogee-gateway-gw-1",
					"uid":             "dep-uid-gw-1",
					"resourceVersion": depRV,
				},
				"spec": map[string]any{
					"replicas": depReplicas,
					"template": map[string]any{
						"metadata": map[string]any{
							"annotations": annotations,
						},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			writeJSONResp(w, http.StatusOK, map[string]any{"items": activePods})
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-1":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode patch: %v", err)
			}
			patches = append(patches, body)
			if patchConflict {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "ps-gw-1-5"},
				"status": map[string]any{
					"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
				},
			})
		case r.Method == http.MethodDelete:
			deletedCRPaths = append(deletedCRPaths, r.URL.Path)
			writeJSONResp(w, http.StatusOK, map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client: newFakeKubeClient(t, k8sHandler, "prod"),
		SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
			mu.Lock()
			defer mu.Unlock()
			if gcsFail != nil {
				return gcsFail
			}
			gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	target := GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5}

	// Guard 1: Running Deployment (replicas > 0) MUST NOT be patched.
	mu.Lock()
	depReplicas = 1
	depAnnotation = "ps-gw-1-5"
	mu.Unlock()
	if err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil {
		t.Fatalf("ClearRestoreAnnotation while running err = %v", err)
	}
	mu.Lock()
	if len(patches) != 0 {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation patched a running Deployment (replicas=1): %v", patches)
	}
	mu.Unlock()

	// Guard 2: Scaled to 0 but annotation already names a newer snapshot MUST NOT be patched.
	mu.Lock()
	depReplicas = 0
	depAnnotation = "ps-gw-1-6"
	mu.Unlock()
	if err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil {
		t.Fatalf("ClearRestoreAnnotation mismatched snapshot err = %v", err)
	}
	mu.Lock()
	if len(patches) != 0 {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation erased newer snapshot annotation ps-gw-1-6: %v", patches)
	}
	mu.Unlock()

	// Guard 3: Scaled to 0 with matching annotation, but active pod still exists MUST NOT be patched.
	mu.Lock()
	depReplicas = 0
	depAnnotation = "ps-gw-1-5"
	activePods = []any{
		map[string]any{
			"metadata": map[string]any{"name": "octogee-gateway-gw-1-old", "uid": "uid-old"},
			"status":   map[string]any{"phase": "Running"},
		},
	}
	mu.Unlock()
	if err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil {
		t.Fatalf("ClearRestoreAnnotation with active pod err = %v", err)
	}
	mu.Lock()
	if len(patches) != 0 {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation patched while active pod remained: %v", patches)
	}
	activePods = nil
	mu.Unlock()

	// Guard 4: Scaled to 0 with 0 active pods and matching snapshot clears annotation with UID+RV preconditions.
	if err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil {
		t.Fatalf("ClearRestoreAnnotation err = %v", err)
	}
	mu.Lock()
	if len(patches) != 1 {
		mu.Unlock()
		t.Fatalf("patches=%d, want 1", len(patches))
	}
	patchMeta, _ := patches[0]["metadata"].(map[string]any)
	if patchMeta["uid"] != "dep-uid-gw-1" || patchMeta["resourceVersion"] != "4001" {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation patch metadata = %v, want uid=dep-uid-gw-1 resourceVersion=4001", patchMeta)
	}
	spec := patches[0]["spec"].(map[string]any)
	if _, hasReplicas := spec["replicas"]; hasReplicas {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation must not overwrite replicas: %v", spec)
	}
	ann := spec["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
	val, exists := ann[GKEPodSnapshotAnnotation]
	if !exists || val != nil {
		mu.Unlock()
		t.Fatalf("annotation = (%v, exists=%v), want explicit nil", val, exists)
	}

	// Guard 5: 409 Conflict (concurrent scale-up or annotation update) is a safe no-op.
	patchConflict = true
	mu.Unlock()
	if err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil {
		t.Fatalf("ClearRestoreAnnotation on 409 Conflict err = %v, want nil", err)
	}
	mu.Lock()
	patchConflict = false
	mu.Unlock()

	ref := SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"}

	// GCS failure must fail closed BEFORE deleting CRs so the GCS prefix stays discoverable on retry.
	mu.Lock()
	gcsFail = errors.New("gcs delete failed")
	mu.Unlock()
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
		t.Fatal("expected DeleteSnapshot to fail closed when GCS object deletion fails")
	}
	mu.Lock()
	if len(deletedCRPaths) != 0 {
		t.Fatalf("CRs deleted despite GCS failure: %v", deletedCRPaths)
	}
	gcsFail = nil
	mu.Unlock()

	// Succeeding GCS deletion deletes backing objects AND PodSnapshot + PodSnapshotManualTrigger CRs.
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("DeleteSnapshot err = %v", err)
	}
	mu.Lock()
	if len(gcsDeletes) != 1 || gcsDeletes[0] != "snap-bucket/snapshots/gw-1/ps-gw-1-5" {
		mu.Unlock()
		t.Fatalf("gcsDeletes = %v, want [snap-bucket/snapshots/gw-1/ps-gw-1-5]", gcsDeletes)
	}
	if len(deletedCRPaths) != 2 {
		mu.Unlock()
		t.Fatalf("deletedCRPaths = %v, want 2 deletes", deletedCRPaths)
	}
	mu.Unlock()

	// Even when StorageBucket is unset, NewGKEPodSnapshotDriver initializes default GCS deleter
	// so gs:// URIs in PodSnapshot.status still delete backing GCS objects.
	var gcsRequests []string
	httpRT := http.Client{
		Transport: &stubGCSAndMetadataRT{
			onReq: func(r *http.Request) {
				gcsRequests = append(gcsRequests, r.Method+" "+r.URL.String())
			},
		},
	}
	defaultDrv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client:     newFakeKubeClient(t, k8sHandler, "prod"),
		HTTPClient: &httpRT,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := defaultDrv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("default GCS DeleteSnapshot err = %v", err)
	}
	if len(gcsRequests) < 3 {
		t.Fatalf("expected metadata token + GCS list + GCS delete calls, got %v", gcsRequests)
	}
}

func TestGKEPodSnapshotGCSDeletionPrefixBoundary(t *testing.T) {
	type bucketObj struct {
		Name       string `json:"name"`
		Generation string `json:"generation"`
	}

	cases := []struct {
		name          string
		podSnapStatus map[string]any
		defaultBucket string
		objects       []bucketObj
		wantDeleted   map[string]bool
		wantRemaining map[string]bool
	}{
		{
			name: "nested path deletes exact object and slash-delimited descendants only",
			podSnapStatus: map[string]any{
				"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
			objects: []bucketObj{
				{Name: "snapshots/gw-1/ps-gw-1-5", Generation: "1"},
				{Name: "snapshots/gw-1/ps-gw-1-5", Generation: "2"},
				{Name: "snapshots/gw-1/ps-gw-1-5/mem.bin", Generation: "3"},
				{Name: "snapshots/gw-1/ps-gw-1-5/pages/0.bin", Generation: "4"},
				{Name: "snapshots/gw-1/ps-gw-1-50", Generation: "10"},
				{Name: "snapshots/gw-1/ps-gw-1-50/mem.bin", Generation: "11"},
				{Name: "snapshots/gw-1/ps-gw-1-51", Generation: "20"},
				{Name: "snapshots/gw-1/ps-gw-1-51/mem.bin", Generation: "21"},
			},
			wantDeleted: map[string]bool{
				"snapshots/gw-1/ps-gw-1-5#1":             true,
				"snapshots/gw-1/ps-gw-1-5#2":             true,
				"snapshots/gw-1/ps-gw-1-5/mem.bin#3":     true,
				"snapshots/gw-1/ps-gw-1-5/pages/0.bin#4": true,
			},
			wantRemaining: map[string]bool{
				"snapshots/gw-1/ps-gw-1-50#10":         true,
				"snapshots/gw-1/ps-gw-1-50/mem.bin#11": true,
				"snapshots/gw-1/ps-gw-1-51#20":         true,
				"snapshots/gw-1/ps-gw-1-51/mem.bin#21": true,
			},
		},
		{
			name:          "root snapshot ID fallback deletes ps-gw-1-5 without touching ps-gw-1-50 or ps-gw-1-51",
			podSnapStatus: map[string]any{},
			defaultBucket: "snap-bucket",
			objects: []bucketObj{
				{Name: "ps-gw-1-5", Generation: "1"},
				{Name: "ps-gw-1-5/checkpoint.img", Generation: "2"},
				{Name: "ps-gw-1-50", Generation: "3"},
				{Name: "ps-gw-1-50/checkpoint.img", Generation: "4"},
				{Name: "ps-gw-1-51", Generation: "5"},
				{Name: "ps-gw-1-51/checkpoint.img", Generation: "6"},
			},
			wantDeleted: map[string]bool{
				"ps-gw-1-5#1":                true,
				"ps-gw-1-5/checkpoint.img#2": true,
			},
			wantRemaining: map[string]bool{
				"ps-gw-1-50#3":                true,
				"ps-gw-1-50/checkpoint.img#4": true,
				"ps-gw-1-51#5":                true,
				"ps-gw-1-51/checkpoint.img#6": true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			remaining := make(map[string]bucketObj, len(tc.objects))
			for _, obj := range tc.objects {
				remaining[obj.Name+"#"+obj.Generation] = obj
			}
			deleted := map[string]bool{}

			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
					writeJSONResp(w, http.StatusOK, map[string]any{
						"metadata": map[string]any{"name": "ps-gw-1-5"},
						"status":   tc.podSnapStatus,
					})
				case r.Method == http.MethodDelete:
					writeJSONResp(w, http.StatusOK, map[string]any{})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			gcsRT := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Host == "metadata.google.internal":
					_, _ = rec.WriteString(`{"access_token":"tok","expires_in":3600}`)
				case r.Method == http.MethodGet && r.URL.Host == "storage.googleapis.com":
					prefix := r.URL.Query().Get("prefix")
					mu.Lock()
					var items []bucketObj
					for _, obj := range remaining {
						if strings.HasPrefix(obj.Name, prefix) {
							items = append(items, obj)
						}
					}
					mu.Unlock()
					_ = json.NewEncoder(rec).Encode(map[string]any{"items": items})
				case r.Method == http.MethodDelete && r.URL.Host == "storage.googleapis.com":
					const marker = "/storage/v1/b/snap-bucket/o/"
					rawObj := strings.TrimPrefix(r.URL.EscapedPath(), marker)
					objName, err := url.PathUnescape(rawObj)
					if err != nil {
						rec.WriteHeader(http.StatusBadRequest)
						return rec.Result(), nil
					}
					gen := r.URL.Query().Get("generation")
					key := objName + "#" + gen
					mu.Lock()
					deleted[key] = true
					delete(remaining, key)
					mu.Unlock()
					rec.WriteHeader(http.StatusNoContent)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})

			drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
				Client:        newFakeKubeClient(t, k8sHandler, "prod"),
				StorageBucket: tc.defaultBucket,
				HTTPClient:    &http.Client{Transport: gcsRT},
			})
			if err != nil {
				t.Fatal(err)
			}

			err = drv.DeleteSnapshot(
				context.Background(),
				GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
				SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
			)
			if err != nil {
				t.Fatalf("DeleteSnapshot err = %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(deleted) != len(tc.wantDeleted) {
				t.Fatalf("deleted = %v, want %v", deleted, tc.wantDeleted)
			}
			for key := range tc.wantDeleted {
				if !deleted[key] {
					t.Errorf("expected object %s to be deleted", key)
				}
			}
			for key := range tc.wantRemaining {
				if _, stillPresent := remaining[key]; !stillPresent {
					t.Errorf("overlapping snapshot object %s was erroneously deleted", key)
				}
			}
		})
	}
}

func TestGKEPodSnapshotGCSLocationResolutionAndValidation(t *testing.T) {
	t.Run("ignores unrelated gs:// URIs in status and deterministically resolves documented fields", func(t *testing.T) {
		cases := []struct {
			name       string
			snap       map[string]any
			wantTarget string
		}{
			{
				name: "status.snapshotPath wins over unrelated status fields",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"unrelatedUri":    "gs://unrelated-bucket/prod/other-data",
						"sourceLocation":  "gs://unrelated-bucket/snapshots/gw-1/ps-gw-1-4",
						"message":         "gs://unrelated-bucket/logs/ps-gw-1-5",
						"conditions":      []any{map[string]any{"message": "gs://unrelated-bucket/cond/foo"}},
						"snapshotPath":    "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
						"storageLocation": "gs://fallback-bucket/snapshots/gw-1/ps-gw-1-5",
					},
				},
				wantTarget: "snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
			{
				name: "status.storageLocation resolved when snapshotPath absent",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"previousSnapshotUri": "gs://unrelated-bucket/snapshots/gw-1/ps-gw-1-4",
						"storageLocation":     "gs://snap-bucket/ns/prod/ps-gw-1-5/checkpoint",
					},
				},
				wantTarget: "snap-bucket/ns/prod/ps-gw-1-5/checkpoint",
			},
			{
				name: "status.gcsPath resolved deterministically",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"debugUri": "gs://unrelated-bucket/debug/anything",
						"gcsPath":  "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
					},
				},
				wantTarget: "snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
			{
				name: "status.location resolved deterministically",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"otherUri": "gs://unrelated-bucket/other/file",
						"location": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
					},
				},
				wantTarget: "snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
			{
				name: "status.gcsBucket and status.gcsPrefix resolved deterministically",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"otherUri":  "gs://unrelated-bucket/other/file",
						"gcsBucket": "snap-bucket",
						"gcsPrefix": "/snapshots/gw-1/ps-gw-1-5/",
					},
				},
				wantTarget: "snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
			{
				name: "spec.storageLocation resolved when status has only unrelated URI",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"spec": map[string]any{
						"storageLocation": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
					},
					"status": map[string]any{
						"unrelatedUri": "gs://unrelated-bucket/prod/other-data",
					},
				},
				wantTarget: "snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Run repeatedly to prove deterministic field priority regardless of map iteration order.
				for i := 0; i < 16; i++ {
					var gcsDeletes []string
					k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
							writeJSONResp(w, http.StatusOK, tc.snap)
						case r.Method == http.MethodDelete:
							writeJSONResp(w, http.StatusOK, map[string]any{})
						default:
							w.WriteHeader(http.StatusNotFound)
						}
					})
					drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
						Client: newFakeKubeClient(t, k8sHandler, "prod"),
						SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
							gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
							return nil
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					err = drv.DeleteSnapshot(
						context.Background(),
						GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
						SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
					)
					if err != nil {
						t.Fatalf("iter %d DeleteSnapshot err = %v", i, err)
					}
					if len(gcsDeletes) != 1 || gcsDeletes[0] != tc.wantTarget {
						t.Fatalf("iter %d gcsDeletes = %v, want [%s]", i, gcsDeletes, tc.wantTarget)
					}
				}
			})
		}
	})

	t.Run("refuses deletion when documented storage field points to a different or invalid snapshot path", func(t *testing.T) {
		cases := []struct {
			name string
			snap map[string]any
		}{
			{
				name: "different snapshot ID in status.snapshotPath",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-99",
					},
				},
			},
			{
				name: "overlapping prefix snapshot ID ps-gw-1-50 in status.gcsUri",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-50",
					},
				},
			},
			{
				name: "parent directory without snapshot segment in status.storageLocation",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"storageLocation": "gs://snap-bucket/snapshots/gw-1",
					},
				},
			},
			{
				name: "path traversal segment in status.snapshotPath",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5/../ps-gw-1-6",
					},
				},
			},
			{
				name: "bucket-only URI without object prefix",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket",
					},
				},
			},
			{
				name: "mismatched status.gcsPrefix",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsBucket": "snap-bucket",
						"gcsPrefix": "snapshots/gw-1/ps-gw-1-other",
					},
				},
			},
			{
				name: "mismatched spec.storageLocation",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"spec": map[string]any{
						"storageLocation": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-99",
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gcsDeletes []string
				var crDeletes []string
				k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
						writeJSONResp(w, http.StatusOK, tc.snap)
					case r.Method == http.MethodDelete:
						crDeletes = append(crDeletes, r.URL.Path)
						writeJSONResp(w, http.StatusOK, map[string]any{})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
					Client:        newFakeKubeClient(t, k8sHandler, "prod"),
					StorageBucket: "default-bucket",
					SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
						gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
						return nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				err = drv.DeleteSnapshot(
					context.Background(),
					GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
					SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
				)
				if err == nil {
					t.Fatalf("expected DeleteSnapshot to refuse mismatched GCS location, got nil error")
				}
				if len(gcsDeletes) != 0 {
					t.Fatalf("refused location must not delete any GCS objects, got %v", gcsDeletes)
				}
				if len(crDeletes) != 0 {
					t.Fatalf("refused location must fail closed before deleting CRs, got %v", crDeletes)
				}
			})
		}
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type stubGCSAndMetadataRT struct {
	onReq func(*http.Request)
}

func (s *stubGCSAndMetadataRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.onReq != nil {
		s.onReq(r)
	}
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Host == "metadata.google.internal":
		_, _ = rec.WriteString(`{"access_token":"tok","expires_in":3600}`)
	case r.Method == http.MethodGet && r.URL.Host == "storage.googleapis.com":
		_, _ = rec.WriteString(`{"items":[{"name":"snapshots/gw-1/ps-gw-1-5/mem.bin","generation":"1"}]}`)
	case r.Method == http.MethodDelete && r.URL.Host == "storage.googleapis.com":
		rec.WriteHeader(http.StatusNoContent)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}
