package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type sleepTestRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f sleepTestRoundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestWakeOrchestratorPreservesRestoreAnnotationOnCommitAwake(t *testing.T) {
	t.Run("successful snapshot wake does not invoke ClearRestoreAnnotation on fake driver", func(t *testing.T) {
		snapRef := "ps-iso-wake-clear-11"
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-wake-clear", "running")},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           "iso-wake-clear",
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          11,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		store.precondition.Root.DesiredRelease = 1
		store.precondition.Root.LiveRelease = &liveRel

		drv := &fakeSleepDriver{name: platformstate.SleepDriverGKEPodSnapshot}
		sup := &fakeSupervisorClient{}
		leader := true
		srv := newTestAdminSleepServer(store, drv, sup, &leader, nil)

		rec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-wake-clear/wake", `{}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("wake got %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if drv.clearAnnotationCalls.Load() != 0 {
			t.Fatalf("ClearRestoreAnnotation calls=%d, want 0 after successful wake", drv.clearAnnotationCalls.Load())
		}
	})

	t.Run("running restored Deployment template is unchanged after wake and cleared on next scale-to-zero sleep", func(t *testing.T) {
		const gwID = "iso-wake-preserve"
		const ns = "default"
		const snapID = "ps-iso-wake-preserve-11"
		const nextSnapID = "ps-iso-wake-preserve-13"

		var mu sync.Mutex
		replicas := 0
		depRV := 100
		depAnnotations := map[string]any{}
		var deploymentPatches []map[string]any
		var createdTrigger map[string]any
		triggerRev := 0

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			writeResp := func(status int, payload any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(payload)
			}

			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				annCopy := make(map[string]any, len(depAnnotations))
				for k, v := range depAnnotations {
					annCopy[k] = v
				}
				writeResp(http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "octogee-gateway-" + gwID,
						"uid":             "dep-uid-" + gwID,
						"resourceVersion": fmt.Sprintf("%d", depRV),
					},
					"spec": map[string]any{
						"replicas": replicas,
						"template": map[string]any{
							"metadata": map[string]any{
								"annotations": annCopy,
							},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/replicasets/octogee-gateway-"+gwID+"-rs":
				writeResp(http.StatusOK, map[string]any{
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
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if pMeta, ok := patch["metadata"].(map[string]any); ok {
					if rv, _ := pMeta["resourceVersion"].(string); rv != "" && rv != fmt.Sprintf("%d", depRV) {
						w.WriteHeader(http.StatusConflict)
						return
					}
				}
				deploymentPatches = append(deploymentPatches, patch)
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok {
						replicas = int(rep)
					}
					if tmpl, ok := spec["template"].(map[string]any); ok {
						if tMeta, ok := tmpl["metadata"].(map[string]any); ok {
							if pAnn, ok := tMeta["annotations"].(map[string]any); ok {
								for k, v := range pAnn {
									if v == nil {
										delete(depAnnotations, k)
									} else {
										depAnnotations[k] = v
									}
								}
							}
						}
					}
				}
				depRV++
				writeResp(http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/"+ns+"/pods":
				if replicas == 0 {
					writeResp(http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeResp(http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name": "octogee-gateway-" + gwID + "-restored",
								"uid":  "uid-restored-11",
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
							"spec": map[string]any{"nodeName": "gke-node-1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.33",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers":
				if err := json.NewDecoder(r.Body).Decode(&createdTrigger); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				triggerRev = 1
				meta := createdTrigger["metadata"].(map[string]any)
				meta["uid"] = "trig-uid-next"
				meta["resourceVersion"] = "trig-rv-1"
				writeResp(http.StatusCreated, createdTrigger)
			case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"):
				triggerRev++
				meta := createdTrigger["metadata"].(map[string]any)
				meta["resourceVersion"] = fmt.Sprintf("trig-rv-%d", triggerRev)
				writeResp(http.StatusOK, createdTrigger)
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshotmanualtriggers/"):
				if createdTrigger == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeResp(http.StatusOK, map[string]any{
					"apiVersion": "podsnapshot.gke.io/v1",
					"kind":       "PodSnapshotManualTrigger",
					"metadata":   createdTrigger["metadata"],
					"spec":       createdTrigger["spec"],
					"status":     map[string]any{"snapshotCreated": map[string]any{"name": nextSnapID}},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/podsnapshot.gke.io/v1/namespaces/"+ns+"/podsnapshots/"+nextSnapID:
				writeResp(http.StatusOK, map[string]any{
					"metadata": map[string]any{"name": nextSnapID},
					"status":   map[string]any{"ready": true, "nodeName": "gke-node-1"},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		kubeRT := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			k8sHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", kubeRT, nil)
		if err != nil {
			t.Fatalf("NewRoundTripperTransport: %v", err)
		}
		edgeRT := sleepTestRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ok")),
				Header:     make(http.Header),
			}, nil
		})
		gkeDrv, err := sleepdriver.NewGKEPodSnapshotDriver(sleepdriver.GKEPodSnapshotConfig{
			Client:       kube.NewClient(ns, tr),
			HTTPClient:   &http.Client{Transport: edgeRT},
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewGKEPodSnapshotDriver: %v", err)
		}

		snapRef := snapID
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		root := isolatedRootFixture(gwID, "running")
		root.DesiredRelease = 1
		root.LiveRelease = &liveRel
		root.EphemeralWriter = map[string]any{"podName": "octogee-gateway-" + gwID + "-restored", "podUid": "uid-restored-11"}
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root:    root,
				Release: &platformstate.GatewayRelease{PayloadHash: snapHash},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           gwID,
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          11,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		sup := &fakeSupervisorClient{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "uid-restored-11"}, nil
			},
		}
		isLeader := true
		srv := newTestAdminSleepServer(store, gkeDrv, sup, &isLeader, nil)

		// 1. Successful wake sets ps-name while scaling 0 -> 1 and leaves running Deployment untouched.
		rec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("wake got %d (%s), want 200", rec.Code, rec.Body.String())
		}
		mu.Lock()
		if len(deploymentPatches) != 1 {
			mu.Unlock()
			t.Fatalf("deploymentPatches after wake = %d, want 1 (no post-wake template mutation/rollout)", len(deploymentPatches))
		}
		if replicas != 1 {
			mu.Unlock()
			t.Fatalf("replicas after wake = %d, want 1", replicas)
		}
		if depAnnotations[sleepdriver.GKEPodSnapshotAnnotation] != snapID {
			mu.Unlock()
			t.Fatalf("running Deployment annotation = %v, want %q unchanged after wake", depAnnotations[sleepdriver.GKEPodSnapshotAnnotation], snapID)
		}
		mu.Unlock()

		// 2. Attempting to clear restore annotation while Deployment is running (replicas=1) reports cleared=false and leaves Deployment untouched.
		cleared, err := gkeDrv.ClearRestoreAnnotation(context.Background(), sleepdriver.GatewaySleepTarget{GatewayID: gwID, Namespace: ns}, snapID)
		if err != nil {
			t.Fatalf("ClearRestoreAnnotation while running err = %v", err)
		}
		if cleared {
			t.Fatal("ClearRestoreAnnotation while running returned cleared=true, want false")
		}
		mu.Lock()
		if len(deploymentPatches) != 1 || depAnnotations[sleepdriver.GKEPodSnapshotAnnotation] != snapID {
			mu.Unlock()
			t.Fatalf("ClearRestoreAnnotation modified running Deployment: patches=%d ann=%v", len(deploymentPatches), depAnnotations)
		}
		mu.Unlock()

		// 3. Putting gateway back to sleep scales to 0 and clears stale ps-name annotation while scaled down.
		sleepRec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+gwID+"/sleep", `{}`, true)
		if sleepRec.Code != http.StatusOK {
			t.Fatalf("sleep got %d (%s), want 200", sleepRec.Code, sleepRec.Body.String())
		}
		mu.Lock()
		if replicas != 0 {
			mu.Unlock()
			t.Fatalf("replicas after sleep = %d, want 0", replicas)
		}
		if _, exists := depAnnotations[sleepdriver.GKEPodSnapshotAnnotation]; exists {
			mu.Unlock()
			t.Fatalf("stale ps-name annotation was not cleared during scale-to-0 sleep: %v", depAnnotations)
		}
		mu.Unlock()
	})

	t.Run("aborted snapshot wake clears restore annotation guarded by expected snapshot ID", func(t *testing.T) {
		snapRef := "ps-iso-wake-abort-12"
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-wake-abort", "running")},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           "iso-wake-abort",
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          12,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		store.precondition.Root.DesiredRelease = 1
		store.precondition.Root.LiveRelease = &liveRel

		drv := &fakeSleepDriver{
			name: platformstate.SleepDriverGKEPodSnapshot,
			restoreFn: func(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
				return sleepdriver.WakeResult{}, errors.New("snapshot restore timed out")
			},
		}
		sup := &fakeSupervisorClient{}
		leader := true
		srv := newTestAdminSleepServer(store, drv, sup, &leader, nil)

		rec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-wake-abort/wake", `{}`, true)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("aborted wake got %d (%s), want 502", rec.Code, rec.Body.String())
		}
		if drv.clearAnnotationCalls.Load() != 1 {
			t.Fatalf("ClearRestoreAnnotation calls=%d, want 1 on aborted snapshot wake", drv.clearAnnotationCalls.Load())
		}
		drv.clearMu.Lock()
		gotIDs := append([]string(nil), drv.clearedSnapshotIDs...)
		drv.clearMu.Unlock()
		if len(gotIDs) != 1 || gotIDs[0] != snapRef {
			t.Fatalf("clearedSnapshotIDs = %v, want [%s]", gotIDs, snapRef)
		}
	})

	t.Run("failed pre-wake ClearRestoreAnnotation fails closed before Restore and retries on next wake", func(t *testing.T) {
		snapRef := "ps-iso-wake-retry-13"
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-wake-retry", "running")},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           "iso-wake-retry",
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          13,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		store.precondition.Root.DesiredRelease = 1
		store.precondition.Root.LiveRelease = &liveRel

		var clearAttempts int
		var restoreAttempts int
		drv := &fakeSleepDriver{
			name: platformstate.SleepDriverGKEPodSnapshot,
			restoreFn: func(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
				restoreAttempts++
				if restoreAttempts == 1 {
					return sleepdriver.WakeResult{}, errors.New("restore failed")
				}
				return sleepdriver.WakeResult{
					Origin:    "http://10.4.2.40:3001",
					PodName:   "octogee-gateway-iso-wake-retry-new",
					PodUID:    "uid-new-40",
					CacheTier: "cold_boot",
				}, nil
			},
			clearAnnotationFn: func(context.Context, sleepdriver.GatewaySleepTarget, string) (bool, error) {
				clearAttempts++
				// Fail initial abort clear and pre-restore retry on wake #2; succeed on wake #3.
				if clearAttempts <= 2 {
					return false, errors.New("transient k8s conflict")
				}
				return true, nil
			},
		}
		sup := &fakeSupervisorClient{}
		leader := true
		srv := newTestAdminSleepServer(store, drv, sup, &leader, nil)

		// Wake #1 aborts; ClearRestoreAnnotation fails and stays pending.
		rec1 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-wake-retry/wake", `{}`, true)
		if rec1.Code != http.StatusBadGateway {
			t.Fatalf("wake #1 got %d (%s), want 502", rec1.Code, rec1.Body.String())
		}
		if drv.clearAnnotationCalls.Load() != 1 || restoreAttempts != 1 {
			t.Fatalf("after wake #1 clearCalls=%d restoreAttempts=%d, want 1 and 1", drv.clearAnnotationCalls.Load(), restoreAttempts)
		}

		// Wake #2 retries ClearRestoreAnnotation before Restore; because it fails, orchestrator
		// MUST fail closed via abortWake and NEVER invoke Restore while stale annotation remains.
		rec2 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-wake-retry/wake", `{}`, true)
		if rec2.Code != http.StatusBadGateway {
			t.Fatalf("wake #2 got %d (%s), want 502", rec2.Code, rec2.Body.String())
		}
		if drv.clearAnnotationCalls.Load() != 2 {
			t.Fatalf("after wake #2 clearCalls=%d, want 2", drv.clearAnnotationCalls.Load())
		}
		if restoreAttempts != 1 {
			t.Fatalf("Restore was called despite failed pre-wake ClearRestoreAnnotation: restoreAttempts=%d, want 1", restoreAttempts)
		}

		// Wake #3 clears the stale annotation, then invokes cold-boot Restore and succeeds.
		rec3 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-wake-retry/wake", `{}`, true)
		if rec3.Code != http.StatusOK {
			t.Fatalf("wake #3 got %d (%s), want 200", rec3.Code, rec3.Body.String())
		}
		if drv.clearAnnotationCalls.Load() != 3 || restoreAttempts != 2 {
			t.Fatalf("after wake #3 clearCalls=%d restoreAttempts=%d, want 3 and 2", drv.clearAnnotationCalls.Load(), restoreAttempts)
		}
		drv.clearMu.Lock()
		gotIDs := append([]string(nil), drv.clearedSnapshotIDs...)
		drv.clearMu.Unlock()
		if len(gotIDs) != 3 || gotIDs[0] != snapRef || gotIDs[1] != snapRef || gotIDs[2] != snapRef {
			t.Fatalf("clearedSnapshotIDs = %v, want 3 attempts with %q", gotIDs, snapRef)
		}
	})

	t.Run("fresh SleepWakeOrchestrator after restart recovers and clears stale restore annotation before scaling up", func(t *testing.T) {
		snapRef := "ps-iso-restart-14"
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-restart", "running")},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           "iso-restart",
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          14,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		store.precondition.Root.DesiredRelease = 1
		store.precondition.Root.LiveRelease = &liveRel

		var events []string
		failClear := true
		drv := &fakeSleepDriver{
			name: platformstate.SleepDriverGKEPodSnapshot,
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
				events = append(events, "restore:"+ref.ID)
				if ref.ID != "" {
					return sleepdriver.WakeResult{}, errors.New("snapshot restore failed")
				}
				return sleepdriver.WakeResult{
					Origin:    "http://10.4.2.50:3001",
					PodName:   "octogee-gateway-iso-restart-cold",
					PodUID:    "uid-cold-50",
					CacheTier: "cold_boot",
				}, nil
			},
			clearAnnotationFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, expected string) (bool, error) {
				events = append(events, "clear:"+expected)
				if failClear {
					return false, errors.New("k8s unreachable before crash")
				}
				return true, nil
			},
		}
		sup := &fakeSupervisorClient{}
		leader := true

		// Leader #1 attempts snapshot wake, aborts, and fails ClearRestoreAnnotation before crashing.
		srv1 := newTestAdminSleepServer(store, drv, sup, &leader, nil)
		rec1 := doAdminSleepReq(srv1, http.MethodPost, "/api/admin/gateways/iso-restart/wake", `{}`, true)
		if rec1.Code != http.StatusBadGateway {
			t.Fatalf("leader #1 wake got %d (%s), want 502", rec1.Code, rec1.Body.String())
		}

		// Simulate process restart / leader failover: fresh SleepWakeOrchestrator over the SAME store.
		srv2 := newTestAdminSleepServer(store, drv, sup, &leader, nil)

		// While clear still fails on leader #2, it must fail closed without calling Restore.
		rec2 := doAdminSleepReq(srv2, http.MethodPost, "/api/admin/gateways/iso-restart/wake", `{}`, true)
		if rec2.Code != http.StatusBadGateway {
			t.Fatalf("leader #2 wake while clear fails got %d (%s), want 502", rec2.Code, rec2.Body.String())
		}

		// Once clear succeeds on leader #2, it clears snapRef strictly BEFORE cold-boot Restore.
		failClear = false
		rec3 := doAdminSleepReq(srv2, http.MethodPost, "/api/admin/gateways/iso-restart/wake", `{}`, true)
		if rec3.Code != http.StatusOK {
			t.Fatalf("leader #2 recovery wake got %d (%s), want 200", rec3.Code, rec3.Body.String())
		}

		wantEvents := []string{"restore:" + snapRef, "clear:" + snapRef, "clear:" + snapRef, "clear:" + snapRef, "restore:"}
		if len(events) != len(wantEvents) {
			t.Fatalf("events = %v, want %v", events, wantEvents)
		}
		for i := range wantEvents {
			if events[i] != wantEvents[i] {
				t.Fatalf("events[%d] = %q, want %q (all=%v)", i, events[i], wantEvents[i], events)
			}
		}
	})

	t.Run("real GKEPodSnapshotDriver abort at replicas=1 retains pending clear until scale-to-0", func(t *testing.T) {
		const gwID = "iso-abort-running"
		const ns = "default"
		const snapID = "ps-iso-abort-running-15"

		var mu sync.Mutex
		replicas := 0
		depRV := 200
		depAnnotations := map[string]any{}
		failScaleDown := false
		var patchOps []string

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			writeResp := func(status int, payload any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(payload)
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				annCopy := make(map[string]any, len(depAnnotations))
				for k, v := range depAnnotations {
					annCopy[k] = v
				}
				writeResp(http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "octogee-gateway-" + gwID,
						"uid":             "dep-uid-" + gwID,
						"resourceVersion": fmt.Sprintf("%d", depRV),
					},
					"spec": map[string]any{
						"replicas": replicas,
						"template": map[string]any{
							"metadata": map[string]any{
								"annotations": annCopy,
							},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/replicasets/octogee-gateway-"+gwID+"-rs":
				writeResp(http.StatusOK, map[string]any{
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
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				var patch map[string]any
				_ = json.NewDecoder(r.Body).Decode(&patch)
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok {
						if int(rep) == 0 && failScaleDown {
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						replicas = int(rep)
						patchOps = append(patchOps, fmt.Sprintf("scale:%d", replicas))
					}
					if tmpl, ok := spec["template"].(map[string]any); ok {
						if tMeta, ok := tmpl["metadata"].(map[string]any); ok {
							if pAnn, ok := tMeta["annotations"].(map[string]any); ok {
								for k, v := range pAnn {
									if v == nil {
										delete(depAnnotations, k)
										patchOps = append(patchOps, "clear:"+k)
									} else {
										depAnnotations[k] = v
										patchOps = append(patchOps, fmt.Sprintf("set:%s=%v", k, v))
									}
								}
							}
						}
					}
				}
				depRV++
				writeResp(http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/"+ns+"/pods":
				if replicas == 0 {
					writeResp(http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeResp(http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name": "octogee-gateway-" + gwID + "-pod",
								"uid":  "uid-pod-15",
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
							"spec": map[string]any{"nodeName": "gke-node-1"},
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

		kubeRT := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			k8sHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", kubeRT, nil)
		if err != nil {
			t.Fatalf("NewRoundTripperTransport: %v", err)
		}
		edgeRT := sleepTestRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ok")),
				Header:     make(http.Header),
			}, nil
		})
		gkeDrv, err := sleepdriver.NewGKEPodSnapshotDriver(sleepdriver.GKEPodSnapshotConfig{
			Client:       kube.NewClient(ns, tr),
			HTTPClient:   &http.Client{Transport: edgeRT},
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewGKEPodSnapshotDriver: %v", err)
		}

		snapRef := snapID
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		root := isolatedRootFixture(gwID, "running")
		root.DesiredRelease = 1
		root.LiveRelease = &liveRel
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root:    root,
				Release: &platformstate.GatewayRelease{PayloadHash: snapHash},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           gwID,
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          15,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		failPostWake := true
		sup := &fakeSupervisorClient{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if failPostWake {
					return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed after pod started")
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "uid-pod-15"}, nil
			},
		}
		isLeader := true
		srv := newTestAdminSleepServer(store, gkeDrv, sup, &isLeader, nil)

		// Wake #1 scales Deployment to replicas=1 with ps-name=snapID, then PostWake fails.
		// Simulate transient scale-to-0 failure during abortWake so Deployment remains at replicas=1 with stale ps-name.
		mu.Lock()
		failScaleDown = true
		mu.Unlock()
		rec1 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		if rec1.Code != http.StatusBadGateway {
			t.Fatalf("wake #1 got %d (%s), want 502", rec1.Code, rec1.Body.String())
		}
		mu.Lock()
		if replicas != 1 || depAnnotations[sleepdriver.GKEPodSnapshotAnnotation] != snapID {
			mu.Unlock()
			t.Fatalf("after wake #1 with failed abort scale-down: replicas=%d ann=%v, want replicas=1 ps-name=%s", replicas, depAnnotations, snapID)
		}
		patchesAfterWake1 := len(patchOps)
		mu.Unlock()

		// Wake #2 while scale-to-0 still fails MUST fail closed without clearing or cold-booting over the running pod.
		failPostWake = false
		rec2 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		if rec2.Code != http.StatusBadGateway {
			t.Fatalf("wake #2 while scale-to-0 fails got %d (%s), want 502", rec2.Code, rec2.Body.String())
		}
		mu.Lock()
		if len(patchOps) != patchesAfterWake1 {
			mu.Unlock()
			t.Fatalf("wake #2 unexpectedly mutated Deployment while scale-down failed: %v", patchOps)
		}
		// Allow scale-to-0 to succeed WITHOUT manually changing replicas: wake #3 on a fresh orchestrator
		// must automatically scale 1 -> 0, clear stale ps-name, and cold-boot cleanly to replicas=1.
		failScaleDown = false
		mu.Unlock()

		srvAfterRestart := newTestAdminSleepServer(store, gkeDrv, sup, &isLeader, nil)
		rec3 := doAdminSleepReq(srvAfterRestart, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		if rec3.Code != http.StatusOK {
			t.Fatalf("wake #3 automatic scale-down recovery got %d (%s), want 200", rec3.Code, rec3.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if _, exists := depAnnotations[sleepdriver.GKEPodSnapshotAnnotation]; exists {
			t.Fatalf("stale ps-name annotation survived automatic cold-boot recovery: %v", depAnnotations)
		}
		if replicas != 1 {
			t.Fatalf("replicas after wake #3 = %d, want 1", replicas)
		}
		// Verify patch sequence scaled down to 0 and cleared ps-name before scaling back to 1.
		wantSubseq := []string{"scale:0", "clear:" + sleepdriver.GKEPodSnapshotAnnotation, "scale:1"}
		subIdx := 0
		for _, op := range patchOps[patchesAfterWake1:] {
			if subIdx < len(wantSubseq) && op == wantSubseq[subIdx] {
				subIdx++
			}
		}
		if subIdx != len(wantSubseq) {
			t.Fatalf("recovery patchOps = %v, want subsequence %v", patchOps[patchesAfterWake1:], wantSubseq)
		}
	})

	t.Run("preserves older pending snapshot ID without overwriting and clears both pending and durable storedSnapRef", func(t *testing.T) {
		snapA := "ps-iso-multi-A"
		snapB := "ps-iso-multi-B"
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1

		// Case 1a & 1b: pendingAnnotationClear holds snapA, snapshot wake targets healthy snapB.
		// When pre-wake clear(snapA) hits EITHER a transient error OR returns deferred (cleared=false)
		// before Restore is attempted, abortWake MUST preserve WakeModeSnapshot (NOT downgrade to cold_boot)
		// and preserve snapA in pending, so the next wake clears snapA and restores snapB in snapshot mode.
		for _, tc := range []struct {
			name        string
			gatewayID   string
			firstErr    error
			firstResult bool
		}{
			{
				name:        "transient_error_preserves_snapshot_mode",
				gatewayID:   "iso-multi-err",
				firstErr:    errors.New("transient k8s error clearing snapA"),
				firstResult: false,
			},
			{
				name:        "deferred_clear_preserves_snapshot_mode",
				gatewayID:   "iso-multi-defer",
				firstErr:    nil,
				firstResult: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := &fakeSleepWakeStore{
					precondition: &WakePreconditionState{Root: isolatedRootFixture(tc.gatewayID, "running")},
					sleepState: &platformstate.GatewaySleepState{
						GatewayID:           tc.gatewayID,
						SleepState:          platformstate.SleepStateSleeping,
						SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
						SleepEpoch:          20,
						WakeMode:            platformstate.WakeModeSnapshot,
						SnapshotRef:         &snapB,
						SnapshotPayloadHash: &snapHash,
						SnapshotRelease:     &snapRel,
					},
				}
				store.precondition.Root.DesiredRelease = 1
				store.precondition.Root.LiveRelease = &liveRel

				failSnapAOnce := true
				var clearedOrder []string
				var restoreRefs []string
				drv := &fakeSleepDriver{
					name: platformstate.SleepDriverGKEPodSnapshot,
					restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
						restoreRefs = append(restoreRefs, ref.ID)
						return sleepdriver.WakeResult{
							Origin:    "http://10.4.2.60:3001",
							PodName:   "octogee-gateway-" + tc.gatewayID + "-warm",
							PodUID:    "uid-multi-60",
							CacheTier: "warm",
						}, nil
					},
					clearAnnotationFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, expected string) (bool, error) {
						clearedOrder = append(clearedOrder, expected)
						if expected == snapA && failSnapAOnce {
							failSnapAOnce = false
							return tc.firstResult, tc.firstErr
						}
						return true, nil
					},
				}
				sup := &fakeSupervisorClient{}
				leader := true
				srv := newTestAdminSleepServer(store, drv, sup, &leader, nil)
				srv.deps.SleepOrchestrator.recordPendingAnnotationClear(tc.gatewayID, snapA)

				// Wake #1 fails/defers pre-wake clear(snapA): Restore MUST NOT run, WakeMode MUST remain snapshot,
				// and pendingAnnotationClear MUST keep snapA.
				rec1 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+tc.gatewayID+"/wake", `{}`, true)
				if rec1.Code != http.StatusBadGateway {
					t.Fatalf("wake #1 got %d (%s), want 502", rec1.Code, rec1.Body.String())
				}
				if len(restoreRefs) != 0 {
					t.Fatalf("wake #1 must not call Restore on pre-wake clear failure, got %v", restoreRefs)
				}
				if store.sleepState.WakeMode != platformstate.WakeModeSnapshot {
					t.Fatalf("WakeMode after pre-Restore abort = %q, want %q", store.sleepState.WakeMode, platformstate.WakeModeSnapshot)
				}
				if pending := srv.deps.SleepOrchestrator.getPendingAnnotationClears(tc.gatewayID); len(pending) != 1 || pending[0] != snapA {
					t.Fatalf("pendingAnnotationClear after wake #1 = %v, want [%s]", pending, snapA)
				}

				// Wake #2 clears snapA and restores original snapB in snapshot mode.
				rec2 := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+tc.gatewayID+"/wake", `{}`, true)
				if rec2.Code != http.StatusOK {
					t.Fatalf("wake #2 got %d (%s), want 200", rec2.Code, rec2.Body.String())
				}
				wantCleared := []string{snapA, snapA}
				if len(clearedOrder) != len(wantCleared) || clearedOrder[0] != snapA || clearedOrder[1] != snapA {
					t.Fatalf("clearedOrder = %v, want %v", clearedOrder, wantCleared)
				}
				if len(restoreRefs) != 1 || restoreRefs[0] != snapB {
					t.Fatalf("restoreRefs = %v, want [%s] (original snapshot preserved)", restoreRefs, snapB)
				}
			})
		}

		// Case 2: cold_boot with durable storedSnapRef=snapB AND older pending=snapA clears BOTH snapA and snapB before Restore.
		storeCold := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-multi-cold", "running")},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           "iso-multi-cold",
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          21,
				WakeMode:            platformstate.WakeModeColdBoot,
				SnapshotRef:         &snapB,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		storeCold.precondition.Root.DesiredRelease = 1
		storeCold.precondition.Root.LiveRelease = &liveRel
		var coldCleared []string
		var coldRestoreRefs []string
		drvCold := &fakeSleepDriver{
			name: platformstate.SleepDriverGKEPodSnapshot,
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
				coldRestoreRefs = append(coldRestoreRefs, ref.ID)
				return sleepdriver.WakeResult{
					Origin:    "http://10.4.2.61:3001",
					PodName:   "octogee-gateway-iso-multi-cold-new",
					PodUID:    "uid-multi-61",
					CacheTier: "cold_boot",
				}, nil
			},
			clearAnnotationFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, expected string) (bool, error) {
				coldCleared = append(coldCleared, expected)
				return true, nil
			},
		}
		supCold := &fakeSupervisorClient{}
		leaderCold := true
		srvCold := newTestAdminSleepServer(storeCold, drvCold, supCold, &leaderCold, nil)
		srvCold.deps.SleepOrchestrator.recordPendingAnnotationClear("iso-multi-cold", snapA)
		recCold := doAdminSleepReq(srvCold, http.MethodPost, "/api/admin/gateways/iso-multi-cold/wake", `{}`, true)
		if recCold.Code != http.StatusOK {
			t.Fatalf("cold_boot wake got %d (%s), want 200", recCold.Code, recCold.Body.String())
		}
		if len(coldCleared) != 2 || coldCleared[0] != snapA || coldCleared[1] != snapB {
			t.Fatalf("coldCleared = %v, want [%s %s]", coldCleared, snapA, snapB)
		}
		if len(coldRestoreRefs) != 1 || coldRestoreRefs[0] != "" {
			t.Fatalf("coldRestoreRefs = %v, want single cold-boot restore", coldRestoreRefs)
		}
	})

	t.Run("stalled abort stop fallback after deferred clear does not scale down workload woken by a second orchestrator", func(t *testing.T) {
		const gwID = "iso-stale-stop-race"
		const ns = "default"
		const snapID = "ps-iso-stale-stop-19"

		var mu sync.Mutex
		replicas := 0
		depRV := 300
		depAnnotations := map[string]any{}
		staleStopPaused := make(chan struct{})
		releaseStaleStop := make(chan struct{})
		pauseNextScaleZero := false
		staleStopHit409 := false
		var scaleHistory []string

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeResp := func(status int, payload any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(payload)
			}

			if r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID {
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				shouldPause := false
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok && int(rep) == 0 {
						mu.Lock()
						if pauseNextScaleZero {
							pauseNextScaleZero = false
							shouldPause = true
						}
						mu.Unlock()
					}
				}
				if shouldPause {
					// Orchestrator #1's abort stop fallback read the Deployment while
					// ps-name=snapID and replicas=1, and now stalls right before its
					// scale-to-0 PATCH reaches Kubernetes while Orchestrator #2 takes over.
					close(staleStopPaused)
					<-releaseStaleStop
				}

				mu.Lock()
				defer mu.Unlock()
				if pMeta, ok := patch["metadata"].(map[string]any); ok {
					if uid, _ := pMeta["uid"].(string); uid != "" && uid != "dep-uid-"+gwID {
						w.WriteHeader(http.StatusConflict)
						return
					}
					if rv, _ := pMeta["resourceVersion"].(string); rv != "" && rv != fmt.Sprintf("%d", depRV) {
						if shouldPause {
							staleStopHit409 = true
						}
						w.WriteHeader(http.StatusConflict)
						return
					}
				}
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok {
						replicas = int(rep)
						scaleHistory = append(scaleHistory, fmt.Sprintf("scale:%d@rv=%d", replicas, depRV))
					}
					if tmpl, ok := spec["template"].(map[string]any); ok {
						if tMeta, ok := tmpl["metadata"].(map[string]any); ok {
							if pAnn, ok := tMeta["annotations"].(map[string]any); ok {
								for k, v := range pAnn {
									if v == nil {
										delete(depAnnotations, k)
									} else {
										depAnnotations[k] = v
									}
								}
							}
						}
					}
				}
				depRV++
				writeResp(http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID}})
				return
			}

			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				annCopy := make(map[string]any, len(depAnnotations))
				for k, v := range depAnnotations {
					annCopy[k] = v
				}
				writeResp(http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "octogee-gateway-" + gwID,
						"uid":             "dep-uid-" + gwID,
						"resourceVersion": fmt.Sprintf("%d", depRV),
					},
					"spec": map[string]any{
						"replicas": replicas,
						"template": map[string]any{
							"metadata": map[string]any{
								"annotations": annCopy,
							},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/replicasets/octogee-gateway-"+gwID+"-rs":
				writeResp(http.StatusOK, map[string]any{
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
					writeResp(http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeResp(http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name": "octogee-gateway-" + gwID + "-pod",
								"uid":  "uid-pod-19",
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
							"spec": map[string]any{"nodeName": "gke-node-1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.79",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		kubeRT := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			k8sHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", kubeRT, nil)
		if err != nil {
			t.Fatalf("NewRoundTripperTransport: %v", err)
		}
		edgeRT := sleepTestRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ok")),
				Header:     make(http.Header),
			}, nil
		})
		gkeDrv, err := sleepdriver.NewGKEPodSnapshotDriver(sleepdriver.GKEPodSnapshotConfig{
			Client:       kube.NewClient(ns, tr),
			HTTPClient:   &http.Client{Transport: edgeRT},
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewGKEPodSnapshotDriver: %v", err)
		}

		snapRef := snapID
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		root := isolatedRootFixture(gwID, "running")
		root.DesiredRelease = 1
		root.LiveRelease = &liveRel
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root:    root,
				Release: &platformstate.GatewayRelease{PayloadHash: snapHash},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           gwID,
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          19,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}

		sup1 := &fakeSupervisorClient{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				// Arm pause on Orchestrator #1's upcoming abort scale-to-0 PATCH.
				mu.Lock()
				pauseNextScaleZero = true
				mu.Unlock()
				return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed on leader #1")
			},
		}
		sup2 := &fakeSupervisorClient{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "uid-pod-19"}, nil
			},
		}
		leader1 := true
		leader2 := true
		srv1 := newTestAdminSleepServer(store, gkeDrv, sup1, &leader1, nil)
		srv2 := newTestAdminSleepServer(store, gkeDrv, sup2, &leader2, nil)

		wake1Done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			wake1Done <- doAdminSleepReq(srv1, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		}()

		// Wait until Orchestrator #1's abort stop fallback is paused right before its scale-to-0 PATCH.
		<-staleStopPaused

		// Verify Orchestrator #1 has NOT yet called AbortWake (cleanup runs while the wake epoch is still held!).
		store.mu.Lock()
		if store.abortWakeCalls != 0 {
			store.mu.Unlock()
			t.Fatalf("AbortWake was already called (%d times) before abort annotation cleanup finished", store.abortWakeCalls)
		}
		// Simulate lease expiry / leader failover to Orchestrator #2 (row reclaimed back to sleeping cold_boot).
		store.sleepState.SleepState = platformstate.SleepStateSleeping
		store.sleepState.WakeMode = platformstate.WakeModeColdBoot
		store.sleepState.SleepEpoch = 20
		store.mu.Unlock()

		// Orchestrator #2 runs a complete cold-boot wake: scales 1->0, clears snapID, scales 0->1, commits awake.
		rec2 := doAdminSleepReq(srv2, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		if rec2.Code != http.StatusOK {
			close(releaseStaleStop)
			t.Fatalf("orchestrator #2 wake got %d (%s), want 200", rec2.Code, rec2.Body.String())
		}

		// Now resume Orchestrator #1's stalled stop fallback!
		close(releaseStaleStop)
		rec1 := <-wake1Done
		if rec1.Code != http.StatusBadGateway {
			t.Fatalf("orchestrator #1 wake got %d (%s), want 502", rec1.Code, rec1.Body.String())
		}

		mu.Lock()
		defer mu.Unlock()
		if !staleStopHit409 {
			t.Fatalf("expected Orchestrator #1's stale scale-to-0 PATCH to be rejected with 409 Conflict; scaleHistory=%v", scaleHistory)
		}
		if replicas != 1 {
			t.Fatalf("stalled Orchestrator #1 scaled down Orchestrator #2's woken Deployment: replicas=%d, want 1 (scaleHistory=%v)", replicas, scaleHistory)
		}
		if _, exists := depAnnotations[sleepdriver.GKEPodSnapshotAnnotation]; exists {
			t.Fatalf("unexpected ps-name annotation after Orchestrator #2 wake: %v", depAnnotations)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.sleepState.SleepState != platformstate.SleepStateAwake {
			t.Fatalf("gateway sleep state = %q, want awake", store.sleepState.SleepState)
		}
	})

	t.Run("CommitAwake persists awake then returns error leaves healthy workload running without scale-down", func(t *testing.T) {
		const gwID = "iso-commit-uncertain"
		const ns = "default"
		const snapID = "ps-iso-commit-uncertain-22"

		var mu sync.Mutex
		replicas := 0
		depRV := 400
		depAnnotations := map[string]any{}
		scaleDownCalls := 0

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			writeResp := func(status int, payload any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(payload)
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				annCopy := make(map[string]any, len(depAnnotations))
				for k, v := range depAnnotations {
					annCopy[k] = v
				}
				writeResp(http.StatusOK, map[string]any{
					"metadata": map[string]any{
						"name":            "octogee-gateway-" + gwID,
						"uid":             "dep-uid-" + gwID,
						"resourceVersion": fmt.Sprintf("%d", depRV),
					},
					"spec": map[string]any{
						"replicas": replicas,
						"template": map[string]any{"metadata": map[string]any{"annotations": annCopy}},
					},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/"+ns+"/deployments/octogee-gateway-"+gwID:
				var patch map[string]any
				_ = json.NewDecoder(r.Body).Decode(&patch)
				if spec, ok := patch["spec"].(map[string]any); ok {
					if rep, ok := spec["replicas"].(float64); ok {
						if int(rep) == 0 {
							scaleDownCalls++
						}
						replicas = int(rep)
					}
					if tmpl, ok := spec["template"].(map[string]any); ok {
						if tMeta, ok := tmpl["metadata"].(map[string]any); ok {
							if pAnn, ok := tMeta["annotations"].(map[string]any); ok {
								for k, v := range pAnn {
									if v == nil {
										delete(depAnnotations, k)
									} else {
										depAnnotations[k] = v
									}
								}
							}
						}
					}
				}
				depRV++
				writeResp(http.StatusOK, map[string]any{"metadata": map[string]any{"name": "octogee-gateway-" + gwID}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/"+ns+"/pods":
				if replicas == 0 {
					writeResp(http.StatusOK, map[string]any{"items": []any{}})
					return
				}
				writeResp(http.StatusOK, map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{
								"name": "octogee-gateway-" + gwID + "-pod",
								"uid":  "uid-pod-22",
							},
							"spec": map[string]any{"nodeName": "gke-node-1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.88",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		kubeRT := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			k8sHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", kubeRT, nil)
		if err != nil {
			t.Fatalf("NewRoundTripperTransport: %v", err)
		}
		edgeRT := sleepTestRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
		})
		gkeDrv, err := sleepdriver.NewGKEPodSnapshotDriver(sleepdriver.GKEPodSnapshotConfig{
			Client:       kube.NewClient(ns, tr),
			HTTPClient:   &http.Client{Transport: edgeRT},
			PollInterval: 2 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewGKEPodSnapshotDriver: %v", err)
		}

		snapRef := snapID
		snapHash := "hash-1"
		snapRel := int64(1)
		liveRel := 1
		root := isolatedRootFixture(gwID, "running")
		root.DesiredRelease = 1
		root.LiveRelease = &liveRel
		baseStore := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root:    root,
				Release: &platformstate.GatewayRelease{PayloadHash: snapHash},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:           gwID,
				SleepState:          platformstate.SleepStateSleeping,
				SleepDriver:         platformstate.SleepDriverGKEPodSnapshot,
				SleepEpoch:          22,
				WakeMode:            platformstate.WakeModeSnapshot,
				SnapshotRef:         &snapRef,
				SnapshotPayloadHash: &snapHash,
				SnapshotRelease:     &snapRel,
			},
		}
		store := &commitAwakeErrAfterPersistStore{
			fakeSleepWakeStore: baseStore,
			commitErr:          context.DeadlineExceeded,
		}
		sup := &fakeSupervisorClient{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "uid-pod-22"}, nil
			},
		}
		leader := true
		srv := newTestAdminSleepServer(baseStore, gkeDrv, sup, &leader, nil)
		srv.deps.SleepOrchestrator.store = store

		rec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("wake after committed CommitAwake reply error got %d (%s), want 200", rec.Code, rec.Body.String())
		}
		mu.Lock()
		if replicas != 1 || scaleDownCalls != 0 {
			mu.Unlock()
			t.Fatalf("healthy woken Deployment was scaled down: replicas=%d scaleDownCalls=%d", replicas, scaleDownCalls)
		}
		mu.Unlock()
		baseStore.mu.Lock()
		defer baseStore.mu.Unlock()
		if baseStore.abortWakeCalls != 0 {
			t.Fatalf("abortWakeCalls = %d, want 0 when CommitAwake already persisted awake", baseStore.abortWakeCalls)
		}
		if baseStore.sleepState.SleepState != platformstate.SleepStateAwake {
			t.Fatalf("sleepState = %q, want awake", baseStore.sleepState.SleepState)
		}
	})

	t.Run("TriggerSleep evicts prior clearedAnnotation entries across sleep cycles", func(t *testing.T) {
		const gwID = "iso-evict-cleared"
		liveRel := 1
		root := isolatedRootFixture(gwID, "running")
		root.DesiredRelease = 1
		root.LiveRelease = &liveRel
		root.EphemeralWriter = map[string]any{"podName": "octogee-gateway-" + gwID + "-pod", "podUid": "uid-evict-1"}
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root:    root,
				Release: &platformstate.GatewayRelease{PayloadHash: "hash-evict"},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID:  gwID,
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 30,
			},
		}
		drv := &fakeSleepDriver{
			name: platformstate.SleepDriverGKEPodSnapshot,
			freezeFn: func(context.Context, sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
				return sleepdriver.SnapshotRef{Driver: platformstate.SleepDriverGKEPodSnapshot, ID: "ps-new-31", Release: 1}, nil
			},
		}
		sup := &fakeSupervisorClient{}
		leader := true
		srv := newTestAdminSleepServer(store, drv, sup, &leader, nil)
		orch := srv.deps.SleepOrchestrator
		orch.markAnnotationCleared(gwID, "ps-old-28")
		orch.markAnnotationCleared(gwID, "ps-old-29")

		rec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+gwID+"/sleep", `{}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("sleep got %d (%s), want 200", rec.Code, rec.Body.String())
		}
		orch.mu.Lock()
		remaining := len(orch.clearedAnnotation[gwID])
		orch.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("clearedAnnotation[%q] has %d stale entries after TriggerSleep, want 0", gwID, remaining)
		}
	})
}

type commitAwakeErrAfterPersistStore struct {
	*fakeSleepWakeStore
	commitErr error
}

func (s *commitAwakeErrAfterPersistStore) CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, nowMs int64) error {
	_ = s.fakeSleepWakeStore.CommitAwake(ctx, gatewayID, expectedEpoch, origin, nowMs)
	return s.commitErr
}
