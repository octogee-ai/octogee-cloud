package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// fakeSnapshotCluster serves one gateway's Deployment, ReplicaSet, pod and pod snapshot.
// Like Kubernetes it refuses a patch whose uid or resourceVersion is stale.
type fakeSnapshotCluster struct {
	gatewayID    string
	nextSnapshot string
	// unowned serves the pod without an owner and has no ReplicaSet.
	unowned bool
	// beforePatch runs without the lock, so it can hold a patch back. A status other than 0 is the response.
	beforePatch func(change string) int

	mu          sync.Mutex
	version     int
	replicas    int
	annotations map[string]any
	accepted    []string
	refused     []string
	trigger     map[string]any
}

type snapshotDeployment struct {
	replicas          int
	restoresFrom      any
	accepted, refused []string
}

func (c *fakeSnapshotCluster) podUID() string { return "uid-pod-" + c.gatewayID }

func (c *fakeSnapshotCluster) deployment() snapshotDeployment {
	c.mu.Lock()
	defer c.mu.Unlock()
	return snapshotDeployment{c.replicas, c.annotations[sleepdriver.GKEPodSnapshotAnnotation], slices.Clone(c.accepted), slices.Clone(c.refused)}
}

func (c *fakeSnapshotCluster) patch(raw io.Reader) int {
	var patch struct {
		Metadata struct{ UID, ResourceVersion string }
		Spec     struct {
			Replicas *int
			Template struct {
				Metadata struct{ Annotations map[string]any }
			}
		}
	}
	if json.NewDecoder(raw).Decode(&patch) != nil {
		return http.StatusBadRequest
	}
	var changes []string
	if patch.Spec.Replicas != nil {
		changes = append(changes, fmt.Sprintf("scale:%d", *patch.Spec.Replicas))
	}
	for key, value := range patch.Spec.Template.Metadata.Annotations {
		if value == nil {
			changes = append(changes, "clear:"+key)
		} else {
			changes = append(changes, fmt.Sprintf("set:%s=%v", key, value))
		}
	}
	change := strings.Join(changes, " ")
	if c.beforePatch != nil {
		if status := c.beforePatch(change); status != 0 {
			return status
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if uid, version := patch.Metadata.UID, patch.Metadata.ResourceVersion; uid != "" && uid != "dep-uid" || version != "" && version != strconv.Itoa(c.version) {
		c.refused = append(c.refused, change)
		return http.StatusConflict
	}
	if patch.Spec.Replicas != nil {
		c.replicas = *patch.Spec.Replicas
	}
	for key, value := range patch.Spec.Template.Metadata.Annotations {
		if value == nil {
			delete(c.annotations, key)
		} else {
			c.annotations[key] = value
		}
	}
	c.version++
	c.accepted = append(c.accepted, change)
	return http.StatusOK
}

func (c *fakeSnapshotCluster) serve(r *http.Request) (int, any) {
	type object = map[string]any
	const apps, snapshots = "/apis/apps/v1/namespaces/default/", "/apis/podsnapshot.gke.io/v1/namespaces/default/"
	name := "octogee-gateway-" + c.gatewayID
	owner := func(kind, name, uid string) []any {
		return []any{object{"apiVersion": "apps/v1", "kind": kind, "name": name, "uid": uid, "controller": true}}
	}
	route := r.Method + " " + r.URL.Path
	if route == "PATCH "+apps+"deployments/"+name {
		return c.patch(r.Body), object{"metadata": object{"name": name}}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case route == "GET "+apps+"deployments/"+name:
		return http.StatusOK, object{
			"metadata": object{"name": name, "uid": "dep-uid", "resourceVersion": strconv.Itoa(c.version)},
			"spec":     object{"replicas": c.replicas, "template": object{"metadata": object{"annotations": maps.Clone(c.annotations)}}},
		}
	case !c.unowned && route == "GET "+apps+"replicasets/"+name+"-rs":
		return http.StatusOK, object{"metadata": object{"name": name + "-rs", "uid": "rs-uid", "ownerReferences": owner("Deployment", name, "dep-uid")}}
	case route == "GET /api/v1/namespaces/default/pods":
		pods := []any{}
		if c.replicas > 0 {
			metadata := object{"name": name + "-pod", "uid": c.podUID()}
			if !c.unowned {
				metadata["ownerReferences"] = owner("ReplicaSet", name+"-rs", "rs-uid")
			}
			pods = append(pods, object{
				"metadata": metadata,
				"spec":     object{"nodeName": "gke-node-1"},
				"status":   object{"phase": "Running", "podIP": "10.4.2.33", "conditions": []any{object{"type": "Ready", "status": "True"}}},
			})
		}
		return http.StatusOK, object{"items": pods}
	case c.nextSnapshot != "" && route == "POST "+snapshots+"podsnapshotmanualtriggers":
		if json.NewDecoder(r.Body).Decode(&c.trigger) != nil {
			return http.StatusBadRequest, nil
		}
		metadata, _ := c.trigger["metadata"].(object)
		metadata["uid"], metadata["resourceVersion"] = "trig-uid", "trig-rv-1"
		return http.StatusCreated, c.trigger
	case c.trigger != nil && strings.HasPrefix(route, "PATCH "+snapshots+"podsnapshotmanualtriggers/"):
		var patch struct {
			Metadata struct{ UID, ResourceVersion string }
		}
		if json.NewDecoder(r.Body).Decode(&patch) != nil {
			return http.StatusBadRequest, nil
		}
		metadata, _ := c.trigger["metadata"].(object)
		if patch.Metadata.UID != metadata["uid"] || patch.Metadata.ResourceVersion != metadata["resourceVersion"] {
			return http.StatusConflict, nil
		}
		metadata["resourceVersion"] = asString(metadata["resourceVersion"]) + "1"
		return http.StatusOK, c.trigger
	case c.trigger != nil && strings.HasPrefix(route, "GET "+snapshots+"podsnapshotmanualtriggers/"):
		trigger := maps.Clone(c.trigger)
		trigger["status"] = object{"snapshotCreated": object{"name": c.nextSnapshot}}
		return http.StatusOK, trigger
	case c.nextSnapshot != "" && route == "GET "+snapshots+"podsnapshots/"+c.nextSnapshot:
		return http.StatusOK, object{"metadata": object{"name": c.nextSnapshot}, "status": object{"ready": true, "nodeName": "gke-node-1"}}
	}
	return http.StatusNotFound, nil
}

func (c *fakeSnapshotCluster) driver(t *testing.T) *sleepdriver.GKEPodSnapshotDriver {
	t.Helper()
	c.version, c.annotations = 100, map[string]any{}
	transport, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", sleepTestRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && c.nextSnapshot == "" {
			t.Errorf("unexpected snapshot request: POST %s", r.URL.Path)
		}
		status, body := c.serve(r)
		rec := httptest.NewRecorder()
		writeJSON(rec, status, body)
		return rec.Result(), nil
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	edge := sleepTestRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
	})
	driver, err := sleepdriver.NewGKEPodSnapshotDriver(sleepdriver.GKEPodSnapshotConfig{
		Client: kube.NewClient("default", transport), HTTPClient: &http.Client{Transport: edge}, PollInterval: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return driver
}

func (c *fakeSnapshotCluster) ready(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
	return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: c.podUID()}, nil
}

// sleepingSnapshotStore knows no payload for the release that the snapshot came from.
func sleepingSnapshotStore(id string, epoch int64, mode, snapshotRef string) *fakeSleepWakeStore {
	hash, release, live := "hash-1", int64(1), 1
	root := isolatedRootFixture(id, "running")
	root.DesiredRelease, root.LiveRelease = 1, &live
	return &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: root},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID: id, SleepState: platformstate.SleepStateSleeping, SleepDriver: platformstate.SleepDriverGKEPodSnapshot, SleepEpoch: epoch,
			WakeMode: mode, SnapshotRef: &snapshotRef, SnapshotPayloadHash: &hash, SnapshotRelease: &release,
		},
	}
}

func expectAdminSleep(t *testing.T, srv *Server, id, action string, want int) {
	t.Helper()
	if rec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/"+id+"/"+action, `{}`, true); rec.Code != want {
		t.Fatalf("%s got %d (%s), want %d", action, rec.Code, rec.Body.String(), want)
	}
}

func TestWakeOrchestratorPreservesRestoreAnnotationOnCommitAwake(t *testing.T) {
	eachRelease := func(name string, run func(*testing.T, *platformstate.GatewayRelease)) {
		t.Run(name, func(t *testing.T) { run(t, nil) })
		t.Run(name+" with a known release payload", func(t *testing.T) { run(t, &platformstate.GatewayRelease{PayloadHash: "hash-1"}) })
	}
	eachRelease("successful snapshot wake does not invoke ClearRestoreAnnotation on fake driver", func(t *testing.T, release *platformstate.GatewayRelease) {
		snapRef := "ps-iso-wake-clear-11"
		store := sleepingSnapshotStore("iso-wake-clear", 11, platformstate.WakeModeSnapshot, snapRef)
		store.precondition.Release = release

		drv := &fakeSleepDriver{name: platformstate.SleepDriverGKEPodSnapshot}
		srv := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)

		expectAdminSleep(t, srv, "iso-wake-clear", "wake", http.StatusOK)
		if drv.clearAnnotationCalls.Load() != 0 {
			t.Fatalf("ClearRestoreAnnotation calls=%d, want 0 after successful wake", drv.clearAnnotationCalls.Load())
		}
	})

	t.Run("running restored Deployment template is unchanged after wake and cleared on next scale-to-zero sleep", func(t *testing.T) {
		const gwID, snapID = "iso-wake-preserve", "ps-iso-wake-preserve-11"
		cluster := &fakeSnapshotCluster{gatewayID: gwID, nextSnapshot: "ps-iso-wake-preserve-13"}
		driver := cluster.driver(t)
		store := sleepingSnapshotStore(gwID, 11, platformstate.WakeModeSnapshot, snapID)
		store.precondition.Release = &platformstate.GatewayRelease{PayloadHash: "hash-1"}
		store.precondition.Root.EphemeralWriter = map[string]any{"podName": "octogee-gateway-" + gwID + "-pod", "podUid": cluster.podUID()}
		srv := newTestAdminSleepServer(store, driver, &fakeSupervisorClient{postWakeFn: cluster.ready}, nil, nil)

		// 1. Successful wake sets ps-name while scaling 0 -> 1 and leaves running Deployment untouched.
		expectAdminSleep(t, srv, gwID, "wake", http.StatusOK)
		if got := cluster.deployment(); len(got.accepted) != 1 || got.replicas != 1 || got.restoresFrom != snapID {
			t.Fatalf("after wake: %+v, want one patch, one replica and %s", got, snapID)
		}

		// 2. Attempting to clear restore annotation while Deployment is running (replicas=1) reports cleared=false and leaves Deployment untouched.
		cleared, err := driver.ClearRestoreAnnotation(t.Context(), sleepdriver.GatewaySleepTarget{GatewayID: gwID, Namespace: "default"}, snapID)
		if err != nil || cleared {
			t.Fatalf("ClearRestoreAnnotation while running = %v, %v, want false", cleared, err)
		}
		if got := cluster.deployment(); len(got.accepted) != 1 || got.restoresFrom != snapID {
			t.Fatalf("ClearRestoreAnnotation modified running Deployment: %+v", got)
		}

		// 3. Putting gateway back to sleep scales to 0 and clears stale ps-name annotation while scaled down.
		expectAdminSleep(t, srv, gwID, "sleep", http.StatusOK)
		if got := cluster.deployment(); got.replicas != 0 || got.restoresFrom != nil {
			t.Fatalf("after sleep: %+v, want no replicas and no restore annotation", got)
		}
	})

	eachRelease("aborted snapshot wake clears restore annotation guarded by expected snapshot ID", func(t *testing.T, release *platformstate.GatewayRelease) {
		snapRef := "ps-iso-wake-abort-12"
		store := sleepingSnapshotStore("iso-wake-abort", 12, platformstate.WakeModeSnapshot, snapRef)
		store.precondition.Release = release

		drv := &fakeSleepDriver{
			name: platformstate.SleepDriverGKEPodSnapshot,
			restoreFn: func(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
				return sleepdriver.WakeResult{}, errors.New("snapshot restore timed out")
			},
		}
		srv := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)

		expectAdminSleep(t, srv, "iso-wake-abort", "wake", http.StatusBadGateway)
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

	eachRelease("failed pre-wake ClearRestoreAnnotation fails closed before Restore and retries on next wake", func(t *testing.T, release *platformstate.GatewayRelease) {
		snapRef := "ps-iso-wake-retry-13"
		store := sleepingSnapshotStore("iso-wake-retry", 13, platformstate.WakeModeSnapshot, snapRef)
		store.precondition.Release = release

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
		srv := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)

		// Wake #1 aborts; ClearRestoreAnnotation fails and stays pending.
		expectAdminSleep(t, srv, "iso-wake-retry", "wake", http.StatusBadGateway)
		if drv.clearAnnotationCalls.Load() != 1 || restoreAttempts != 1 {
			t.Fatalf("after wake #1 clearCalls=%d restoreAttempts=%d, want 1 and 1", drv.clearAnnotationCalls.Load(), restoreAttempts)
		}

		// Wake #2 retries ClearRestoreAnnotation before Restore; because it fails, orchestrator
		// MUST fail closed via abortWake and NEVER invoke Restore while stale annotation remains.
		expectAdminSleep(t, srv, "iso-wake-retry", "wake", http.StatusBadGateway)
		if drv.clearAnnotationCalls.Load() != 2 {
			t.Fatalf("after wake #2 clearCalls=%d, want 2", drv.clearAnnotationCalls.Load())
		}
		if restoreAttempts != 1 {
			t.Fatalf("Restore was called despite failed pre-wake ClearRestoreAnnotation: restoreAttempts=%d, want 1", restoreAttempts)
		}

		// Wake #3 clears the stale annotation, then invokes cold-boot Restore and succeeds.
		expectAdminSleep(t, srv, "iso-wake-retry", "wake", http.StatusOK)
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

	eachRelease("fresh SleepWakeOrchestrator after restart recovers and clears stale restore annotation before scaling up", func(t *testing.T, release *platformstate.GatewayRelease) {
		snapRef := "ps-iso-restart-14"
		store := sleepingSnapshotStore("iso-restart", 14, platformstate.WakeModeSnapshot, snapRef)
		store.precondition.Release = release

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

		// Leader #1 attempts snapshot wake, aborts, and fails ClearRestoreAnnotation before crashing.
		srv1 := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)
		expectAdminSleep(t, srv1, "iso-restart", "wake", http.StatusBadGateway)

		// Simulate process restart / leader failover: fresh SleepWakeOrchestrator over the SAME store.
		srv2 := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)

		// While clear still fails on leader #2, it must fail closed without calling Restore.
		expectAdminSleep(t, srv2, "iso-restart", "wake", http.StatusBadGateway)

		// Once clear succeeds on leader #2, it clears snapRef strictly BEFORE cold-boot Restore.
		failClear = false
		expectAdminSleep(t, srv2, "iso-restart", "wake", http.StatusOK)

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
		const gwID, snapID = "iso-abort-running", "ps-iso-abort-running-15"
		var scaleDownFails, postWakeFails atomic.Bool
		scaleDownFails.Store(true)
		postWakeFails.Store(true)
		cluster := &fakeSnapshotCluster{gatewayID: gwID}
		cluster.beforePatch = func(change string) int {
			if scaleDownFails.Load() && strings.HasPrefix(change, "scale:0") {
				return http.StatusInternalServerError
			}
			return 0
		}
		driver := cluster.driver(t)
		store := sleepingSnapshotStore(gwID, 15, platformstate.WakeModeSnapshot, snapID)
		store.precondition.Release = &platformstate.GatewayRelease{PayloadHash: "hash-1"}
		srv := newTestAdminSleepServer(store, driver, &fakeSupervisorClient{
			postWakeFn: func(ctx context.Context, origin string, target sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if postWakeFails.Load() {
					return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed after pod started")
				}
				return cluster.ready(ctx, origin, target, req)
			},
		}, nil, nil)

		// Wake #1 starts the pod, fails afterwards and cannot scale back down.
		expectAdminSleep(t, srv, gwID, "wake", http.StatusBadGateway)
		stuck := cluster.deployment()
		if stuck.replicas != 1 || stuck.restoresFrom != snapID {
			t.Fatalf("after wake #1: %+v, want one replica restored from %s", stuck, snapID)
		}

		// Wake #2 while scale-to-0 still fails MUST fail closed without clearing or cold-booting over the running pod.
		postWakeFails.Store(false)
		expectAdminSleep(t, srv, gwID, "wake", http.StatusBadGateway)
		if got := cluster.deployment(); !reflect.DeepEqual(got, stuck) {
			t.Fatalf("wake #2 mutated the Deployment while scale-down failed: %+v", got)
		}

		// Wake #3 on a fresh orchestrator scales 1 -> 0, clears the stale annotation, then cold-boots.
		scaleDownFails.Store(false)
		restarted := newTestAdminSleepServer(store, driver, &fakeSupervisorClient{postWakeFn: cluster.ready}, nil, nil)
		expectAdminSleep(t, restarted, gwID, "wake", http.StatusOK)
		got := cluster.deployment()
		if got.replicas != 1 || got.restoresFrom != nil {
			t.Fatalf("after wake #3: %+v, want one replica without a restore annotation", got)
		}
		recovery := strings.Join(got.accepted[len(stuck.accepted):], " ")
		at := 0
		for _, step := range []string{"scale:0", "clear:" + sleepdriver.GKEPodSnapshotAnnotation, "scale:1"} {
			next := strings.Index(recovery[at:], step)
			if next < 0 {
				t.Fatalf("recovery %q does not reach %q in order", recovery, step)
			}
			at += next + len(step)
		}
	})

	eachRelease("preserves older pending snapshot ID without overwriting and clears both pending and durable storedSnapRef", func(t *testing.T, release *platformstate.GatewayRelease) {
		snapA := "ps-iso-multi-A"
		snapB := "ps-iso-multi-B"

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
				store := sleepingSnapshotStore(tc.gatewayID, 20, platformstate.WakeModeSnapshot, snapB)
				store.precondition.Release = release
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
				srv := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)
				srv.deps.SleepOrchestrator.recordPendingAnnotationClear(tc.gatewayID, snapA)

				// Wake #1 fails/defers pre-wake clear(snapA): Restore MUST NOT run, WakeMode MUST remain snapshot,
				// and pendingAnnotationClear MUST keep snapA.
				expectAdminSleep(t, srv, tc.gatewayID, "wake", http.StatusBadGateway)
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
				expectAdminSleep(t, srv, tc.gatewayID, "wake", http.StatusOK)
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
		storeCold := sleepingSnapshotStore("iso-multi-cold", 21, platformstate.WakeModeColdBoot, snapB)
		storeCold.precondition.Release = release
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
		srvCold := newTestAdminSleepServer(storeCold, drvCold, &fakeSupervisorClient{}, nil, nil)
		srvCold.deps.SleepOrchestrator.recordPendingAnnotationClear("iso-multi-cold", snapA)
		expectAdminSleep(t, srvCold, "iso-multi-cold", "wake", http.StatusOK)
		if len(coldCleared) != 2 || coldCleared[0] != snapA || coldCleared[1] != snapB {
			t.Fatalf("coldCleared = %v, want [%s %s]", coldCleared, snapA, snapB)
		}
		if len(coldRestoreRefs) != 1 || coldRestoreRefs[0] != "" {
			t.Fatalf("coldRestoreRefs = %v, want single cold-boot restore", coldRestoreRefs)
		}
	})

	t.Run("stalled abort stop fallback after deferred clear does not scale down workload woken by a second orchestrator", func(t *testing.T) {
		const gwID, snapID = "iso-stale-stop-race", "ps-iso-stale-stop-19"
		var pauseNextScaleZero atomic.Bool
		staleStopPaused, releaseStaleStop := make(chan struct{}), make(chan struct{})
		cluster := &fakeSnapshotCluster{gatewayID: gwID}
		cluster.beforePatch = func(change string) int {
			if strings.HasPrefix(change, "scale:0") && pauseNextScaleZero.CompareAndSwap(true, false) {
				// Orchestrator #1's abort stop fallback read the Deployment while
				// ps-name=snapID and replicas=1, and now stalls right before its
				// scale-to-0 PATCH reaches Kubernetes while Orchestrator #2 takes over.
				close(staleStopPaused)
				<-releaseStaleStop
			}
			return 0
		}
		driver := cluster.driver(t)
		store := sleepingSnapshotStore(gwID, 19, platformstate.WakeModeSnapshot, snapID)
		store.precondition.Release = &platformstate.GatewayRelease{PayloadHash: "hash-1"}
		srv1 := newTestAdminSleepServer(store, driver, &fakeSupervisorClient{
			postWakeFn: func(context.Context, string, sleepdriver.GatewaySleepTarget, sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				pauseNextScaleZero.Store(true)
				return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed on leader #1")
			},
		}, nil, nil)
		srv2 := newTestAdminSleepServer(store, driver, &fakeSupervisorClient{postWakeFn: cluster.ready}, nil, nil)

		wake1Done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			wake1Done <- doAdminSleepReq(srv1, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		}()
		select {
		case <-staleStopPaused:
		case rec := <-wake1Done:
			t.Fatalf("orchestrator #1 finished with %d (%s) without trying to scale down: %+v", rec.Code, rec.Body.String(), cluster.deployment())
		}

		// Verify Orchestrator #1 has NOT yet called AbortWake (cleanup runs while the wake epoch is still held!).
		store.mu.Lock()
		aborts := store.abortWakeCalls
		// Simulate lease expiry / leader failover to Orchestrator #2 (row reclaimed back to sleeping cold_boot).
		store.sleepState.SleepState = platformstate.SleepStateSleeping
		store.sleepState.WakeMode = platformstate.WakeModeColdBoot
		store.sleepState.SleepEpoch = 20
		store.mu.Unlock()

		// Orchestrator #2 runs a complete cold-boot wake: scales 1->0, clears snapID, scales 0->1, commits awake.
		rec2 := doAdminSleepReq(srv2, http.MethodPost, "/api/admin/gateways/"+gwID+"/wake", `{}`, true)
		close(releaseStaleStop)
		rec1 := <-wake1Done
		if aborts != 0 {
			t.Fatalf("AbortWake was already called (%d times) before abort annotation cleanup finished", aborts)
		}
		if rec2.Code != http.StatusOK || rec1.Code != http.StatusBadGateway {
			t.Fatalf("orchestrator #2 got %d (%s), want 200; orchestrator #1 got %d (%s), want 502", rec2.Code, rec2.Body.String(), rec1.Code, rec1.Body.String())
		}
		got := cluster.deployment()
		if len(got.refused) != 1 || !strings.HasPrefix(got.refused[0], "scale:0") {
			t.Fatalf("refused patches %q, want only the stale scale to zero", got.refused)
		}
		if got.replicas != 1 || got.restoresFrom != nil {
			t.Fatalf("after both wakes: %+v, want the workload of orchestrator #2 running without a restore annotation", got)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.sleepState.SleepState != platformstate.SleepStateAwake {
			t.Fatalf("gateway sleep state = %q, want awake", store.sleepState.SleepState)
		}
	})

	for _, unowned := range []bool{false, true} {
		t.Run(fmt.Sprintf("CommitAwake persists awake then returns error leaves healthy workload running without scale-down, unowned pod %t", unowned), func(t *testing.T) {
			const gwID = "iso-commit-uncertain"
			cluster := &fakeSnapshotCluster{gatewayID: gwID, unowned: unowned}
			driver := cluster.driver(t)
			store := sleepingSnapshotStore(gwID, 22, platformstate.WakeModeSnapshot, "ps-iso-commit-uncertain-22")
			store.precondition.Release = &platformstate.GatewayRelease{PayloadHash: "hash-1"}
			srv := newTestAdminSleepServer(store, driver, &fakeSupervisorClient{postWakeFn: cluster.ready}, nil, nil)
			srv.deps.SleepOrchestrator.store = &commitAwakeErrAfterPersistStore{fakeSleepWakeStore: store, commitErr: context.DeadlineExceeded}

			expectAdminSleep(t, srv, gwID, "wake", http.StatusOK)
			if got := cluster.deployment(); got.replicas != 1 || strings.Contains(strings.Join(append(got.accepted, got.refused...), " "), "scale:0") {
				t.Fatalf("healthy woken Deployment was scaled down: %+v", got)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if store.abortWakeCalls != 0 || store.sleepState.SleepState != platformstate.SleepStateAwake {
				t.Fatalf("abortWakeCalls = %d, sleepState = %q, want 0 and awake once CommitAwake persisted", store.abortWakeCalls, store.sleepState.SleepState)
			}
		})
	}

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
		srv := newTestAdminSleepServer(store, drv, &fakeSupervisorClient{}, nil, nil)
		orch := srv.deps.SleepOrchestrator
		orch.markAnnotationCleared(gwID, "ps-old-28")
		orch.markAnnotationCleared(gwID, "ps-old-29")

		expectAdminSleep(t, srv, gwID, "sleep", http.StatusOK)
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
