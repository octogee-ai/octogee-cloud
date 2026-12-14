package fleetbroker

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type vmRuntimeFixture struct {
	store *mockFleetStore
	root  *platformstate.GatewayRoot
	rt    *platformstate.FleetRegistryRecord
	bound middleware.BoundTenant
}

func newVMRuntimeFixture() *vmRuntimeFixture {
	owner, slug, runtime, live := "uid-bob", "bob", "gce-vm", 1
	root := &platformstate.GatewayRoot{GatewayID: "b-x", GatewayClass: "isolated", DesiredStatus: "running", LatestRelease: 1, DesiredRelease: 1, LiveRelease: &live, OwnerUID: &owner, BuilderSlug: &slug}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "b-x", Lifecycle: "running", Runtime: &runtime, VM: map[string]any{"instanceId": "4242"}, VMHome: map[string]any{}}
	return &vmRuntimeFixture{
		store: &mockFleetStore{
			bundle: map[string]any{"version": "v1", "gatewayId": "b-x", "desktop": "omarchy", "containers": []any{}},
			users:  map[string]*platformstate.PlatformUserRecord{owner: {UID: owner, Slug: &slug, Revision: "1"}},
			roots:  map[string]*platformstate.GatewayRoot{"b-x": root},
			fleet:  map[string]*platformstate.FleetRegistryRecord{"b-x": rt},
		},
		root:  root,
		rt:    rt,
		bound: middleware.BoundTenant{Kind: "gateway", GatewayID: "b-x", OwnerUID: owner, PodName: "octogee-gateway-b-x-vm-4242", PodUID: "4242"},
	}
}

func (f *vmRuntimeFixture) post(t *testing.T, body string, status int) map[string]any {
	t.Helper()
	return postFleet(t, FleetDeps{Store: f.store, Now: func() time.Time { return time.UnixMilli(5000) }}, f.bound, "/vm-runtime", body, status)
}

func TestVMRuntimeServesOnlyTheBoundComputeInstance(t *testing.T) {
	report := `{"disk":{"sizeBytes":42949672960,"freeBytes":3221225472},"preempted":true}`
	for _, tc := range []struct {
		name   string
		change func(*vmRuntimeFixture)
		status int
	}{
		{"no gateway binding", func(f *vmRuntimeFixture) { f.bound = middleware.BoundTenant{} }, 403},
		{"platform binding", func(f *vmRuntimeFixture) { f.bound = middleware.BoundTenant{Kind: "platform", Actor: "cron"} }, 403},
		{"gateway binding without an instance", func(f *vmRuntimeFixture) { f.bound.PodUID, f.bound.PodName = "", "" }, 403},
		{"a pod that is not the gateway's computer", func(f *vmRuntimeFixture) { f.bound.PodName = "octogee-gateway-b-x-5bc5949d46-p946t" }, 403},
		{"another instance of the gateway", func(f *vmRuntimeFixture) {
			f.bound.PodUID, f.bound.PodName = "9999", "octogee-gateway-b-x-vm-9999"
		}, 403},
		{"a bundle rendered for another gateway", func(f *vmRuntimeFixture) { f.store.bundle["gatewayId"] = "b-y" }, 403},
		{"nothing rendered", func(f *vmRuntimeFixture) { f.store.bundle = nil }, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVMRuntimeFixture()
			tc.change(f)
			f.post(t, report, tc.status)
			if f.rt.VMDisk != nil || f.rt.VMPreemption != nil {
				t.Fatalf("recorded disk %v preemption %v", f.rt.VMDisk, f.rt.VMPreemption)
			}
		})
	}
}

func TestVMRuntimeCarriesTheRecoveryObligationAndHoldsACandidateColdBoot(t *testing.T) {
	saved := map[string]any{"name": "20260905T101500Z.tar.gz", "size": float64(2048), "sha256": strings.Repeat("a", 64), "instanceId": "previous", "generation": "9007199254740995", "completedAt": float64(1000)}
	t.Run("the recovery obligation reaches the agent", func(t *testing.T) {
		f := newVMRuntimeFixture()
		f.rt.VMHome["restoreCheckpoint"] = saved
		got := f.post(t, `{}`, 200)
		if !reflect.DeepEqual(asObject(got["bundle"])["homeRestoreCheckpoint"], saved) {
			t.Fatalf("bundle %v", got["bundle"])
		}
	})
	t.Run("a corrupt recovery obligation is refused", func(t *testing.T) {
		f := newVMRuntimeFixture()
		corrupt := map[string]any{}
		for k, v := range saved {
			corrupt[k] = v
		}
		corrupt["generation"] = 123
		f.rt.VMHome["restoreCheckpoint"] = corrupt
		f.post(t, `{}`, 409)
	})
	candidate := func(f *vmRuntimeFixture) {
		f.rt.VMHome = map[string]any{"checkpointRequestedAt": 5000, "durableRebuildCandidate": rebuildCandidate("preparing", nil)}
	}
	t.Run("the held instance boots without any ordinary checkpoint request", func(t *testing.T) {
		f := newVMRuntimeFixture()
		candidate(f)
		got := f.post(t, `{}`, 200)
		if !reflect.DeepEqual(got["homeCheckpoint"], map[string]any{"requestedAt": nil, "completedAt": nil, "deferScheduled": true}) {
			t.Fatalf("signal %v", got["homeCheckpoint"])
		}
	})
	t.Run("another instance is refused the held boot", func(t *testing.T) {
		f := newVMRuntimeFixture()
		candidate(f)
		f.rt.VM["instanceId"] = "9332"
		f.bound.PodUID, f.bound.PodName = "9332", "octogee-gateway-b-x-vm-9332"
		f.post(t, `{}`, 403)
	})
	t.Run("a held boot with a restore checkpoint is a conflict", func(t *testing.T) {
		f := newVMRuntimeFixture()
		candidate(f)
		f.rt.VMHome["restoreCheckpoint"] = saved
		f.post(t, `{}`, 409)
	})
}

func TestVMRuntimeDefersScheduledCheckpointsUntilTheOwnerActivationCommits(t *testing.T) {
	lease := func(edit map[string]any) platformstate.UserActivationLease {
		l := platformstate.UserActivationLease{"leaseId": "bob-2", "generation": 2, "status": "activating", "targetGatewayId": "b-x", "sourceGatewayId": "shared-1",
			"builderSlug": "bob", "sourceAssignmentEpoch": 4, "activationOperationId": "builder-activate-b-x-g2"}
		for k, v := range edit {
			if v == nil {
				delete(l, k)
			} else {
				l[k] = v
			}
		}
		return l
	}
	source := platformstate.GatewayAssignment{GatewayID: "shared-1", UID: "uid-bob", Slug: "bob", State: "serving", Epoch: 4}
	for _, tc := range []struct {
		name     string
		lease    platformstate.UserActivationLease
		gateway  string
		source   *platformstate.GatewayAssignment
		noAlloc  bool
		deferred bool
	}{
		{"the exact activation", lease(nil), "shared-1", nil, false, true},
		{"an activation without a recorded slug and no source assignment", lease(map[string]any{"builderSlug": nil}), "shared-1", nil, false, false},
		{"an activation without a recorded slug and the serving source assignment", lease(map[string]any{"builderSlug": nil}), "shared-1", &source, false, true},
		{"a source assignment from another epoch", lease(map[string]any{"builderSlug": nil}), "shared-1", &platformstate.GatewayAssignment{GatewayID: "shared-1", UID: "uid-bob", Slug: "bob", State: "serving", Epoch: 5}, false, false},
		{"a quiescing source assignment", lease(map[string]any{"builderSlug": nil}), "shared-1", &platformstate.GatewayAssignment{GatewayID: "shared-1", UID: "uid-bob", Slug: "bob", State: "quiescing", Epoch: 4}, false, false},
		{"a provisioning lease before its operation", lease(map[string]any{"status": "provisioning", "activationOperationId": nil}), "shared-1", nil, false, true},
		{"an owner already placed on the computer", lease(nil), "b-x", nil, false, false},
		{"a parked lease", lease(map[string]any{"status": "parked"}), "shared-1", nil, false, false},
		{"another lease generation", lease(map[string]any{"generation": 1}), "shared-1", nil, false, false},
		{"another activation operation", lease(map[string]any{"activationOperationId": "wrong"}), "shared-1", nil, false, false},
		{"another user's slug", lease(map[string]any{"builderSlug": "other"}), "shared-1", nil, false, false},
		{"a computer without an allocation", lease(nil), "shared-1", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVMRuntimeFixture()
			if !tc.noAlloc {
				f.root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", SchemaVersion: 1, LeaseID: "bob-2", Generation: 2, ClaimedByUID: "uid-bob"}
			}
			u := f.store.users["uid-bob"]
			u.ActivationLease, u.Gateway = tc.lease, &platformstate.IsolatedGatewayMirror{GatewayID: tc.gateway}
			if tc.source != nil {
				f.store.assignments = map[string][]platformstate.GatewayAssignment{"shared-1": {*tc.source}}
			}
			signal := asObject(f.post(t, `{"checkScheduledHomeCheckpoint":true}`, 200)["homeCheckpoint"])
			if (signal["deferScheduled"] == true) != tc.deferred {
				t.Fatalf("signal %v, want deferred=%v", signal, tc.deferred)
			}
			if periodic := asObject(f.post(t, `{}`, 200)["homeCheckpoint"]); periodic["deferScheduled"] != nil {
				t.Fatalf("heartbeat without a scheduled check deferred: %v", periodic)
			}
		})
	}
	t.Run("a computer still provisioning defers without reading the owner", func(t *testing.T) {
		f := newVMRuntimeFixture()
		f.rt.Lifecycle = "provisioning"
		delete(f.store.users, "uid-bob")
		if signal := asObject(f.post(t, `{"checkScheduledHomeCheckpoint":true}`, 200)["homeCheckpoint"]); signal["deferScheduled"] != true {
			t.Fatalf("signal %v", signal)
		}
	})
	t.Run("an outstanding checkpoint request is never deferred", func(t *testing.T) {
		f := newVMRuntimeFixture()
		f.root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", SchemaVersion: 1, LeaseID: "bob-2", Generation: 2, ClaimedByUID: "uid-bob"}
		u := f.store.users["uid-bob"]
		u.ActivationLease, u.Gateway = lease(nil), &platformstate.IsolatedGatewayMirror{GatewayID: "shared-1"}
		f.rt.VMHome["checkpointRequestedAt"] = 50
		signal := asObject(f.post(t, `{"checkScheduledHomeCheckpoint":true}`, 200)["homeCheckpoint"])
		if !reflect.DeepEqual(signal, map[string]any{"requestedAt": float64(50), "completedAt": nil}) {
			t.Fatalf("signal %v", signal)
		}
	})
}

func TestVMRuntimeCheckpointCursorBelongsToTheBoundInstance(t *testing.T) {
	f := newVMRuntimeFixture()
	call := func(cursor string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/vm-runtime", strings.NewReader(`{}`))
		if cursor != "" {
			req.Header.Set(checkpointCursorHeader, cursor)
		}
		res := httptest.NewRecorder()
		NewHandler(FleetDeps{Store: f.store}).ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(req.Context(), f.bound)))
		return res
	}
	if res := call(""); res.Code != 200 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(res.Header().Get(checkpointCursorHeader)) {
		t.Fatalf("cursor %d %q", res.Code, res.Header().Get(checkpointCursorHeader))
	}
	if res := call("malformed"); res.Code != 400 {
		t.Fatalf("malformed cursor = %d", res.Code)
	}
	f.bound.PodUID, f.bound.PodName = "", ""
	if res := call(strings.Repeat("a", 64)); res.Code != 403 {
		t.Fatalf("cursor wait without an instance = %d", res.Code)
	}
}
