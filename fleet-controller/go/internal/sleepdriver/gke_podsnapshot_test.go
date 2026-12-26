package sleepdriver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestGKEPodSnapshotFreezeAndRestoreHappyPath(t *testing.T) {
	var mu sync.Mutex
	var createdTrigger map[string]any
	var triggerPolls int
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
			writeJSONResp(w, http.StatusCreated, createdTrigger)

		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-starter-1-e42":
			triggerPolls++
			status := map[string]any{}
			if triggerPolls >= 2 {
				status["snapshotCreated"] = map[string]any{"name": "ps-gw-starter-1-42"}
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"apiVersion": "podsnapshot.gke.io/v1",
				"kind":       "PodSnapshotManualTrigger",
				"metadata":   map[string]any{"name": "snap-gw-starter-1-e42", "namespace": "prod"},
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
			if createdTrigger == nil {
				// Pre-freeze pod discovery / rollout fence check.
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-starter-1-abc", "uid": "uid-old"},
							"spec":     map[string]any{"nodeName": "gke-n2-spot-node-1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.10",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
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

	// Verify restore patch carried ps-name annotation.
	if len(deploymentPatches) != 2 {
		t.Fatalf("deploymentPatches len = %d, want 2", len(deploymentPatches))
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
				"metadata": map[string]any{"name": "snap-gw-1-e3"},
				"status":   map[string]any{"snapshotCreated": map[string]any{"name": "ps-slow"}},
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

	t.Run("cleans up orphan snapshot only on deterministic 4xx scale rejection", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-2-abc", "uid": "uid-2"},
							"status":   map[string]any{"phase": "Running"},
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-2-e9":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-2-9"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-2-9":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"ready": true},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("forbidden"))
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
			GatewayID: "gw-2", Namespace: "prod", PodName: "octogee-gateway-gw-2-abc", PodUID: "uid-2", SleepEpoch: 9,
		})
		if err == nil {
			t.Fatal("expected Freeze to fail on 403 scale rejection")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deleted) != 2 {
			t.Fatalf("expected cleanup of both PodSnapshot and trigger on deterministic 403 rejection, got %v", deleted)
		}
	})

	t.Run("preserves ready snapshot on ambiguous/timed-out scale error even if GET still sees replicas=1", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		// Server still reports replicas=1 when client times out (simulating a delayed
		// PATCH that commits at the API server moments later).
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-2b-abc", "uid": "uid-2b"},
							"status":   map[string]any{"phase": "Running"},
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-2b-e11":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-2b-11"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-2b-11":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"ready": true},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2b":
				w.WriteHeader(http.StatusGatewayTimeout)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2b":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-2b"},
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

	t.Run("preserves ready snapshot on 404 concurrent Deployment deletion", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		patchReached := false
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-404-abc", "uid": "uid-404"},
							"status":   map[string]any{"phase": "Running"},
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-404-e12":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-404-12"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-404-12":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"ready": true},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-404":
				patchReached = true
				w.WriteHeader(http.StatusNotFound)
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
			GatewayID: "gw-404", Namespace: "prod", PodName: "octogee-gateway-gw-404-abc", PodUID: "uid-404", SleepEpoch: 12,
		})
		if err == nil || !kube.IsNotFoundError(err) {
			t.Fatalf("Freeze err = %v, want Kubernetes 404 NotFound error from scale PATCH", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !patchReached {
			t.Fatal("expected Freeze to reach Deployment scale PATCH before failing with 404")
		}
		if len(deleted) != 0 {
			t.Fatalf("expected snapshot preserved on 404 concurrent deployment deletion, but deleted %v", deleted)
		}
	})

	t.Run("preserves ready snapshot when waitForZeroRunningPods times out after scale-to-zero", func(t *testing.T) {
		var mu sync.Mutex
		var deleted []string
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				// Pod stays Running before and after Deployment scale-to-zero committed.
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-3-abc", "uid": "uid-3"},
							"status":   map[string]any{"phase": "Running"},
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-3-e10":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-3-10"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-3-10":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"status": map[string]any{"ready": true},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-3":
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodDelete:
				deleted = append(deleted, r.URL.Path)
				w.WriteHeader(http.StatusOK)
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
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		_, err = drv.Freeze(ctx, GatewaySleepTarget{
			GatewayID: "gw-3", Namespace: "prod", PodName: "octogee-gateway-gw-3-abc", PodUID: "uid-3", SleepEpoch: 10,
		})
		if err == nil {
			t.Fatal("expected Freeze to time out waiting for zero running pods")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deleted) != 0 {
			t.Fatalf("expected snapshot preserved after scale-to-zero committed, but deleted %v", deleted)
		}
	})
}

func TestInspectGatewayWorkloadAndScaleToZero(t *testing.T) {
	var mu sync.Mutex
	depExists := true
	depUID := "dep-uid-1"
	depRV := "1001"
	replicas := 1
	podRunning := true
	podReady := true
	scalePatches := 0
	postPatchPodPolls := 0

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-insp":
			if !depExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-insp", "uid": depUID, "resourceVersion": depRV},
				"spec":     map[string]any{"replicas": replicas},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-insp":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode scale patch: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			spec, _ := body["spec"].(map[string]any)
			rep, ok := spec["replicas"].(float64)
			if !ok || int(rep) != 0 {
				t.Errorf("unexpected scale PATCH payload: %v, want spec.replicas=0", body)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			meta, _ := body["metadata"].(map[string]any)
			if meta["uid"] != depUID || meta["resourceVersion"] != depRV {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict","message":"deployment uid or resourceVersion mismatch"}`))
				return
			}
			scalePatches++
			if !depExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			replicas = 0
			depRV = "1002"
			// Keep pod active for the first post-PATCH pod list poll so the test
			// proves ScaleGatewayToZero polls until zero running pods remain.
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			if replicas == 0 && podRunning {
				postPatchPodPolls++
				if postPatchPodPolls >= 2 {
					podRunning = false
					podReady = false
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
			writeJSONResp(w, http.StatusOK, map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-insp-pod", "uid": "uid-insp"},
						"status": map[string]any{
							"phase":      "Running",
							"podIP":      "10.4.2.50",
							"conditions": conds,
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	client := newFakeKubeClient(t, k8sHandler, "prod")

	// 1. Running + Ready pod is detected with origin, UID, and resourceVersion.
	st, err := InspectGatewayWorkload(context.Background(), client, "prod", "gw-insp", 3001)
	if err != nil {
		t.Fatalf("InspectGatewayWorkload: %v", err)
	}
	if !st.DeploymentExists || st.DeploymentUID != "dep-uid-1" || st.DeploymentResourceVersion != "1001" ||
		st.Replicas != 1 || st.ActivePods != 1 || st.IsFullyStopped() ||
		st.ReadyPod == nil || st.ReadyPod.Origin != "http://10.4.2.50:3001" || st.ReadyPod.UID != "uid-insp" {
		t.Fatalf("unexpected running status: %+v", st)
	}

	// 2. ScaleGatewayToZero patches replicas=0 bound to UID+RV and polls until zero active pods remain.
	if err := ScaleGatewayToZero(context.Background(), client, "prod", "gw-insp", 2*time.Millisecond); err != nil {
		t.Fatalf("ScaleGatewayToZero: %v", err)
	}
	mu.Lock()
	gotPostPatchPolls := postPatchPodPolls
	mu.Unlock()
	if gotPostPatchPolls < 2 {
		t.Fatalf("postPatchPodPolls = %d, want >= 2 (must poll until terminating pod exits)", gotPostPatchPolls)
	}
	st, err = InspectGatewayWorkload(context.Background(), client, "prod", "gw-insp", 3001)
	if err != nil {
		t.Fatalf("InspectGatewayWorkload after scale-to-0: %v", err)
	}
	if !st.IsFullyStopped() || st.ReadyPod != nil || scalePatches != 1 {
		t.Fatalf("unexpected stopped status: %+v scalePatches=%d", st, scalePatches)
	}

	// 2b. ScaleGatewayToZeroBound rejects scaling down a replacement Deployment
	// created under the same name with a new UID/RV while cleanup PATCH is pending.
	t.Run("ScaleGatewayToZeroBound rejects replaced Deployment with 409 Conflict", func(t *testing.T) {
		var rMu sync.Mutex
		currentUID := "dep-uid-old"
		currentRV := "2001"
		currentReplicas := 1
		patchCalls := 0
		replaceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			if r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-repl" {
				patchCalls++
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				meta, _ := body["metadata"].(map[string]any)
				if meta["uid"] != currentUID || meta["resourceVersion"] != currentRV {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"reason":"Conflict","message":"replacement deployment uid/rv mismatch"}`))
					return
				}
				currentReplicas = 0
				writeJSONResp(w, http.StatusOK, map[string]any{})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		// Deployment was replaced by a newer wake while cleanup PATCH was pending.
		currentUID = "dep-uid-new"
		currentRV = "2002"
		replaceClient := newFakeKubeClient(t, replaceHandler, "prod")
		err := ScaleGatewayToZeroBound(context.Background(), replaceClient, "prod", "gw-repl", 2*time.Millisecond, "dep-uid-old", "2001")
		if err == nil || !kube.IsConflictError(err) {
			t.Fatalf("ScaleGatewayToZeroBound err = %v, want 409 Conflict", err)
		}
		if patchCalls != 1 || currentReplicas != 1 {
			t.Fatalf("replacement deployment must remain at replicas=1: patchCalls=%d replicas=%d", patchCalls, currentReplicas)
		}
	})

	// 3. Missing Deployment (404) with 0 active pods is fully stopped and ScaleGatewayToZero succeeds.
	mu.Lock()
	depExists = false
	mu.Unlock()
	if err := ScaleGatewayToZero(context.Background(), client, "prod", "gw-insp", 2*time.Millisecond); err != nil {
		t.Fatalf("ScaleGatewayToZero on missing deployment: %v", err)
	}
	st, err = InspectGatewayWorkload(context.Background(), client, "prod", "gw-insp", 3001)
	if err != nil || !st.IsFullyStopped() || st.DeploymentExists {
		t.Fatalf("missing deployment status = (%+v, %v), want DeploymentExists=false IsFullyStopped=true", st, err)
	}

	// 3b. Concurrent scale-up occurring during/after Pod LIST (empty) is caught
	// by the post-LIST Deployment recheck GET so IsFullyStopped() is false.
	t.Run("recheck Deployment catches concurrent scale-up after initial replicas=0", func(t *testing.T) {
		var rMu sync.Mutex
		depGets := 0
		simReplicas := 0
		simRV := "3001"
		podListed := false
		getAfterPodList := false
		raceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-race-up":
				depGets++
				if podListed {
					getAfterPodList = true
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-race-up", "uid": "uid-race-up", "resourceVersion": simRV},
					"spec":     map[string]any{"replicas": simReplicas},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				// Concurrent scale-up happens as Pod LIST runs (before the new pod appears).
				podListed = true
				simReplicas = 1
				simRV = "3002"
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		raceClient := newFakeKubeClient(t, raceHandler, "prod")
		raceSt, err := InspectGatewayWorkload(context.Background(), raceClient, "prod", "gw-race-up", 3001)
		if err != nil {
			t.Fatalf("InspectGatewayWorkload: %v", err)
		}
		if raceSt.IsFullyStopped() || !raceSt.DeploymentExists || raceSt.Replicas != 1 || depGets < 2 || !podListed || !getAfterPodList {
			t.Fatalf("concurrent scale-up status = %+v depGets=%d podListed=%v getAfterPodList=%v, want Replicas=1 IsFullyStopped=false depGets>=2 after pod list",
				raceSt, depGets, podListed, getAfterPodList)
		}
	})

	// 3c. Scale-up followed by scale-down (RV advances while replicas return to 0
	// and a pod becomes active) triggers repeat inspection instead of returning
	// IsFullyStopped() == true prematurely.
	t.Run("recheck Deployment RV change after scale-up then scale-down repeats inspection and catches started pod", func(t *testing.T) {
		var rMu sync.Mutex
		podLists := 0
		simRV := "4001"
		raceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-bounce":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-bounce", "uid": "uid-bounce", "resourceVersion": simRV},
					"spec":     map[string]any{"replicas": 0},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				podLists++
				if podLists == 1 {
					// First LIST returns empty while a scale-up+scale-down advances RV to 4003.
					simRV = "4003"
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				// Second LIST (after RV drift repeats inspection) observes the active pod.
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-bounce-pod", "uid": "uid-bounce-pod"},
							"status":   map[string]any{"phase": "Running", "podIP": "10.4.2.90"},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		bounceClient := newFakeKubeClient(t, raceHandler, "prod")
		bounceSt, err := InspectGatewayWorkload(context.Background(), bounceClient, "prod", "gw-bounce", 3001)
		if err != nil {
			t.Fatalf("InspectGatewayWorkload: %v", err)
		}
		if bounceSt.IsFullyStopped() || bounceSt.ActivePods != 1 || podLists != 2 {
			t.Fatalf("scale-bounce status = %+v podLists=%d, want ActivePods=1 IsFullyStopped=false podLists=2", bounceSt, podLists)
		}
	})

	// 4. Two competing Ready pods during rollout mark AmbiguousRollout=true and
	// leave ReadyPod=nil in BOTH pod list orders.
	oldReady := map[string]any{
		"metadata": map[string]any{"name": "octogee-gateway-gw-roll-old", "uid": "uid-old"},
		"status": map[string]any{
			"phase":      "Running",
			"podIP":      "10.4.2.51",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}
	newReady := map[string]any{
		"metadata": map[string]any{"name": "octogee-gateway-gw-roll-new", "uid": "uid-new"},
		"status": map[string]any{
			"phase":      "Running",
			"podIP":      "10.4.2.52",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}
	for _, tc := range []struct {
		name  string
		items []any
	}{
		{"old-then-new", []any{oldReady, newReady}},
		{"new-then-old", []any{newReady, oldReady}},
	} {
		t.Run("ambiguous rollout "+tc.name, func(t *testing.T) {
			rollHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-roll":
					writeJSONResp(w, http.StatusOK, map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-roll"},
						"spec":     map[string]any{"replicas": 1},
					})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
					writeJSONResp(w, http.StatusOK, map[string]any{"items": tc.items})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			rollClient := newFakeKubeClient(t, rollHandler, "prod")
			rollSt, err := InspectGatewayWorkload(context.Background(), rollClient, "prod", "gw-roll", 3001)
			if err != nil {
				t.Fatalf("InspectGatewayWorkload: %v", err)
			}
			if !rollSt.AmbiguousRollout || rollSt.ReadyPod != nil || rollSt.ActivePods != 2 || rollSt.IsFullyStopped() {
				t.Fatalf("ambiguous rollout status = %+v, want AmbiguousRollout=true ReadyPod=nil ActivePods=2", rollSt)
			}
		})
	}

	// 5. Deployment A replaced by Deployment B during pod LIST (when live)
	// repeats inspection so Deployment A's UID/RV is never paired with Deployment B's pod.
	t.Run("Deployment replaced during live pod LIST repeats inspection and returns consistent Deployment B identity", func(t *testing.T) {
		var rMu sync.Mutex
		depUID := "dep-uid-A"
		depRV := "5001"
		podLists := 0
		swapHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rMu.Lock()
			defer rMu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-swap-live":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-swap-live", "uid": depUID, "resourceVersion": depRV},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				podLists++
				if podLists == 1 {
					// Deployment A is replaced by Deployment B while pods are listed!
					depUID = "dep-uid-B"
					depRV = "5002"
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-swap-live-pod-b", "uid": "uid-pod-b"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.95",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		swapClient := newFakeKubeClient(t, swapHandler, "prod")
		swapSt, err := InspectGatewayWorkload(context.Background(), swapClient, "prod", "gw-swap-live", 3001)
		if err != nil {
			t.Fatalf("InspectGatewayWorkload: %v", err)
		}
		if swapSt.DeploymentUID != "dep-uid-B" || swapSt.DeploymentResourceVersion != "5002" ||
			swapSt.ReadyPod == nil || swapSt.ReadyPod.UID != "uid-pod-b" || podLists != 2 {
			t.Fatalf("live replacement status = %+v podLists=%d, want DeploymentUID=dep-uid-B RV=5002 pod=uid-pod-b podLists=2", swapSt, podLists)
		}
	})
}

func TestGKEPodSnapshotFreezeRecoversExistingReadyTriggerAfterPodGone(t *testing.T) {
	var mu sync.Mutex
	scalePatches := 0
	triggerCreates := 0
	triggerName := manualTriggerName("gw-retry-snap", 9)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == podSnapshotTriggerPath("prod", triggerName):
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{
					"name": triggerName,
					"labels": map[string]any{
						"gateway-id":             "gw-retry-snap",
						"octogee.ai/sleep-epoch": "9",
					},
				},
				"spec": map[string]any{"targetPod": "octogee-gateway-gw-retry-snap-pod"},
				"status": map[string]any{
					"snapshotName": "snap-gw-retry-9",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == podSnapshotPath("prod", "snap-gw-retry-9"):
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "snap-gw-retry-9"},
				"status": map[string]any{
					"nodeName": "gke-node-7",
					"conditions": []any{
						map[string]any{"type": "Ready", "status": "True"},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == podSnapshotTriggerCollectionPath("prod"):
			triggerCreates++
			writeJSONResp(w, http.StatusCreated, map[string]any{})
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-retry-snap":
			scalePatches++
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			// Source pod already terminated during earlier ambiguous scale-to-0.
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client:       newFakeKubeClient(t, handler, "prod"),
		PollInterval: 2 * time.Millisecond,
		Now:          func() time.Time { return time.UnixMilli(1_800_000_000_000) },
	})
	if err != nil {
		t.Fatalf("NewGKEPodSnapshotDriver: %v", err)
	}
	ref, err := drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID:   "gw-retry-snap",
		Namespace:   "prod",
		PodName:     "octogee-gateway-gw-retry-snap-pod",
		SleepEpoch:  9,
		Release:     3,
		PayloadHash: "hash-3",
	})
	if err != nil {
		t.Fatalf("Freeze retry recovery: %v", err)
	}
	if ref.ID != "snap-gw-retry-9" || ref.NodeHint != "gke-node-7" || triggerCreates != 0 || scalePatches != 1 {
		t.Fatalf("unexpected retry ref=%+v triggerCreates=%d scalePatches=%d", ref, triggerCreates, scalePatches)
	}
}
