package sleepdriver

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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
	var deletedPreconds []string
	crPresent := true
	triggerPresent := false
	failDelete := false
	failGet := false

	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
			if failGet {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if !crPresent {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-1"},
				"status": map[string]any{
					"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
			if !triggerPresent {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "snap-gw-1-e5", "uid": "trig-uid-1"},
			})
		case r.Method == http.MethodDelete:
			var opts map[string]any
			_ = json.NewDecoder(r.Body).Decode(&opts)
			if pre, _ := opts["preconditions"].(map[string]any); pre != nil {
				uid, _ := pre["uid"].(string)
				deletedPreconds = append(deletedPreconds, r.URL.Path+"#"+uid)
			}
			deletedPaths = append(deletedPaths, r.URL.Path)
			if failDelete {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/ps-gw-1-5") {
				crPresent = false
			}
			if strings.HasSuffix(r.URL.Path, "/snap-gw-1-e5") {
				triggerPresent = false
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
		Client: newFakeKubeClient(t, k8sHandler, "prod"),
		SnapshotGCSDeleter: func(_ context.Context, _, _ string) error {
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	target := GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5}
	ref := SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"}

	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("DeleteSnapshot err = %v, want nil (404 trigger treated as idempotent)", err)
	}
	if len(deletedPaths) != 1 || deletedPaths[0] != "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5" {
		t.Fatalf("deletedPaths = %v, want only podsnapshots/ps-gw-1-5", deletedPaths)
	}
	if len(deletedPreconds) != 1 || deletedPreconds[0] != "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5#ps-uid-1" {
		t.Fatalf("deletedPreconds = %v, want UID precondition ps-uid-1", deletedPreconds)
	}

	// Second call when CR and trigger are already absent is idempotent.
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("second DeleteSnapshot err = %v, want nil", err)
	}

	// 500 Internal Server Error on GET must fail closed.
	mu.Lock()
	failGet = true
	mu.Unlock()
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
		t.Fatal("expected DeleteSnapshot to fail closed on GET HTTP 500")
	}

	// 500 Internal Server Error on DELETE must fail closed.
	mu.Lock()
	failGet = false
	crPresent = true
	failDelete = true
	mu.Unlock()
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
		t.Fatal("expected DeleteSnapshot to fail closed on DELETE HTTP 500")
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
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	var mu sync.Mutex
	var patches []map[string]any
	var deletedCRPaths []string
	var gcsDeletes []string
	var gcsFail error
	depReplicas := 0
	depAnnotation := "ps-gw-1-5"
	depRV := "4001"
	var onPatchConflict func() bool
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
				t.Errorf("decode patch: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			patches = append(patches, body)
			if onPatchConflict != nil && onPatchConflict() {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-5"},
				"status": map[string]any{
					"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": "snap-gw-1-e5", "uid": "trig-uid-5"},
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

	// Guard 1: Running Deployment (replicas > 0) MUST NOT be patched and reports cleared=false.
	mu.Lock()
	depReplicas = 1
	depAnnotation = "ps-gw-1-5"
	mu.Unlock()
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || cleared {
		t.Fatalf("ClearRestoreAnnotation while running = (%v, %v), want (false, nil)", cleared, err)
	}
	mu.Lock()
	if len(patches) != 0 {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation patched a running Deployment (replicas=1): %v", patches)
	}
	mu.Unlock()

	// Guard 2: Scaled to 0 but annotation already names a newer snapshot MUST NOT be patched and reports cleared=true.
	mu.Lock()
	depReplicas = 0
	depAnnotation = "ps-gw-1-6"
	mu.Unlock()
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || !cleared {
		t.Fatalf("ClearRestoreAnnotation mismatched snapshot = (%v, %v), want (true, nil)", cleared, err)
	}
	mu.Lock()
	if len(patches) != 0 {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation erased newer snapshot annotation ps-gw-1-6: %v", patches)
	}
	mu.Unlock()

	// Guard 3: Scaled to 0 with matching annotation, but active pod still exists MUST NOT be patched and reports cleared=false.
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
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || cleared {
		t.Fatalf("ClearRestoreAnnotation with active pod = (%v, %v), want (false, nil)", cleared, err)
	}
	mu.Lock()
	if len(patches) != 0 {
		mu.Unlock()
		t.Fatalf("ClearRestoreAnnotation patched while active pod remained: %v", patches)
	}
	activePods = nil
	mu.Unlock()

	// Guard 4: Scaled to 0 with 0 active pods and matching snapshot clears annotation with UID+RV preconditions.
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || !cleared {
		t.Fatalf("ClearRestoreAnnotation = (%v, %v), want (true, nil)", cleared, err)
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

	// Guard 5a: Transient 409 Conflict (RV bump while still stopped with matching annotation) retries and succeeds.
	patches = nil
	conflictsLeft := 1
	onPatchConflict = func() bool {
		if conflictsLeft > 0 {
			conflictsLeft--
			depRV = "4002"
			return true
		}
		return false
	}
	mu.Unlock()
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || !cleared {
		t.Fatalf("ClearRestoreAnnotation transient 409 retry = (%v, %v), want (true, nil)", cleared, err)
	}
	mu.Lock()
	if len(patches) != 2 {
		mu.Unlock()
		t.Fatalf("transient 409 patches=%d, want 2 (initial 409 + retry)", len(patches))
	}
	retryMeta, _ := patches[1]["metadata"].(map[string]any)
	if retryMeta["resourceVersion"] != "4002" {
		mu.Unlock()
		t.Fatalf("retry patch resourceVersion=%v, want 4002", retryMeta["resourceVersion"])
	}

	// Guard 5b: 409 Conflict followed by concurrent Deployment scale-up stops cleanly with cleared=false without mutating running Deployment.
	patches = nil
	onPatchConflict = func() bool {
		depReplicas = 1
		depRV = "4003"
		return true
	}
	mu.Unlock()
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || cleared {
		t.Fatalf("ClearRestoreAnnotation 409->scale-up = (%v, %v), want (false, nil)", cleared, err)
	}
	mu.Lock()
	if len(patches) != 1 {
		mu.Unlock()
		t.Fatalf("409->scale-up patches=%d, want 1", len(patches))
	}

	// Guard 5c: 409 Conflict followed by annotation change to newer snapshot stops cleanly with cleared=true without erasing newer annotation.
	patches = nil
	depReplicas = 0
	depAnnotation = "ps-gw-1-5"
	onPatchConflict = func() bool {
		depAnnotation = "ps-gw-1-6"
		depRV = "4004"
		return true
	}
	mu.Unlock()
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err != nil || !cleared {
		t.Fatalf("ClearRestoreAnnotation 409->annotation-change = (%v, %v), want (true, nil)", cleared, err)
	}
	mu.Lock()
	if len(patches) != 1 {
		mu.Unlock()
		t.Fatalf("409->annotation-change patches=%d, want 1", len(patches))
	}

	// Guard 5d: Persistent 409 Conflict while Deployment stays stopped with matching stale annotation fails after bounded retries.
	patches = nil
	depReplicas = 0
	depAnnotation = "ps-gw-1-5"
	onPatchConflict = func() bool {
		return true
	}
	mu.Unlock()
	if cleared, err := drv.ClearRestoreAnnotation(context.Background(), target, "ps-gw-1-5"); err == nil || cleared {
		t.Fatalf("ClearRestoreAnnotation persistent 409 = (%v, %v), want (false, non-nil err)", cleared, err)
	}
	mu.Lock()
	if len(patches) != maxClearRestoreAnnotationAttempts {
		mu.Unlock()
		t.Fatalf("persistent 409 patches=%d, want %d", len(patches), maxClearRestoreAnnotationAttempts)
	}
	onPatchConflict = nil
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
		mu.Unlock()
		t.Fatalf("CRs deleted despite GCS failure: %v", deletedCRPaths)
	}
	gcsFail = nil
	mu.Unlock()

	// Succeeding GCS deletion deletes backing objects AND exact PodSnapshot + PodSnapshotManualTrigger CR paths.
	if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
		t.Fatalf("DeleteSnapshot err = %v", err)
	}
	mu.Lock()
	if len(gcsDeletes) != 1 || gcsDeletes[0] != "snap-bucket/snapshots/gw-1/ps-gw-1-5" {
		mu.Unlock()
		t.Fatalf("gcsDeletes = %v, want [snap-bucket/snapshots/gw-1/ps-gw-1-5]", gcsDeletes)
	}
	wantCRPaths := []string{
		"/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5",
		"/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5",
	}
	if len(deletedCRPaths) != len(wantCRPaths) || deletedCRPaths[0] != wantCRPaths[0] || deletedCRPaths[1] != wantCRPaths[1] {
		mu.Unlock()
		t.Fatalf("deletedCRPaths = %v, want %v", deletedCRPaths, wantCRPaths)
	}
	mu.Unlock()

	// Even when StorageBucket is unset, NewGKEPodSnapshotDriver initializes default GCS deleter
	// so gs:// URIs in PodSnapshot.status still delete backing GCS objects.
	var gcsRequests []string
	var gcsDeleteQueries []url.Values
	gcsStub := &stubGCSAndMetadataRT{
		liveGenByName: map[string]string{
			"snapshots/gw-1/ps-gw-1-5/mem.bin": "1",
		},
		onReq: func(r *http.Request) {
			gcsRequests = append(gcsRequests, r.Method+" "+r.URL.String())
			if r.Method == http.MethodDelete && r.URL.Host == "storage.googleapis.com" {
				gcsDeleteQueries = append(gcsDeleteQueries, r.URL.Query())
			}
		},
	}
	httpRT := http.Client{Transport: gcsStub}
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
	if len(gcsDeleteQueries) != 1 || gcsDeleteQueries[0].Get("generation") != "1" || gcsDeleteQueries[0].Has("ifGenerationMatch") {
		t.Fatalf("gcsDeleteQueries = %v, want single delete with generation=1 and no ifGenerationMatch", gcsDeleteQueries)
	}
	gcsStub.mu.Lock()
	_, stillExists := gcsStub.liveGenByName["snapshots/gw-1/ps-gw-1-5/mem.bin"]
	gcsStub.mu.Unlock()
	if stillExists {
		t.Fatal("expected snapshots/gw-1/ps-gw-1-5/mem.bin to be removed from fake GCS store")
	}
}

func TestGKEPodSnapshotGCSDeletionPrefixBoundary(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	type bucketObj struct {
		Name       string `json:"name"`
		Generation string `json:"generation"`
		Live       bool   `json:"-"`
	}

	cases := []struct {
		name              string
		podSnapSpec       map[string]any
		podSnapStatus     map[string]any
		storageConfigName string
		storageConfigObj  map[string]any
		defaultBucket     string
		objects           []bucketObj
		wantDeleted       map[string]string
		wantRemaining     map[string]bool
	}{
		{
			name: "nested path deletes multi-generation and archived-only objects under exact prefix only",
			podSnapStatus: map[string]any{
				"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
			},
			objects: []bucketObj{
				{Name: "snapshots/gw-1/ps-gw-1-5", Generation: "1", Live: false},
				{Name: "snapshots/gw-1/ps-gw-1-5", Generation: "2", Live: true},
				{Name: "snapshots/gw-1/ps-gw-1-5/mem.bin", Generation: "3", Live: true},
				{Name: "snapshots/gw-1/ps-gw-1-5/pages/0.bin", Generation: "4", Live: true},
				{Name: "snapshots/gw-1/ps-gw-1-5/archived.bin", Generation: "5", Live: false},
				{Name: "snapshots/gw-1/ps-gw-1-5/archived.bin", Generation: "6", Live: false},
				{Name: "snapshots/gw-1/ps-gw-1-50", Generation: "10", Live: true},
				{Name: "snapshots/gw-1/ps-gw-1-50/mem.bin", Generation: "11", Live: true},
				{Name: "snapshots/gw-1/ps-gw-1-51", Generation: "20", Live: true},
				{Name: "snapshots/gw-1/ps-gw-1-51/mem.bin", Generation: "21", Live: true},
			},
			wantDeleted: map[string]string{
				"snapshots/gw-1/ps-gw-1-5#1":              "1",
				"snapshots/gw-1/ps-gw-1-5#2":              "2",
				"snapshots/gw-1/ps-gw-1-5/mem.bin#3":      "3",
				"snapshots/gw-1/ps-gw-1-5/pages/0.bin#4":  "4",
				"snapshots/gw-1/ps-gw-1-5/archived.bin#5": "5",
				"snapshots/gw-1/ps-gw-1-5/archived.bin#6": "6",
			},
			wantRemaining: map[string]bool{
				"snapshots/gw-1/ps-gw-1-50#10":         true,
				"snapshots/gw-1/ps-gw-1-50/mem.bin#11": true,
				"snapshots/gw-1/ps-gw-1-51#20":         true,
				"snapshots/gw-1/ps-gw-1-51/mem.bin#21": true,
			},
		},
		{
			name:              "folder-prefixed PodSnapshotStorageConfig deletes folder/ps-gw-1-5 without touching siblings or root",
			podSnapStatus:     map[string]any{},
			storageConfigName: "octogee-gateway-snapshots",
			storageConfigObj: map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-snapshots"},
				"spec": map[string]any{
					"snapshotStorageConfig": map[string]any{
						"gcs": map[string]any{
							"bucket": "snap-bucket",
							"path":   "pod-snapshots/cluster-a",
						},
					},
				},
			},
			defaultBucket: "snap-bucket",
			objects: []bucketObj{
				{Name: "pod-snapshots/cluster-a/ps-gw-1-5", Generation: "1", Live: false},
				{Name: "pod-snapshots/cluster-a/ps-gw-1-5", Generation: "2", Live: true},
				{Name: "pod-snapshots/cluster-a/ps-gw-1-5/checkpoint.img", Generation: "3", Live: false},
				{Name: "pod-snapshots/cluster-a/ps-gw-1-50", Generation: "4", Live: true},
				{Name: "pod-snapshots/cluster-a/ps-gw-1-50/checkpoint.img", Generation: "5", Live: true},
				{Name: "ps-gw-1-5", Generation: "6", Live: true},
				{Name: "ps-gw-1-5/unrelated.img", Generation: "7", Live: true},
			},
			wantDeleted: map[string]string{
				"pod-snapshots/cluster-a/ps-gw-1-5#1":                "1",
				"pod-snapshots/cluster-a/ps-gw-1-5#2":                "2",
				"pod-snapshots/cluster-a/ps-gw-1-5/checkpoint.img#3": "3",
			},
			wantRemaining: map[string]bool{
				"pod-snapshots/cluster-a/ps-gw-1-50#4":                true,
				"pod-snapshots/cluster-a/ps-gw-1-50/checkpoint.img#5": true,
				"ps-gw-1-5#6":               true,
				"ps-gw-1-5/unrelated.img#7": true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			remaining := make(map[string]bucketObj, len(tc.objects))
			liveGenByName := make(map[string]string)
			for _, obj := range tc.objects {
				remaining[obj.Name+"#"+obj.Generation] = obj
				if obj.Live {
					liveGenByName[obj.Name] = obj.Generation
				}
			}
			deletedQueries := map[string]url.Values{}
			var attemptedDeletes []string

			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
					doc := map[string]any{
						"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-boundary"},
						"status":   tc.podSnapStatus,
					}
					if tc.podSnapSpec != nil {
						doc["spec"] = tc.podSnapSpec
					}
					writeJSONResp(w, http.StatusOK, doc)
				case r.Method == http.MethodGet && tc.storageConfigName != "" && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotstorageconfigs/"+tc.storageConfigName:
					writeJSONResp(w, http.StatusOK, tc.storageConfigObj)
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
					includeVersions := r.URL.Query().Get("versions") == "true"
					mu.Lock()
					var items []bucketObj
					for _, obj := range remaining {
						if !includeVersions && !obj.Live {
							continue
						}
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
					q := r.URL.Query()
					mu.Lock()
					gen := q.Get("generation")
					if gen == "" {
						gen = liveGenByName[objName]
					}
					key := objName + "#" + gen
					attemptedDeletes = append(attemptedDeletes, key)
					if q.Has("ifGenerationMatch") {
						liveGen := liveGenByName[objName]
						if liveGen == "" {
							liveGen = "0"
						}
						if q.Get("ifGenerationMatch") != liveGen {
							mu.Unlock()
							rec.WriteHeader(http.StatusPreconditionFailed)
							return rec.Result(), nil
						}
					}
					if _, exists := remaining[key]; !exists {
						mu.Unlock()
						rec.WriteHeader(http.StatusNotFound)
						return rec.Result(), nil
					}
					deletedQueries[key] = q
					delete(remaining, key)
					if liveGenByName[objName] == gen {
						delete(liveGenByName, objName)
					}
					mu.Unlock()
					rec.WriteHeader(http.StatusNoContent)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})

			drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
				Client:            newFakeKubeClient(t, k8sHandler, "prod"),
				StorageConfigName: tc.storageConfigName,
				StorageBucket:     tc.defaultBucket,
				HTTPClient:        &http.Client{Transport: gcsRT},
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
			if len(deletedQueries) != len(tc.wantDeleted) {
				t.Fatalf("deleted = %v, want %v", deletedQueries, tc.wantDeleted)
			}
			for key, wantGen := range tc.wantDeleted {
				q, ok := deletedQueries[key]
				if !ok {
					t.Errorf("expected object %s to be deleted", key)
					continue
				}
				if gotGen := q.Get("generation"); gotGen != wantGen {
					t.Errorf("object %s DELETE generation = %q, want %q", key, gotGen, wantGen)
				}
				if q.Has("ifGenerationMatch") {
					t.Errorf("object %s DELETE unexpectedly set ifGenerationMatch=%q", key, q.Get("ifGenerationMatch"))
				}
			}
			for key := range tc.wantRemaining {
				if _, stillPresent := remaining[key]; !stillPresent {
					t.Errorf("overlapping snapshot object %s was erroneously deleted", key)
				}
			}
			for _, attempted := range attemptedDeletes {
				if _, isSibling := tc.wantRemaining[attempted]; isSibling {
					t.Errorf("unexpected sibling DELETE attempted for %s (all attempted=%v)", attempted, attemptedDeletes)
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
				name: "status.snapshotPath wins over the other fields",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"spec":     map[string]any{"storageLocation": "gs://spec-bucket/ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
						"gcsPath":      "gs://second-bucket/ps-gw-1-5",
						"location":     "gs://third-bucket/ps-gw-1-5",
						"gcsBucket":    "fourth-bucket",
						"gcsPrefix":    "ps-gw-1-5",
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
						"gcsPrefix": "snapshots/gw-1/ps-gw-1-5/",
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
				newDriver := func() *GKEPodSnapshotDriver {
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
					return drv
				}
				kept := newDriver()
				// Go randomizes map iteration, so a choice that follows it needs several reads to show,
				// from one driver and from new ones.
				for i := range 32 {
					drv := kept
					if i%2 == 1 {
						drv = newDriver()
					}
					gcsDeletes = nil
					err := drv.DeleteSnapshot(
						context.Background(),
						GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
						SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
					)
					if err != nil {
						t.Fatalf("DeleteSnapshot err = %v", err)
					}
					if len(gcsDeletes) != 1 || gcsDeletes[0] != tc.wantTarget {
						t.Fatalf("gcsDeletes = %v, want [%s]", gcsDeletes, tc.wantTarget)
					}
				}
			})
		}
	})

	t.Run("refuses deletion when documented storage field points to a different or invalid snapshot path", func(t *testing.T) {
		cases := []struct {
			name, want string
			snap       map[string]any
		}{
			{
				name: "different snapshot ID in status.snapshotPath",
				want: "status.snapshotPath location gs://snap-bucket/snapshots/gw-1/ps-gw-1-99 does not match",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-99",
					},
				},
			},
			{
				name: "overlapping prefix snapshot ID ps-gw-1-50 in status.gcsUri",
				want: "status.gcsUri location gs://snap-bucket/snapshots/gw-1/ps-gw-1-50 does not match",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-50",
					},
				},
			},
			{
				name: "parent directory without snapshot segment in status.storageLocation",
				want: "status.storageLocation location gs://snap-bucket/snapshots/gw-1 does not match",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"storageLocation": "gs://snap-bucket/snapshots/gw-1",
					},
				},
			},
			{
				name: "path traversal segment in status.snapshotPath",
				want: "invalid GCS URI in status.snapshotPath",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5/../ps-gw-1-6",
					},
				},
			},
			{
				name: "bucket-only URI without object prefix",
				want: "invalid GCS URI in status.snapshotPath",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket",
					},
				},
			},
			{
				name: "mismatched status.gcsPrefix",
				want: "status.gcsPrefix \"snapshots/gw-1/ps-gw-1-other\" does not match",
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
				want: "spec.storageLocation location gs://snap-bucket/snapshots/gw-1/ps-gw-1-99 does not match",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"spec": map[string]any{
						"storageLocation": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-99",
					},
				},
			},
			{
				name: "leading slash in GCS URI (gs://snap-bucket//ps-gw-1-5)",
				want: "invalid GCS URI in status.snapshotPath",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket//ps-gw-1-5",
					},
				},
			},
			{
				name: "leading slash in nested GCS URI",
				want: "invalid GCS URI in status.gcsUri",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsUri": "gs://snap-bucket//snapshots/gw-1/ps-gw-1-5",
					},
				},
			},
			{
				name: "leading slash in spec GCS URI",
				want: "invalid GCS URI in spec.storageLocation",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"spec": map[string]any{
						"storageLocation": "gs://snap-bucket//ps-gw-1-5",
					},
				},
			},
			{
				name: "leading slash in status.gcsPrefix",
				want: "invalid status.gcsPrefix",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsBucket": "snap-bucket",
						"gcsPrefix": "/ps-gw-1-5",
					},
				},
			},
			{
				name: "leading slash in status.gcsPrefix without gcsBucket",
				want: "invalid status.gcsPrefix",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsPrefix": "/snapshots/gw-1/ps-gw-1-5",
					},
				},
			},
			{
				name: "double trailing slash in GCS URI",
				want: "invalid GCS URI in status.snapshotPath",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"snapshotPath": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5//",
					},
				},
			},
			{
				name: "partial status.gcsBucket without status.gcsPrefix fails closed",
				want: "without status.gcsPrefix",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsBucket": "other-bucket",
					},
				},
			},
			{
				name: "partial status.gcsPrefix mismatched snapshot name fails closed",
				want: "status.gcsPrefix \"nested/ps-gw-1-other\" does not match",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsPrefix": "nested/ps-gw-1-other",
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
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("DeleteSnapshot err = %v, want %q", err, tc.want)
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

	t.Run("handles partial status.gcsPrefix explicitly with and without default bucket", func(t *testing.T) {
		snap := map[string]any{
			"metadata": map[string]any{"name": "ps-gw-1-5"},
			"status": map[string]any{
				"gcsPrefix": "nested/ps-gw-1-5",
			},
		}

		t.Run("pairs validated status.gcsPrefix with configured default bucket instead of bucket root", func(t *testing.T) {
			var gcsDeletes []string
			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
					writeJSONResp(w, http.StatusOK, snap)
				case r.Method == http.MethodDelete:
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
			if err != nil {
				t.Fatalf("DeleteSnapshot err = %v", err)
			}
			if len(gcsDeletes) != 1 || gcsDeletes[0] != "default-bucket/nested/ps-gw-1-5" {
				t.Fatalf("gcsDeletes = %v, want [default-bucket/nested/ps-gw-1-5]", gcsDeletes)
			}
		})

		t.Run("fails closed when status.gcsPrefix has no bucket and no default bucket is configured", func(t *testing.T) {
			var gcsDeletes []string
			var crDeletes []string
			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
					writeJSONResp(w, http.StatusOK, snap)
				case r.Method == http.MethodDelete:
					crDeletes = append(crDeletes, r.URL.Path)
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
			if err == nil {
				t.Fatal("expected DeleteSnapshot to fail closed when status.gcsPrefix has no bucket and default bucket is empty")
			}
			if len(gcsDeletes) != 0 || len(crDeletes) != 0 {
				t.Fatalf("expected zero GCS/CR deletes on failure, got gcs=%v cr=%v", gcsDeletes, crDeletes)
			}
		})
	})

	t.Run("retry after PodSnapshot CR is already absent skips speculative root-level GCS deletion", func(t *testing.T) {
		var mu sync.Mutex
		crPresent := true
		trigPresent := true
		failTrigDeleteOnce := true
		trigDeleteSuccesses := 0
		trigRev := 1
		trigObj := map[string]any{
			"metadata": map[string]any{
				"name":            "snap-gw-1-e5",
				"uid":             "trig-uid-5",
				"resourceVersion": "trig-rv-1",
				"labels": map[string]any{
					"gateway-id":             "gw-1",
					"octogee.ai/sleep-epoch": "5",
				},
			},
			"status": map[string]any{
				"snapshotCreated": map[string]any{"name": "ps-gw-1-5"},
			},
		}
		var gcsDeletes []string

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				if !crPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name": "ps-gw-1-5",
						"uid":  "snap-uid-5",
						"ownerReferences": []any{
							map[string]any{"kind": "PodSnapshotManualTrigger", "name": "snap-gw-1-e5", "uid": "trig-uid-5"},
						},
					},
					"status": map[string]any{
						"snapshotPath": "gs://default-bucket/snapshots/gw-1/ps-gw-1-5",
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, trigObj)
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				applyFakeTriggerPatch(w, r, trigObj, &trigRev)
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				if !crPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				crPresent = false
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if failTrigDeleteOnce {
					failTrigDeleteOnce = false
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				trigPresent = false
				trigDeleteSuccesses++
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodDelete:
				w.WriteHeader(http.StatusNotFound)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:        newFakeKubeClient(t, k8sHandler, "prod"),
			StorageBucket: "default-bucket",
			SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
				mu.Lock()
				defer mu.Unlock()
				gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		target := GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5}
		ref := SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-5"}

		// First delete removes nested GCS prefix and PodSnapshot CR, then is interrupted on trigger DELETE (500).
		if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
			t.Fatal("expected first DeleteSnapshot to fail when trigger DELETE returns 500")
		}
		mu.Lock()
		if crPresent || !trigPresent {
			mu.Unlock()
			t.Fatalf("after interrupted attempt 1: crPresent=%v trigPresent=%v, want false and true", crPresent, trigPresent)
		}
		mu.Unlock()

		// Retry on a fresh driver (simulating restart) finds PodSnapshot CR absent (404):
		// must NOT repeat GCS delete (or fall back to default-bucket/ps-gw-1-5), and MUST delete the stamped original trigger once.
		freshDrv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:        newFakeKubeClient(t, k8sHandler, "prod"),
			StorageBucket: "default-bucket",
			SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
				mu.Lock()
				defer mu.Unlock()
				gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := freshDrv.DeleteSnapshot(context.Background(), target, ref); err != nil {
			t.Fatalf("retry DeleteSnapshot err = %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if crPresent || trigPresent {
			t.Fatalf("after retry: crPresent=%v trigPresent=%v, want both false", crPresent, trigPresent)
		}
		if trigDeleteSuccesses != 1 {
			t.Fatalf("trigDeleteSuccesses = %d, want 1", trigDeleteSuccesses)
		}
		if len(gcsDeletes) != 1 || gcsDeletes[0] != "default-bucket/snapshots/gw-1/ps-gw-1-5" {
			t.Fatalf("gcsDeletes = %v, want only [default-bucket/snapshots/gw-1/ps-gw-1-5]", gcsDeletes)
		}
	})

	t.Run("unresolved storage location fails safely without guessing root-level snapshot prefix or deleting CR", func(t *testing.T) {
		for _, tc := range []struct {
			name              string
			snap              map[string]any
			storageConfigName string
			storageConfigObj  map[string]any
		}{
			{
				name: "empty status without PodSnapshotStorageConfig",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-unres-1"},
					"status":   map[string]any{},
				},
			},
			{
				name: "relative path without PodSnapshotStorageConfig",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-unres-2"},
					"status":   map[string]any{"snapshotPath": "ps-gw-1-5"},
				},
			},
			{
				name: "PodSnapshotStorageConfig with relative status path but empty gcs.path",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-unres-3"},
					"status":   map[string]any{"snapshotPath": "ps-gw-1-5"},
				},
				storageConfigName: "no-path-config",
				storageConfigObj: map[string]any{
					"metadata": map[string]any{"name": "no-path-config"},
					"spec": map[string]any{
						"snapshotStorageConfig": map[string]any{
							"gcs": map[string]any{
								"bucket": "default-bucket",
							},
						},
					},
				},
			},
			{
				name: "whitespace-corrupted status.gcsPrefix is rejected instead of trimmed",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-unres-4"},
					"status": map[string]any{
						"gcsBucket": "default-bucket",
						"gcsPrefix": "snapshots/gw-1/ps-gw-1-5 ",
					},
				},
			},
			{
				name: "whitespace-corrupted gs:// URI is rejected instead of trimmed",
				snap: map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "ps-uid-unres-5"},
					"status": map[string]any{
						"gcsUri": "gs://default-bucket/snapshots/gw-1/ps-gw-1-5 ",
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gcsDeletes []string
				var crDeletes []string
				k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
						writeJSONResp(w, http.StatusOK, tc.snap)
					case r.Method == http.MethodGet && tc.storageConfigName != "" && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotstorageconfigs/"+tc.storageConfigName:
						writeJSONResp(w, http.StatusOK, tc.storageConfigObj)
					case r.Method == http.MethodDelete:
						crDeletes = append(crDeletes, r.URL.Path)
						writeJSONResp(w, http.StatusOK, map[string]any{})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
					Client:            newFakeKubeClient(t, k8sHandler, "prod"),
					StorageConfigName: tc.storageConfigName,
					StorageBucket:     "default-bucket",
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
					t.Fatal("expected DeleteSnapshot to fail safely for unresolved/invalid storage location")
				}
				if len(gcsDeletes) != 0 {
					t.Fatalf("unresolved location must not delete any GCS objects, got %v", gcsDeletes)
				}
				if len(crDeletes) != 0 {
					t.Fatalf("unresolved location must not delete any CRs, got %v", crDeletes)
				}
			})
		}
	})

	t.Run("interrupted DeleteSnapshot retry preserves replacement PodSnapshot with same name and new UID", func(t *testing.T) {
		var mu sync.Mutex
		curSnapUID := "snap-uid-orig-1"
		curSnapURI := "gs://snap-bucket/snapshots/gw-1/orig/ps-gw-1-5"
		curTrigUID := "trig-uid-orig-1"
		failSnapDelete := true
		origSnapDelete500Fired := false
		var origDeleteUIDSeen string
		var gcsDeletes []string
		var deletedCRs []string

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name": "ps-gw-1-5",
						"uid":  curSnapUID,
						"ownerReferences": []any{
							map[string]any{"kind": "PodSnapshotManualTrigger", "name": "snap-gw-1-e5", "uid": curTrigUID},
						},
					},
					"status": map[string]any{
						"snapshotPath": curSnapURI,
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-1-e5", "uid": curTrigUID},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				var opts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&opts)
				pre, _ := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				if wantUID != curSnapUID {
					w.WriteHeader(http.StatusConflict)
					return
				}
				if failSnapDelete {
					origDeleteUIDSeen = wantUID
					origSnapDelete500Fired = true
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				deletedCRs = append(deletedCRs, r.URL.Path+"#"+wantUID)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				var opts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&opts)
				pre, _ := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				if wantUID != curTrigUID {
					w.WriteHeader(http.StatusConflict)
					return
				}
				deletedCRs = append(deletedCRs, r.URL.Path+"#"+wantUID)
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
				gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		target := GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5}
		ref := SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"}

		// Attempt 1: deletes original GCS objects, then fails during PodSnapshot CR delete.
		if err := drv.DeleteSnapshot(context.Background(), target, ref); err == nil {
			t.Fatal("expected attempt 1 to fail when PodSnapshot DELETE returns 500")
		}
		mu.Lock()
		if !origSnapDelete500Fired || origDeleteUIDSeen != "snap-uid-orig-1" {
			mu.Unlock()
			t.Fatalf("expected injected 500 on PodSnapshot DELETE with UID snap-uid-orig-1, got fired=%v uid=%q", origSnapDelete500Fired, origDeleteUIDSeen)
		}
		// Before retry: original CR is gone and a replacement PodSnapshot + trigger are created under the same names with new UIDs and a new GCS path.
		failSnapDelete = false
		curSnapUID = "snap-uid-replacement-2"
		curSnapURI = "gs://snap-bucket/snapshots/gw-1/replacement/ps-gw-1-5"
		curTrigUID = "trig-uid-replacement-2"
		mu.Unlock()

		// Attempt 2 (retry on same driver): detects UID mismatch and preserves replacement CR, replacement trigger, and replacement GCS objects.
		if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
			t.Fatalf("retry DeleteSnapshot err = %v, want nil (superseded snapshot treated as already gone)", err)
		}

		// Attempt 3 (fresh driver simulating controller restart with explicit ref.UID): also preserves replacement CR and GCS objects.
		freshDrv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, k8sHandler, "prod"),
			SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
				mu.Lock()
				defer mu.Unlock()
				gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := freshDrv.DeleteSnapshot(context.Background(), target, SnapshotRef{
			Driver: GKEPodSnapshotDriverName,
			ID:     "ps-gw-1-5",
			UID:    "snap-uid-orig-1",
		}); err != nil {
			t.Fatalf("fresh driver retry with ref.UID err = %v, want nil", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gcsDeletes) != 1 || gcsDeletes[0] != "snap-bucket/snapshots/gw-1/orig/ps-gw-1-5" {
			t.Fatalf("gcsDeletes = %v, replacement GCS objects must not be deleted", gcsDeletes)
		}
		if len(deletedCRs) != 0 {
			t.Fatalf("replacement CRs must not be deleted, got %v", deletedCRs)
		}
	})
}

func TestGKEPodSnapshotDefaultGCSDeleterServiceAccountAuth(t *testing.T) {
	k8sHandler := func(crDeletes *[]string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5"},
					"status": map[string]any{
						"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
					},
				})
			case r.Method == http.MethodDelete:
				if crDeletes != nil {
					*crDeletes = append(*crDeletes, r.URL.Path)
				}
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}

	target := GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5}
	ref := SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"}

	t.Run("invalid GOOGLE_APPLICATION_CREDENTIALS fails closed without metadata fallback", func(t *testing.T) {
		badJSONPath := filepath.Join(t.TempDir(), "bad-sa.json")
		if err := os.WriteFile(badJSONPath, []byte(`{"not":"valid"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		truncatedJSONPath := filepath.Join(t.TempDir(), "truncated-sa.json")
		if err := os.WriteFile(truncatedJSONPath, []byte(`{"client_email": "broken`), 0o600); err != nil {
			t.Fatal(err)
		}
		missingPath := filepath.Join(t.TempDir(), "does-not-exist.json")

		for _, tc := range []struct {
			name string
			path string
		}{
			{name: "valid JSON missing required fields", path: badJSONPath},
			{name: "truncated invalid JSON syntax", path: truncatedJSONPath},
			{name: "missing credentials file", path: missingPath},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", tc.path)
				var httpCalls []string
				var crDeletes []string
				rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					httpCalls = append(httpCalls, r.Method+" "+r.URL.String())
					rec := httptest.NewRecorder()
					rec.WriteHeader(http.StatusInternalServerError)
					return rec.Result(), nil
				})
				drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
					Client:     newFakeKubeClient(t, k8sHandler(&crDeletes), "prod"),
					HTTPClient: &http.Client{Transport: rt},
				})
				if err != nil {
					t.Fatal(err)
				}
				err = drv.DeleteSnapshot(context.Background(), target, ref)
				if err == nil || !strings.Contains(err.Error(), "GOOGLE_APPLICATION_CREDENTIALS") {
					t.Fatalf("DeleteSnapshot err = %v, want GOOGLE_APPLICATION_CREDENTIALS load error", err)
				}
				if len(httpCalls) != 0 {
					t.Fatalf("invalid credentials must not fall back to metadata/HTTP calls, got %v", httpCalls)
				}
				if len(crDeletes) != 0 {
					t.Fatalf("invalid credentials must fail closed before deleting CRs, got %v", crDeletes)
				}
			})
		}
	})

	t.Run("valid GOOGLE_APPLICATION_CREDENTIALS routes token exchange through custom HTTPClient transport", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})
		saJSON, err := json.Marshal(map[string]string{
			"client_email":   "test-sa@example.iam.gserviceaccount.com",
			"private_key":    string(keyPEM),
			"private_key_id": "key-1",
			"token_uri":      "https://oauth2.test.internal/token",
		})
		if err != nil {
			t.Fatal(err)
		}
		saPath := filepath.Join(t.TempDir(), "sa.json")
		if err := os.WriteFile(saPath, saJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", saPath)

		var tokenExchanged bool
		var gcsDeleted bool
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Host == "metadata.google.internal":
				t.Errorf("unexpected metadata server request when GOOGLE_APPLICATION_CREDENTIALS is set: %s", r.URL.String())
				rec.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && r.URL.String() == "https://oauth2.test.internal/token":
				tokenExchanged = true
				_, _ = rec.WriteString(`{"access_token":"sa-access-token","expires_in":3600}`)
			case r.Method == http.MethodGet && r.URL.Host == "storage.googleapis.com":
				if got := r.Header.Get("Authorization"); got != "Bearer sa-access-token" {
					t.Errorf("GCS GET Authorization = %q, want Bearer sa-access-token", got)
				}
				_, _ = rec.WriteString(`{"items":[{"name":"snapshots/gw-1/ps-gw-1-5/mem.bin","generation":"9"}]}`)
			case r.Method == http.MethodDelete && r.URL.Host == "storage.googleapis.com":
				if got := r.Header.Get("Authorization"); got != "Bearer sa-access-token" {
					t.Errorf("GCS DELETE Authorization = %q, want Bearer sa-access-token", got)
				}
				if r.URL.Query().Get("generation") != "9" || r.URL.Query().Has("ifGenerationMatch") {
					t.Errorf("unexpected DELETE query: %v", r.URL.Query())
				}
				gcsDeleted = true
				rec.WriteHeader(http.StatusNoContent)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:     newFakeKubeClient(t, k8sHandler(nil), "prod"),
			HTTPClient: &http.Client{Transport: rt},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := drv.DeleteSnapshot(context.Background(), target, ref); err != nil {
			t.Fatalf("DeleteSnapshot err = %v", err)
		}
		if !tokenExchanged || !gcsDeleted {
			t.Fatalf("tokenExchanged=%v gcsDeleted=%v, want both true", tokenExchanged, gcsDeleted)
		}
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type stubGCSAndMetadataRT struct {
	mu            sync.Mutex
	liveGenByName map[string]string
	onReq         func(*http.Request)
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
		const marker = "/storage/v1/b/snap-bucket/o/"
		objName, err := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), marker))
		if err != nil {
			rec.WriteHeader(http.StatusBadRequest)
			return rec.Result(), nil
		}
		q := r.URL.Query()
		s.mu.Lock()
		if q.Has("ifGenerationMatch") {
			liveGen := s.liveGenByName[objName]
			if liveGen == "" {
				liveGen = "0"
			}
			if q.Get("ifGenerationMatch") != liveGen {
				s.mu.Unlock()
				rec.WriteHeader(http.StatusPreconditionFailed)
				return rec.Result(), nil
			}
		}
		gen := q.Get("generation")
		if gen == "" {
			gen = s.liveGenByName[objName]
		}
		if gen == "" || s.liveGenByName[objName] != gen {
			s.mu.Unlock()
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}
		delete(s.liveGenByName, objName)
		s.mu.Unlock()
		rec.WriteHeader(http.StatusNoContent)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

func TestGKEPodSnapshotDeleteSnapshotSafetyHardening(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")

	t.Run("rejects relative location equal to shared configured storage path or matching snapshotName only in parent prefix", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			cfgPath string
			relPath string
			wantErr bool
			wantPfx string
		}{
			{
				name:    "relative path equal to shared storage config path",
				cfgPath: "snapshots/ps-gw-1-5",
				relPath: "snapshots/ps-gw-1-5",
				wantErr: true,
			},
			{
				name:    "relative path under shared path where only parent matches snapshotName",
				cfgPath: "snapshots/ps-gw-1-5",
				relPath: "snapshots/ps-gw-1-5/other-snap",
				wantErr: true,
			},
			{
				name:    "strict descendant below shared storage config path matching snapshotName",
				cfgPath: "snapshots/shared",
				relPath: "snapshots/shared/ps-gw-1-5",
				wantErr: false,
				wantPfx: "snapshots/shared/ps-gw-1-5",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gcsDeletes []string
				k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "uid-rel-1"},
							"status":   map[string]any{"snapshotPath": tc.relPath},
						})
					case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotstorageconfigs/shared-cfg":
						writeJSONResp(w, http.StatusOK, map[string]any{
							"metadata": map[string]any{"name": "shared-cfg"},
							"spec": map[string]any{
								"snapshotStorageConfig": map[string]any{
									"gcs": map[string]any{"bucket": "snap-bucket", "path": tc.cfgPath},
								},
							},
						})
					case r.Method == http.MethodDelete:
						writeJSONResp(w, http.StatusOK, map[string]any{})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
					Client:            newFakeKubeClient(t, k8sHandler, "prod"),
					StorageConfigName: "shared-cfg",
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
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error for relPath=%q cfgPath=%q, got nil (gcsDeletes=%v)", tc.relPath, tc.cfgPath, gcsDeletes)
					}
					if len(gcsDeletes) != 0 {
						t.Fatalf("expected zero GCS deletes on rejected path, got %v", gcsDeletes)
					}
				} else {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if len(gcsDeletes) != 1 || gcsDeletes[0] != "snap-bucket/"+tc.wantPfx {
						t.Fatalf("gcsDeletes = %v, want [snap-bucket/%s]", gcsDeletes, tc.wantPfx)
					}
				}
			})
		}
	})

	t.Run("unset storage config and bucket with legacy PodSnapshot lacking location fields skips GCS and deletes CRs", func(t *testing.T) {
		var crDeletes []string
		var httpCalls []string
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "legacy-uid-1"},
					"status":   map[string]any{"ready": true},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-1-e5", "uid": "legacy-trig-1"},
				})
			case r.Method == http.MethodDelete:
				crDeletes = append(crDeletes, r.URL.Path)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			httpCalls = append(httpCalls, r.Method+" "+r.URL.String())
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusInternalServerError)
			return rec.Result(), nil
		})
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:     newFakeKubeClient(t, k8sHandler, "prod"),
			HTTPClient: &http.Client{Transport: rt},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
		); err != nil {
			t.Fatalf("DeleteSnapshot legacy unset storage config err = %v", err)
		}
		if len(httpCalls) != 0 {
			t.Fatalf("expected zero GCS/metadata HTTP calls when storage config & location unset, got %v", httpCalls)
		}
		if len(crDeletes) != 2 {
			t.Fatalf("expected both PodSnapshot and trigger CRs deleted, got %v", crDeletes)
		}
	})

	t.Run("swapping PodSnapshot from U1 to U2 between initial read and GCS listing preserves U2 GCS objects and CR", func(t *testing.T) {
		var mu sync.Mutex
		curSnapUID := "snap-uid-U1"
		curTrigUID := "trig-uid-U1"
		gcsObjects := map[string]string{
			"snapshots/gw-1/ps-gw-1-5/mem.bin": "1",
		}
		var gcsDeleteCalls []string
		var crDeletes []string

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name": "ps-gw-1-5",
						"uid":  curSnapUID,
						"ownerReferences": []any{
							map[string]any{"kind": "PodSnapshotManualTrigger", "name": "snap-gw-1-e5", "uid": curTrigUID},
						},
					},
					"status": map[string]any{
						"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-1-e5", "uid": curTrigUID},
				})
			case r.Method == http.MethodDelete:
				crDeletes = append(crDeletes, r.URL.Path)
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
				// Swap PodSnapshot U1 -> U2 and write U2 object generation BEFORE list returns.
				mu.Lock()
				curSnapUID = "snap-uid-U2"
				curTrigUID = "trig-uid-U2"
				gcsObjects["snapshots/gw-1/ps-gw-1-5/mem.bin"] = "2"
				items := []map[string]string{{"name": "snapshots/gw-1/ps-gw-1-5/mem.bin", "generation": "2"}}
				mu.Unlock()
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": items})
			case r.Method == http.MethodDelete && r.URL.Host == "storage.googleapis.com":
				mu.Lock()
				gcsDeleteCalls = append(gcsDeleteCalls, r.URL.String())
				mu.Unlock()
				rec.WriteHeader(http.StatusNoContent)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:     newFakeKubeClient(t, k8sHandler, "prod"),
			HTTPClient: &http.Client{Transport: gcsRT},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-U1"},
		); err != nil {
			t.Fatalf("DeleteSnapshot after U1->U2 swap err = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(gcsDeleteCalls) != 0 {
			t.Fatalf("U2 GCS objects were deleted despite U1->U2 swap before list: %v", gcsDeleteCalls)
		}
		if len(crDeletes) != 0 {
			t.Fatalf("U2 CRs were deleted despite U1->U2 swap: %v", crDeletes)
		}
	})

	t.Run("delete then recreate then delete with empty ref.ID and reused name with new ref.UID both succeed", func(t *testing.T) {
		var mu sync.Mutex
		trigUID := "trig-empty-1"
		trigPresent := true
		var deletedTrigs []string

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-empty-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-empty-e5", "uid": trigUID},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-empty-e5":
				var opts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&opts)
				pre, _ := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				if !trigPresent || wantUID != trigUID {
					w.WriteHeader(http.StatusConflict)
					return
				}
				trigPresent = false
				deletedTrigs = append(deletedTrigs, wantUID)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, k8sHandler, "prod"),
		})
		if err != nil {
			t.Fatal(err)
		}
		target := GatewaySleepTarget{GatewayID: "gw-empty", Namespace: "prod", SleepEpoch: 5}
		if err := drv.DeleteSnapshot(context.Background(), target, SnapshotRef{Driver: GKEPodSnapshotDriverName}); err != nil {
			t.Fatalf("delete #1 empty ref.ID err = %v", err)
		}
		// Recreate trigger under same (gateway, epoch) with new UID.
		mu.Lock()
		trigUID = "trig-empty-2"
		trigPresent = true
		mu.Unlock()
		if err := drv.DeleteSnapshot(context.Background(), target, SnapshotRef{Driver: GKEPodSnapshotDriverName}); err != nil {
			t.Fatalf("delete #2 recreated empty ref.ID err = %v", err)
		}
		mu.Lock()
		if len(deletedTrigs) != 2 || deletedTrigs[0] != "trig-empty-1" || deletedTrigs[1] != "trig-empty-2" {
			mu.Unlock()
			t.Fatalf("deletedTrigs = %v, want [trig-empty-1 trig-empty-2]", deletedTrigs)
		}
		mu.Unlock()

		// Reused snapshot name with new ref.UID supersedes stale tracked U1/T1 and deletes U2/T2.
		var deletedReused []string
		snapUID := "snap-reused-U2"
		reusedTrigUID := "trig-reused-T2"
		k8sReused := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-reused":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name": "ps-reused",
						"uid":  snapUID,
						"ownerReferences": []any{
							map[string]any{"kind": "PodSnapshotManualTrigger", "name": "snap-gw-reused-e7", "uid": reusedTrigUID},
						},
					},
					"status": map[string]any{},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-reused-e7":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-reused-e7", "uid": reusedTrigUID},
				})
			case r.Method == http.MethodDelete:
				var opts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&opts)
				pre, _ := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				deletedReused = append(deletedReused, r.URL.Path+"#"+wantUID)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drvReused, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, k8sReused, "prod"),
		})
		if err != nil {
			t.Fatal(err)
		}
		reusedTarget := GatewaySleepTarget{GatewayID: "gw-reused", Namespace: "prod", SleepEpoch: 7}
		// Seed a stale tracked entry from an earlier superseded U1/T1 delete under the same name.
		drvReused.rememberDeleteIdentity(deleteTrackKey("prod", "gw-reused", 7, "ps-reused"), "snap-reused-U1", "trig-reused-T1")
		if err := drvReused.DeleteSnapshot(context.Background(), reusedTarget, SnapshotRef{
			Driver: GKEPodSnapshotDriverName,
			ID:     "ps-reused",
			UID:    "snap-reused-U2",
		}); err != nil {
			t.Fatalf("DeleteSnapshot reused name with new ref.UID err = %v", err)
		}
		if len(deletedReused) != 2 ||
			!strings.HasSuffix(deletedReused[0], "/ps-reused#snap-reused-U2") ||
			!strings.HasSuffix(deletedReused[1], "/snap-gw-reused-e7#trig-reused-T2") {
			t.Fatalf("deletedReused = %v, want U2 and T2 deleted", deletedReused)
		}
	})

	t.Run("restart retry after PodSnapshot 404 preserves unstamped replacement trigger", func(t *testing.T) {
		var deletedTrigs []string
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				// Replacement trigger T2 has no annotationDeletingSnapshotUID stamp for U1.
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             "trig-uid-replacement-T2",
						"resourceVersion": "rv-1",
					},
					"status": map[string]any{},
				})
			case r.Method == http.MethodDelete:
				deletedTrigs = append(deletedTrigs, r.URL.Path)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		freshDrv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, k8sHandler, "prod"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := freshDrv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-orig-U1"},
		); err != nil {
			t.Fatalf("DeleteSnapshot err = %v", err)
		}
		if len(deletedTrigs) != 0 {
			t.Fatalf("unstamped replacement trigger must not be deleted after restart when PodSnapshot is 404, got %v", deletedTrigs)
		}
	})

	t.Run("deleteTracks uses bounded oldest-first eviction at 4096 entries", func(t *testing.T) {
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), "prod"),
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < maxDeleteTrackEntries+5; i++ {
			k := deleteTrackKey("prod", fmt.Sprintf("gw-%d", i), 1, fmt.Sprintf("ps-%d", i))
			drv.rememberDeleteIdentity(k, fmt.Sprintf("snap-uid-%d", i), fmt.Sprintf("trig-uid-%d", i))
		}
		// Oldest 5 entries evicted; newest 4096 entries retained (not wiped!).
		if got := drv.getTrackedDelete(deleteTrackKey("prod", "gw-0", 1, "ps-0")); got.snapshotUID != "" {
			t.Fatalf("expected oldest entry gw-0 evicted, got %+v", got)
		}
		if got := drv.getTrackedDelete(deleteTrackKey("prod", "gw-4", 1, "ps-4")); got.snapshotUID != "" {
			t.Fatalf("expected entry gw-4 evicted, got %+v", got)
		}
		if got := drv.getTrackedDelete(deleteTrackKey("prod", "gw-5", 1, "ps-5")); got.snapshotUID != "snap-uid-5" {
			t.Fatalf("expected entry gw-5 retained after oldest-first eviction, got %+v", got)
		}
		lastIdx := maxDeleteTrackEntries + 4
		lastKey := deleteTrackKey("prod", fmt.Sprintf("gw-%d", lastIdx), 1, fmt.Sprintf("ps-%d", lastIdx))
		if got := drv.getTrackedDelete(lastKey); got.snapshotUID != fmt.Sprintf("snap-uid-%d", lastIdx) {
			t.Fatalf("expected newest entry retained, got %+v", got)
		}
	})

	t.Run("Freeze rejects trigger stamped with deleting-snapshot-uid after interrupted DeleteSnapshot and replaces it", func(t *testing.T) {
		var mu sync.Mutex
		const gwID = "gw-del-freeze"
		const ns = "prod"
		const trigName = "snap-" + gwID + "-e5"

		snaps := map[string]map[string]any{
			"ps-old-deleted-gcs": {
				"metadata": map[string]any{
					"name": "ps-old-deleted-gcs",
					"uid":  "snap-uid-old-1",
					"ownerReferences": []any{
						map[string]any{"kind": "PodSnapshotManualTrigger", "name": trigName, "uid": "trig-uid-old-1"},
					},
				},
				"status": map[string]any{
					"ready":        true,
					"snapshotPath": "gs://snap-bucket/snapshots/" + gwID + "/ps-old-deleted-gcs",
				},
			},
		}
		var deletedSnapUIDs []string
		failFirstSnapDelete := true
		trigRev := 1
		trigObj := map[string]any{
			"apiVersion": podSnapshotAPIGroupVersion,
			"kind":       "PodSnapshotManualTrigger",
			"metadata": map[string]any{
				"name":            trigName,
				"uid":             "trig-uid-old-1",
				"resourceVersion": "trig-rv-1",
				"labels": map[string]any{
					"gateway-id":             gwID,
					"octogee.ai/sleep-epoch": "5",
				},
				"annotations": map[string]any{
					annotationSourcePodUID: "pod-uid-live-1",
				},
			},
			"spec": map[string]any{
				"targetPod": "octogee-gateway-" + gwID + "-pod",
			},
			"status": map[string]any{
				"snapshotCreated": map[string]any{"name": "ps-old-deleted-gcs"},
			},
		}
		replicas := 1
		depRV := 50
		var gcsDeletes []string
		freshTrigCreated := false

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			snapPrefix := "/apis/podsnapshot.gke.io/v1/namespaces/" + ns + "/podsnapshots/"
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, snapPrefix):
				name := strings.TrimPrefix(r.URL.Path, snapPrefix)
				snap, ok := snaps[name]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, snap)
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, snapPrefix):
				name := strings.TrimPrefix(r.URL.Path, snapPrefix)
				snap, ok := snaps[name]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if failFirstSnapDelete && name == "ps-old-deleted-gcs" {
					failFirstSnapDelete = false
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				var delOpts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&delOpts)
				uid := objectMetaUID(snap)
				if pre, ok := delOpts["preconditions"].(map[string]any); ok {
					if preUID, _ := pre["uid"].(string); preUID != "" && preUID != uid {
						w.WriteHeader(http.StatusConflict)
						return
					}
				}
				deletedSnapUIDs = append(deletedSnapUIDs, name+"#"+uid)
				delete(snaps, name)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"+trigName:
				if trigObj == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, trigObj)
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"+trigName:
				if trigObj == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				applyFakeTriggerPatch(w, r, trigObj, &trigRev)
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"+trigName:
				trigObj = nil
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers":
				if trigObj != nil {
					w.WriteHeader(http.StatusConflict)
					return
				}
				var created map[string]any
				_ = json.NewDecoder(r.Body).Decode(&created)
				trigRev++
				meta := created["metadata"].(map[string]any)
				meta["uid"] = "trig-uid-fresh-2"
				meta["resourceVersion"] = fmt.Sprintf("trig-rv-%d", trigRev)
				created["status"] = map[string]any{
					"snapshotCreated": map[string]any{"name": "ps-fresh-2"},
				}
				trigObj = created
				snaps["ps-fresh-2"] = map[string]any{
					"metadata": map[string]any{
						"name": "ps-fresh-2",
						"uid":  "snap-uid-fresh-2",
						"ownerReferences": []any{
							map[string]any{"kind": "PodSnapshotManualTrigger", "name": trigName, "uid": "trig-uid-fresh-2"},
						},
					},
					"status": map[string]any{
						"ready":        true,
						"snapshotPath": "gs://snap-bucket/snapshots/" + gwID + "/ps-fresh-2",
					},
				}
				freshTrigCreated = true
				writeJSONResp(w, http.StatusCreated, created)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "octogee-gateway-" + gwID,
						"uid":             "dep-uid-" + gwID,
						"resourceVersion": fmt.Sprintf("%d", depRV),
					},
					"spec": map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				var patch map[string]any
				_ = json.NewDecoder(r.Body).Decode(&patch)
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok {
						replicas = int(rep)
					}
				}
				depRV++
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/replicasets/octogee-gateway-"+gwID+"-rs":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name": "octogee-gateway-" + gwID + "-rs",
						"uid":  "rs-uid-" + gwID,
						"ownerReferences": []any{
							map[string]any{
								"apiVersion": "apps/v1",
								"kind":       "Deployment",
								"name":       "octogee-gateway-" + gwID,
								"uid":        "dep-uid-" + gwID,
								"controller": true,
							},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/"+ns+"/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name": "octogee-gateway-" + gwID + "-pod",
								"uid":  "pod-uid-live-1",
								"ownerReferences": []any{
									map[string]any{
										"apiVersion": "apps/v1",
										"kind":       "ReplicaSet",
										"name":       "octogee-gateway-" + gwID + "-rs",
										"uid":        "rs-uid-" + gwID,
										"controller": true,
									},
								},
							},
							"spec":   map[string]any{"nodeName": "gke-node-1"},
							"status": map[string]any{"phase": "Running", "podIP": "10.4.2.99", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:       newFakeKubeClient(t, k8sHandler, ns),
			PollInterval: 2 * time.Millisecond,
			SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
				mu.Lock()
				defer mu.Unlock()
				gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		target := GatewaySleepTarget{GatewayID: gwID, Namespace: ns, SleepEpoch: 5, PodName: "octogee-gateway-" + gwID + "-pod", PodUID: "pod-uid-live-1"}

		// Step 1: DeleteSnapshot stamps deleting-snapshot-uid on trigger, deletes GCS objects, then fails on PodSnapshot CR delete.
		if err := drv.DeleteSnapshot(context.Background(), target, SnapshotRef{
			Driver: GKEPodSnapshotDriverName,
			ID:     "ps-old-deleted-gcs",
			UID:    "snap-uid-old-1",
		}); err == nil {
			t.Fatal("expected DeleteSnapshot to fail when PodSnapshot CR DELETE returns 500")
		}

		// Step 2: Freeze retry for the same gateway+epoch MUST NOT reuse ps-old-deleted-gcs;
		// it must finish deleting the marked snapshot/trigger and create a fresh snapshot.
		gotRef, err := drv.Freeze(context.Background(), target)
		if err != nil {
			t.Fatalf("Freeze retry after interrupted DeleteSnapshot err = %v", err)
		}
		if !freshTrigCreated || gotRef.ID != "ps-fresh-2" || gotRef.UID != "snap-uid-fresh-2" {
			t.Fatalf("Freeze returned ref=%+v freshTrigCreated=%v, want fresh snapshot ps-fresh-2 (snap-uid-fresh-2)", gotRef, freshTrigCreated)
		}
		mu.Lock()
		defer mu.Unlock()
		if _, oldStillExists := snaps["ps-old-deleted-gcs"]; oldStillExists {
			t.Fatal("old snapshot ps-old-deleted-gcs still exists after Freeze recovery")
		}
		if _, freshExists := snaps["ps-fresh-2"]; !freshExists {
			t.Fatal("fresh snapshot ps-fresh-2 missing after Freeze recovery")
		}
		if len(deletedSnapUIDs) != 1 || deletedSnapUIDs[0] != "ps-old-deleted-gcs#snap-uid-old-1" {
			t.Fatalf("deletedSnapUIDs = %v, want [ps-old-deleted-gcs#snap-uid-old-1]", deletedSnapUIDs)
		}
		wantOldPrefix := "snap-bucket/snapshots/" + gwID + "/ps-old-deleted-gcs"
		if len(gcsDeletes) == 0 {
			t.Fatal("expected GCS deletes for old prefix")
		}
		for _, targetPrefix := range gcsDeletes {
			if targetPrefix != wantOldPrefix {
				t.Fatalf("GCS delete targeted %q, want only old prefix %q (all=%v)", targetPrefix, wantOldPrefix, gcsDeletes)
			}
		}
	})

	t.Run("bucket-only PodSnapshotStorageConfig with empty path fails closed without deleting CRs", func(t *testing.T) {
		var crDeletes []string
		var httpCalls []string
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "uid-bucket-only"},
					"status":   map[string]any{"ready": true},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotstorageconfigs/bucket-only-cfg":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "bucket-only-cfg"},
					"spec": map[string]any{
						"snapshotStorageConfig": map[string]any{
							"gcs": map[string]any{"bucket": "legacy-bucket"},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "snap-gw-1-e5", "uid": "trig-bucket-only"},
					"status":   map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
				})
			case r.Method == http.MethodDelete:
				crDeletes = append(crDeletes, r.URL.Path)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			httpCalls = append(httpCalls, r.Method+" "+r.URL.String())
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusInternalServerError)
			return rec.Result(), nil
		})
		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:            newFakeKubeClient(t, k8sHandler, "prod"),
			StorageConfigName: "bucket-only-cfg",
			HTTPClient:        &http.Client{Transport: rt},
		})
		if err != nil {
			t.Fatal(err)
		}
		err = drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
		)
		if err == nil || !strings.Contains(err.Error(), "gcs.path") {
			t.Fatalf("bucket-only storage config DeleteSnapshot err = %v, want unresolved gcs.path error", err)
		}
		if len(httpCalls) != 0 {
			t.Fatalf("expected zero GCS HTTP calls for bucket-only storage config, got %v", httpCalls)
		}
		if len(crDeletes) != 0 {
			t.Fatalf("expected zero CR deletes on unresolved storage config location, got %v", crDeletes)
		}
	})

	t.Run("strict deleting-snapshot-uid and expectedSnapUID matching protects concurrent and foreign-stamped triggers", func(t *testing.T) {
		// 1. SleepEpoch == 0 list fallback with two concurrent triggers on same gateway:
		//    must NOT delete another trigger stamped with an unrelated deleting-snapshot-uid when ref.UID == "".
		var listDeleted []string
		k8sList := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name":        "snap-gw-1-e6",
								"uid":         "trig-other-6",
								"annotations": map[string]any{annotationDeletingSnapshotUID: "snap-uid-other-6"},
							},
							"status": map[string]any{},
						},
						map[string]any{
							"metadata": map[string]any{
								"name": "snap-gw-1-e5",
								"uid":  "trig-target-5",
							},
							"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
						},
					},
				})
			case r.Method == http.MethodDelete:
				listDeleted = append(listDeleted, r.URL.Path)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drvList, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, k8sList, "prod")})
		if err != nil {
			t.Fatal(err)
		}
		if err := drvList.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 0},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
		); err != nil {
			t.Fatalf("list fallback DeleteSnapshot err = %v", err)
		}
		if len(listDeleted) != 1 || !strings.HasSuffix(listDeleted[0], "/snap-gw-1-e5") {
			t.Fatalf("listDeleted = %v, want only snap-gw-1-e5 (must preserve snap-gw-1-e6)", listDeleted)
		}

		// 2. Found PodSnapshot with observedUID U1 (ref.UID == "", no ownerReferences) must NOT delete
		//    a trigger stamped with deleting-snapshot-uid for a different snapshot UID U-other.
		var foreignDeleted []string
		k8sForeign := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "snap-uid-U1"},
					"status":   map[string]any{},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             "trig-foreign-99",
						"resourceVersion": "rv-1",
						"annotations":     map[string]any{annotationDeletingSnapshotUID: "snap-uid-other-99"},
					},
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
				})
			case r.Method == http.MethodDelete:
				foreignDeleted = append(foreignDeleted, r.URL.Path)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		drvForeign, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{Client: newFakeKubeClient(t, k8sForeign, "prod")})
		if err != nil {
			t.Fatal(err)
		}
		if err := drvForeign.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
		); err != nil {
			t.Fatalf("foreign-stamped trigger DeleteSnapshot err = %v", err)
		}
		if len(foreignDeleted) != 1 || !strings.HasSuffix(foreignDeleted[0], "/podsnapshots/ps-gw-1-5") {
			t.Fatalf("foreignDeleted = %v, want only podsnapshots/ps-gw-1-5 (must preserve foreign-stamped trigger)", foreignDeleted)
		}
	})

	t.Run("replacing ownerless PodSnapshot and trigger between initial read and stamp preserves replacement trigger and GCS", func(t *testing.T) {
		var mu sync.Mutex
		snapReads := 0
		snapPresent := true
		trigPresent := true
		curSnapUID := "snap-uid-U1"
		snapRev := 1
		snapAnnotations := map[string]any{}
		curTrigUID := "trig-uid-T1"
		trigRev := 1
		trigAnnotations := map[string]any{}
		var gcsDeletes []string
		var crDeletes []string

		applyMergeAnnotations := func(patch map[string]any, wantUID string, curRev *int, ann map[string]any) int {
			pMeta, _ := patch["metadata"].(map[string]any)
			if pMeta == nil {
				return http.StatusBadRequest
			}
			if uid, _ := pMeta["uid"].(string); uid == "" || uid != wantUID {
				return http.StatusConflict
			}
			if rv, _ := pMeta["resourceVersion"].(string); rv == "" || rv != fmt.Sprintf("rv-%d", *curRev) {
				return http.StatusConflict
			}
			if pAnn, ok := pMeta["annotations"].(map[string]any); ok {
				for k, v := range pAnn {
					if v == nil {
						delete(ann, k)
					} else {
						ann[k] = v
					}
				}
			}
			*curRev++
			return http.StatusOK
		}
		copyMap := func(m map[string]any) map[string]any {
			out := make(map[string]any, len(m))
			for k, v := range m {
				out[k] = v
			}
			return out
		}

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				if !snapPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				snapReads++
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "ps-gw-1-5",
						"uid":             curSnapUID,
						"resourceVersion": fmt.Sprintf("rv-%d", snapRev),
						"annotations":     copyMap(snapAnnotations),
					},
					"status": map[string]any{"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5"},
				})
				// Swap BOTH PodSnapshot and trigger immediately after the initial read (before stamp & re-verify).
				if snapReads == 1 {
					curSnapUID = "snap-uid-U2"
					snapRev = 10
					snapAnnotations = map[string]any{}
					curTrigUID = "trig-uid-T2"
					trigRev = 10
					trigAnnotations = map[string]any{}
				}
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				if !snapPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				code := applyMergeAnnotations(patch, curSnapUID, &snapRev, snapAnnotations)
				if code != http.StatusOK {
					w.WriteHeader(code)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "ps-gw-1-5",
						"uid":             curSnapUID,
						"resourceVersion": fmt.Sprintf("rv-%d", snapRev),
						"annotations":     copyMap(snapAnnotations),
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             curTrigUID,
						"resourceVersion": fmt.Sprintf("rv-%d", trigRev),
						"annotations":     copyMap(trigAnnotations),
					},
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				code := applyMergeAnnotations(patch, curTrigUID, &trigRev, trigAnnotations)
				if code != http.StatusOK {
					w.WriteHeader(code)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             curTrigUID,
						"resourceVersion": fmt.Sprintf("rv-%d", trigRev),
						"annotations":     copyMap(trigAnnotations),
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				var delOpts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&delOpts)
				if pre, ok := delOpts["preconditions"].(map[string]any); ok {
					if uid, _ := pre["uid"].(string); uid != "" && uid != curSnapUID {
						w.WriteHeader(http.StatusConflict)
						return
					}
				}
				snapPresent = false
				crDeletes = append(crDeletes, r.URL.Path+"#"+curSnapUID)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				var delOpts map[string]any
				_ = json.NewDecoder(r.Body).Decode(&delOpts)
				if pre, ok := delOpts["preconditions"].(map[string]any); ok {
					if uid, _ := pre["uid"].(string); uid != "" && uid != curTrigUID {
						w.WriteHeader(http.StatusConflict)
						return
					}
				}
				trigPresent = false
				crDeletes = append(crDeletes, r.URL.Path+"#"+curTrigUID)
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
				gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
		); err != nil {
			t.Fatalf("stale DeleteSnapshot err = %v", err)
		}
		mu.Lock()
		if len(gcsDeletes) != 0 {
			mu.Unlock()
			t.Fatalf("replacement GCS objects deleted: %v", gcsDeletes)
		}
		if len(crDeletes) != 0 {
			mu.Unlock()
			t.Fatalf("replacement CR/trigger deleted despite superseded snapshot: %v", crDeletes)
		}
		if stamped, exists := trigAnnotations[annotationDeletingSnapshotUID]; exists {
			mu.Unlock()
			t.Fatalf("replacement trigger T2 was left with stale delete stamp %q", stamped)
		}
		if stamped, exists := snapAnnotations[annotationDeletingSnapshotUID]; exists {
			mu.Unlock()
			t.Fatalf("replacement PodSnapshot U2 was left with stale delete stamp %q", stamped)
		}
		mu.Unlock()

		// Deleting the replacement snapshot U2 MUST now succeed and remove BOTH PodSnapshot U2 and trigger T2.
		if err := drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-U2"},
		); err != nil {
			t.Fatalf("replacement DeleteSnapshot(U2) err = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(gcsDeletes) != 1 {
			t.Fatalf("expected U2 GCS delete to run once, got %v", gcsDeletes)
		}
		if snapPresent || trigPresent {
			t.Fatalf("expected U2 PodSnapshot and T2 trigger removed, got snapPresent=%v trigPresent=%v (crDeletes=%v)", snapPresent, trigPresent, crDeletes)
		}
	})

	t.Run("supersession after stamping adopted trigger rolls back stale delete stamp and retries on restart", func(t *testing.T) {
		var mu sync.Mutex
		snapPresent := true
		trigPresent := true
		curSnapUID := "snap-uid-U1"
		curTrigUID := "trig-uid-T2"
		trigRev := 1
		trigAnnotations := map[string]any{}
		failFirstRollbackClear := true
		var trigPatchBodies []map[string]any
		var gcsDeletes []string

		copyMap := func(m map[string]any) map[string]any {
			out := make(map[string]any, len(m))
			for k, v := range m {
				out[k] = v
			}
			return out
		}

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				if !snapPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": curSnapUID},
					"status":   map[string]any{"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5"},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				if !trigPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             curTrigUID,
						"resourceVersion": fmt.Sprintf("rv-%d", trigRev),
						"annotations":     copyMap(trigAnnotations),
					},
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				pMeta, _ := patch["metadata"].(map[string]any)
				if uid, _ := pMeta["uid"].(string); uid != curTrigUID {
					w.WriteHeader(http.StatusConflict)
					return
				}
				if rv, _ := pMeta["resourceVersion"].(string); rv != fmt.Sprintf("rv-%d", trigRev) {
					w.WriteHeader(http.StatusConflict)
					return
				}
				pAnn, _ := pMeta["annotations"].(map[string]any)
				if v, clearing := pAnn[annotationDeletingSnapshotUID]; clearing && v == nil && failFirstRollbackClear {
					failFirstRollbackClear = false
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				trigPatchBodies = append(trigPatchBodies, patch)
				for k, v := range pAnn {
					if v == nil {
						delete(trigAnnotations, k)
					} else {
						trigAnnotations[k] = v
					}
				}
				trigRev++
				// Immediately after U1 stamps T2, PodSnapshot swaps to U2 before GCS/CR delete.
				if curSnapUID == "snap-uid-U1" && trigAnnotations[annotationDeletingSnapshotUID] == "snap-uid-U1" {
					curSnapUID = "snap-uid-U2"
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             curTrigUID,
						"resourceVersion": fmt.Sprintf("rv-%d", trigRev),
						"annotations":     copyMap(trigAnnotations),
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				snapPresent = false
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				trigPresent = false
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		newDrv := func() *GKEPodSnapshotDriver {
			drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
				Client: newFakeKubeClient(t, k8sHandler, "prod"),
				SnapshotGCSDeleter: func(_ context.Context, bucket, prefix string) error {
					mu.Lock()
					defer mu.Unlock()
					gcsDeletes = append(gcsDeletes, bucket+"/"+prefix)
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			return drv
		}

		// Attempt 1: U1 stamps T2, PodSnapshot swaps to U2, rollback clear PATCH hits HTTP 500 -> returns error.
		if err := newDrv().DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5"},
		); err == nil {
			t.Fatal("expected error when initial rollback clear PATCH fails with HTTP 500")
		}
		mu.Lock()
		if trigAnnotations[annotationDeletingSnapshotUID] != "snap-uid-U1" {
			mu.Unlock()
			t.Fatalf("expected T2 to still carry stale U1 stamp after failed rollback, got %v", trigAnnotations)
		}
		mu.Unlock()

		// Attempt 2 on a fresh driver (simulating restart) with original ref.UID=U1 hits initial-read
		// supersession (U2 != U1) and MUST still clear the stale U1 stamp from T2.
		if err := newDrv().DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-U1"},
		); err != nil {
			t.Fatalf("retry DeleteSnapshot(U1) err = %v", err)
		}
		mu.Lock()
		if len(gcsDeletes) != 0 {
			mu.Unlock()
			t.Fatalf("expected 0 GCS deletes on supersession, got %v", gcsDeletes)
		}
		if len(trigPatchBodies) != 2 {
			mu.Unlock()
			t.Fatalf("expected 2 committed trigger patches (stamp + retry clear), got %d", len(trigPatchBodies))
		}
		if stamped, exists := trigAnnotations[annotationDeletingSnapshotUID]; exists {
			mu.Unlock()
			t.Fatalf("stale U1 stamp survived superseded retry on T2: %q", stamped)
		}
		mu.Unlock()

		// Replacement U2 cleanup now deletes U2 and T2 cleanly.
		if err := newDrv().DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-U2"},
		); err != nil {
			t.Fatalf("replacement DeleteSnapshot(U2) err = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if snapPresent || trigPresent {
			t.Fatalf("expected replacement U2 and T2 deleted, got snapPresent=%v trigPresent=%v", snapPresent, trigPresent)
		}
	})

	t.Run("DeleteSnapshot stamps PodSnapshot before GCS delete so failed CR delete fails readiness", func(t *testing.T) {
		var mu sync.Mutex
		snapRev := 1
		snapAnnotations := map[string]any{}
		var opOrder []string

		copyMap := func(m map[string]any) map[string]any {
			out := make(map[string]any, len(m))
			for k, v := range m {
				out[k] = v
			}
			return out
		}
		currentSnapObj := func() map[string]any {
			return map[string]any{
				"metadata": map[string]any{
					"name":            "ps-gw-1-5",
					"uid":             "snap-uid-U1",
					"resourceVersion": fmt.Sprintf("rv-%d", snapRev),
					"annotations":     copyMap(snapAnnotations),
				},
				"status": map[string]any{
					"ready":  true,
					"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5",
				},
			}
		}

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				writeJSONResp(w, http.StatusOK, currentSnapObj())
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				pMeta, _ := patch["metadata"].(map[string]any)
				if uid, _ := pMeta["uid"].(string); uid != "snap-uid-U1" {
					w.WriteHeader(http.StatusConflict)
					return
				}
				if rv, _ := pMeta["resourceVersion"].(string); rv != fmt.Sprintf("rv-%d", snapRev) {
					w.WriteHeader(http.StatusConflict)
					return
				}
				if pAnn, ok := pMeta["annotations"].(map[string]any); ok {
					for k, v := range pAnn {
						if v == nil {
							delete(snapAnnotations, k)
						} else {
							snapAnnotations[k] = v
						}
					}
				}
				snapRev++
				opOrder = append(opOrder, "patch-snap")
				writeJSONResp(w, http.StatusOK, currentSnapObj())
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				opOrder = append(opOrder, "delete-snap-500")
				w.WriteHeader(http.StatusInternalServerError)
			default:
				// No trigger exists at all; PodSnapshot itself must still be durably marked.
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, k8sHandler, "prod"),
			SnapshotGCSDeleter: func(_ context.Context, _, _ string) error {
				mu.Lock()
				opOrder = append(opOrder, "delete-gcs")
				mu.Unlock()
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		err = drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-U1"},
		)
		if err == nil {
			t.Fatal("expected DeleteSnapshot error when PodSnapshot CR delete fails with HTTP 500")
		}

		mu.Lock()
		gotOrder := append([]string(nil), opOrder...)
		persisted := currentSnapObj()
		gotStamp := snapAnnotations[annotationDeletingSnapshotUID]
		mu.Unlock()

		wantOrder := []string{"patch-snap", "delete-gcs", "delete-snap-500"}
		if len(gotOrder) != len(wantOrder) || gotOrder[0] != wantOrder[0] || gotOrder[1] != wantOrder[1] || gotOrder[2] != wantOrder[2] {
			t.Fatalf("opOrder = %v, want %v (must stamp PodSnapshot before GCS delete)", gotOrder, wantOrder)
		}
		if gotStamp != "snap-uid-U1" {
			t.Fatalf("PodSnapshot deleting annotation = %v, want snap-uid-U1", gotStamp)
		}
		ready, readyErr := isPodSnapshotReady(persisted)
		if ready || readyErr == nil {
			t.Fatalf("isPodSnapshotReady on stamped PodSnapshot after failed CR delete = (%v, %v), want (false, non-nil error)", ready, readyErr)
		}
	})

	t.Run("Freeze finishes interrupted deletion when PodSnapshot is stamped but trigger is not yet stamped", func(t *testing.T) {
		var mu sync.Mutex
		const gwID = "gw-snap-stamp-only"
		const ns = "prod"
		const trigName = "snap-" + gwID + "-e5"

		snapRev := 1
		trigRev := 1
		failTriggerStampOnce := true
		replicas := 1
		depRV := 60
		snaps := map[string]map[string]any{
			"ps-old-1": {
				"metadata": map[string]any{
					"name":            "ps-old-1",
					"uid":             "snap-uid-old-1",
					"resourceVersion": "rv-1",
					"annotations":     map[string]any{},
				},
				"status": map[string]any{
					"ready":        true,
					"snapshotPath": "gs://snap-bucket/snapshots/" + gwID + "/ps-old-1",
				},
			},
		}
		trigObj := map[string]any{
			"apiVersion": podSnapshotAPIGroupVersion,
			"kind":       "PodSnapshotManualTrigger",
			"metadata": map[string]any{
				"name":            trigName,
				"uid":             "trig-uid-old-1",
				"resourceVersion": "trig-rv-1",
				"labels":          map[string]any{"gateway-id": gwID, "octogee.ai/sleep-epoch": "5"},
				"annotations":     map[string]any{annotationSourcePodUID: "pod-uid-live-1"},
			},
			"spec":   map[string]any{"targetPod": "octogee-gateway-" + gwID + "-pod"},
			"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-old-1"}},
		}

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			snapPrefix := "/apis/podsnapshot.gke.io/v1/namespaces/" + ns + "/podsnapshots/"
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, snapPrefix):
				s, ok := snaps[strings.TrimPrefix(r.URL.Path, snapPrefix)]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, s)
			case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, snapPrefix):
				s, ok := snaps[strings.TrimPrefix(r.URL.Path, snapPrefix)]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var patch map[string]any
				_ = json.NewDecoder(r.Body).Decode(&patch)
				pMeta, _ := patch["metadata"].(map[string]any)
				sMeta := s["metadata"].(map[string]any)
				sAnn := sMeta["annotations"].(map[string]any)
				for k, v := range pMeta["annotations"].(map[string]any) {
					sAnn[k] = v
				}
				snapRev++
				sMeta["resourceVersion"] = fmt.Sprintf("rv-%d", snapRev)
				writeJSONResp(w, http.StatusOK, s)
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, snapPrefix):
				delete(snaps, strings.TrimPrefix(r.URL.Path, snapPrefix))
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"+trigName:
				if trigObj == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, trigObj)
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"+trigName:
				if failTriggerStampOnce {
					failTriggerStampOnce = false
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				applyFakeTriggerPatch(w, r, trigObj, &trigRev)
			case r.Method == http.MethodDelete && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"+trigName:
				trigObj = nil
				writeJSONResp(w, http.StatusOK, map[string]any{})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers":
				if trigObj != nil {
					w.WriteHeader(http.StatusConflict)
					return
				}
				var created map[string]any
				_ = json.NewDecoder(r.Body).Decode(&created)
				trigRev++
				meta := created["metadata"].(map[string]any)
				meta["uid"] = "trig-uid-fresh-2"
				meta["resourceVersion"] = fmt.Sprintf("trig-rv-%d", trigRev)
				created["status"] = map[string]any{"snapshotCreated": map[string]any{"name": "ps-fresh-2"}}
				trigObj = created
				snaps["ps-fresh-2"] = map[string]any{
					"metadata": map[string]any{"name": "ps-fresh-2", "uid": "snap-uid-fresh-2", "resourceVersion": "rv-2"},
					"status":   map[string]any{"ready": true},
				}
				writeJSONResp(w, http.StatusCreated, created)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-" + gwID, "uid": "dep-uid-" + gwID, "resourceVersion": fmt.Sprintf("%d", depRV)},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				var patch map[string]any
				_ = json.NewDecoder(r.Body).Decode(&patch)
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok {
						replicas = int(rep)
					}
				}
				depRV++
				writeJSONResp(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID}})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/replicasets/octogee-gateway-"+gwID+"-rs":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "octogee-gateway-" + gwID + "-rs",
						"uid":             "rs-uid-" + gwID,
						"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "octogee-gateway-" + gwID, "uid": "dep-uid-" + gwID, "controller": true}},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/"+ns+"/pods":
				if replicas == 0 {
					writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []any{map[string]any{
						"metadata": map[string]any{
							"name":            "octogee-gateway-" + gwID + "-pod",
							"uid":             "pod-uid-live-1",
							"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "octogee-gateway-" + gwID + "-rs", "uid": "rs-uid-" + gwID, "controller": true}},
						},
						"spec":   map[string]any{"nodeName": "gke-node-1"},
						"status": map[string]any{"phase": "Running", "podIP": "10.4.2.91", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
					}},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:             newFakeKubeClient(t, k8sHandler, ns),
			PollInterval:       2 * time.Millisecond,
			SnapshotGCSDeleter: func(context.Context, string, string) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		target := GatewaySleepTarget{GatewayID: gwID, Namespace: ns, SleepEpoch: 5, PodName: "octogee-gateway-" + gwID + "-pod", PodUID: "pod-uid-live-1"}

		// Interrupt DeleteSnapshot between PodSnapshot stamp and trigger stamp.
		if err := drv.DeleteSnapshot(context.Background(), target, SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-old-1", UID: "snap-uid-old-1"}); err == nil {
			t.Fatal("expected DeleteSnapshot error when trigger stamp fails")
		}
		mu.Lock()
		if triggerDeletingSnapshotUID(snaps["ps-old-1"]) != "snap-uid-old-1" || triggerDeletingSnapshotUID(trigObj) != "" {
			mu.Unlock()
			t.Fatalf("expected PodSnapshot stamped and trigger unstamped, got snap=%v trig=%v", snaps["ps-old-1"], trigObj)
		}
		mu.Unlock()

		// Freeze retry MUST finish deleting the stamped PodSnapshot + unmarked trigger and create ps-fresh-2.
		ref, err := drv.Freeze(context.Background(), target)
		if err != nil {
			t.Fatalf("Freeze retry after snapshot-only stamp err = %v", err)
		}
		if ref.ID != "ps-fresh-2" || ref.UID != "snap-uid-fresh-2" {
			t.Fatalf("Freeze ref = %+v, want ps-fresh-2 (snap-uid-fresh-2)", ref)
		}
		mu.Lock()
		defer mu.Unlock()
		if _, exists := snaps["ps-old-1"]; exists {
			t.Fatal("old stamped PodSnapshot ps-old-1 was not deleted during Freeze recovery")
		}
	})

	t.Run("Freeze returns explicit error when marked trigger remains after superseded DeleteSnapshot", func(t *testing.T) {
		var mu sync.Mutex
		triggerCreates := 0
		deploymentPatches := 0

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             "trig-uid-marked-1",
						"resourceVersion": "rv-1",
						"labels": map[string]any{
							"gateway-id":             "gw-1",
							"octogee.ai/sleep-epoch": "5",
						},
						"annotations": map[string]any{
							annotationDeletingSnapshotUID: "snap-uid-U1",
						},
					},
					"spec":   map[string]any{"targetPod": "octogee-gateway-gw-1-pod"},
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				// Same-name PodSnapshot was already replaced by U2 (!= U1), so DeleteSnapshot(U1) sees supersession and returns nil.
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "snap-uid-U2", "resourceVersion": "rv-2"},
					"status":   map[string]any{"ready": true},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers":
				triggerCreates++
				w.WriteHeader(http.StatusConflict)
			case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/deployments/"):
				deploymentPatches++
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
		_, freezeErr := drv.Freeze(context.Background(), GatewaySleepTarget{
			GatewayID:  "gw-1",
			Namespace:  "prod",
			SleepEpoch: 5,
		})
		if freezeErr == nil || !strings.Contains(freezeErr.Error(), "remains marked for deletion") {
			t.Fatalf("Freeze err = %v, want explicit error mentioning 'remains marked for deletion'", freezeErr)
		}
		mu.Lock()
		defer mu.Unlock()
		if triggerCreates != 0 || deploymentPatches != 0 {
			t.Fatalf("Freeze must not create trigger or patch Deployment when marked trigger remains: creates=%d depPatches=%d", triggerCreates, deploymentPatches)
		}
	})

	t.Run("PodSnapshot 404 during GCS listing still deletes captured U1 GCS manifest without leaking", func(t *testing.T) {
		var mu sync.Mutex
		snapPresent := true
		gcsDeleted := map[string]string{}

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				if !snapPresent {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": "ps-gw-1-5", "uid": "snap-uid-U1"},
					"status":   map[string]any{"gcsUri": "gs://snap-bucket/snapshots/gw-1/ps-gw-1-5"},
				})
			case r.Method == http.MethodDelete:
				w.WriteHeader(http.StatusNotFound)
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
				// Simulate older replica deleting PodSnapshot CR (404, no replacement) during GCS listing.
				mu.Lock()
				snapPresent = false
				mu.Unlock()
				_, _ = rec.WriteString(`{"items":[{"name":"snapshots/gw-1/ps-gw-1-5/mem.bin","generation":"7"}]}`)
			case r.Method == http.MethodDelete && r.URL.Host == "storage.googleapis.com":
				objName, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/storage/v1/b/snap-bucket/o/"))
				mu.Lock()
				gcsDeleted[objName] = r.URL.Query().Get("generation")
				mu.Unlock()
				rec.WriteHeader(http.StatusNoContent)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		drv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:     newFakeKubeClient(t, k8sHandler, "prod"),
			HTTPClient: &http.Client{Transport: gcsRT},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := drv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-U1"},
		); err != nil {
			t.Fatalf("DeleteSnapshot err = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if gcsDeleted["snapshots/gw-1/ps-gw-1-5/mem.bin"] != "7" {
			t.Fatalf("expected U1 GCS object gen=7 deleted despite PodSnapshot 404, got %v", gcsDeleted)
		}
	})

	t.Run("restart retry with ref.UID and PodSnapshot 404 deletes unstamped trigger reporting createdSnapName == snapID", func(t *testing.T) {
		var deletedTrigs []string
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshots/ps-gw-1-5":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/prod/podsnapshotmanualtriggers/snap-gw-1-e5":
				writeJSONResp(w, http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "snap-gw-1-e5",
						"uid":             "trig-uid-leftover-1",
						"resourceVersion": "rv-1",
					},
					"status": map[string]any{"snapshotCreated": map[string]any{"name": "ps-gw-1-5"}},
				})
			case r.Method == http.MethodDelete:
				deletedTrigs = append(deletedTrigs, r.URL.Path)
				writeJSONResp(w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		freshDrv, err := NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client: newFakeKubeClient(t, k8sHandler, "prod"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := freshDrv.DeleteSnapshot(
			context.Background(),
			GatewaySleepTarget{GatewayID: "gw-1", Namespace: "prod", SleepEpoch: 5},
			SnapshotRef{Driver: GKEPodSnapshotDriverName, ID: "ps-gw-1-5", UID: "snap-uid-orig-U1"},
		); err != nil {
			t.Fatalf("DeleteSnapshot err = %v", err)
		}
		if len(deletedTrigs) != 1 || !strings.HasSuffix(deletedTrigs[0], "/snap-gw-1-e5") {
			t.Fatalf("expected leftover unstamped trigger reporting ps-gw-1-5 to be deleted, got %v", deletedTrigs)
		}
	})
}
