package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const writerProviderID = "gce://writer-fixture/us-central1-a/node"

type writerFixture struct {
	t                         *testing.T
	observation               kube.WriterObservation
	bound, confirmed, stale   bool
	observed, lookups, writes int
	patch                     map[string]any
}

func (f *writerFixture) ObserveWriter(_ context.Context, gateway, name, uid string, since, through int64, needNode bool) (kube.WriterObservation, error) {
	f.observed++
	if gateway != "gw" || name != "pod" || uid != "pod-uid" || since != 1000 || through != 5000 || needNode == f.bound {
		f.t.Fatal("observation not scoped to writer")
	}
	return f.observation, nil
}
func (f *writerFixture) WriterNodeGone(_ context.Context, provider, id string, since, through int64) (bool, error) {
	f.lookups++
	if provider != writerProviderID || id != "123" || since != 1000 || through != 5000 {
		f.t.Fatal("wrong instance or time window")
	}
	return f.confirmed, nil
}
func (f *writerFixture) PatchRoot(_ context.Context, id string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	f.writes++
	if id != "gw" || len(patch) != 1 || fence == nil || fence.Revision != "r1" || !fence.HasAllocGeneration || fence.AllocationGeneration == nil || *fence.AllocationGeneration != 3 {
		f.t.Fatal("unfenced root write")
	}
	if f.stale {
		return errors.New("concurrent writer change")
	}
	f.patch = patch["ephemeralWriter"].(map[string]any)
	return nil
}

func TestObserveWriterCAS(t *testing.T) {
	for _, kind := range []string{"bind", "terminal", "confirmed", "stale", "unconfirmed", "unknown", "unbound", "wrong provider", "malformed ID", "bad binding", "existing node", "running", "already excluded", "missing identity", "missing owner", "missing lease", "other owner", "disk backed", "retiring", "stale time", "unversioned", "shared"} {
		t.Run(kind, func(t *testing.T) {
			w := map[string]any{"podName": "pod", "podUid": "pod-uid", "other": "preserve"}
			a := &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", Generation: 3, LeaseID: "lease", ClaimedByUID: "owner", EphemeralHomeGiB: new(4)}
			root := platformstate.GatewayRoot{GatewayID: "gw", Revision: "r1", CreatedAt: 1000, GatewayClass: "isolated", DesiredStatus: "running", OwnerUID: new("owner"), Allocation: a, EphemeralWriter: w}
			f := &writerFixture{t: t, observation: kube.WriterObservation{Missing: true}, confirmed: true}
			node := map[string]any{"providerId": writerProviderID, "instanceId": "123"}
			w["node"] = node
			var pods []kube.K8sObject
			wantReads, wantCheck, wantWrites := 1, 0, 0
			method := ""
			switch kind {
			case "bind", "existing node", "bad binding":
				f.observation = kube.WriterObservation{ProviderID: writerProviderID, InstanceID: "123"}
				if kind != "existing node" {
					delete(w, "node")
				}
				if kind == "bad binding" {
					f.observation.InstanceID = "node"
				}
				if kind == "bind" {
					wantWrites = 1
				}
			case "terminal":
				delete(w, "node")
				f.observation = kube.WriterObservation{Terminal: true}
				method = "terminal-pod"
				wantWrites = 1
			case "confirmed", "stale":
				wantCheck, wantWrites = 1, 1
				method = "compute-instance-gone"
				f.stale = kind == "stale"
			case "unconfirmed":
				f.confirmed = false
				wantCheck = 1
			case "unknown":
				f.observation = kube.WriterObservation{}
			case "unbound":
				delete(w, "node")
			case "wrong provider":
				node["providerId"] = "gce://elsewhere/us-central1-a/node"
			case "malformed ID":
				node["instanceId"] = "name"
			case "running":
				pods = []kube.K8sObject{{Metadata: kube.ObjectMeta{UID: "pod-uid", Name: "pod"}, Status: map[string]any{"phase": "Running"}}}
				wantReads = 0
			case "already excluded":
				w["exclusion"] = map[string]any{"at": 2000}
				wantReads = 0
			case "missing identity":
				delete(w, "podName")
				wantReads = 0
			case "missing owner":
				root.OwnerUID = nil
				wantReads = 0
			case "missing lease":
				a.LeaseID = ""
				wantReads = 0
			case "other owner":
				a.ClaimedByUID = "other"
				wantReads = 0
			case "disk backed":
				a.EphemeralHomeGiB = nil
				wantReads = 0
			case "retiring":
				root.DesiredStatus = "retired"
				wantReads = 0
			case "stale time":
				root.CreatedAt = 6000
				wantReads = 0
			case "unversioned":
				root.Revision = ""
				wantReads = 0
			case "shared":
				root.GatewayClass = "shared"
				wantReads = 0
			}
			f.bound = w["node"] != nil
			changed, err := observeWriter(t.Context(), root, pods, 5000, "writer-fixture", f, f, f)
			if changed != (wantWrites > 0 && !f.stale) || (err != nil) != f.stale || f.observed != wantReads || f.lookups != wantCheck || f.writes != wantWrites {
				t.Fatalf("changed=%v err=%v fixture=%+v", changed, err, f)
			}
			if !changed {
				return
			}
			if f.patch["podUid"] != "pod-uid" || f.patch["podName"] != "pod" || f.patch["other"] != "preserve" || w["exclusion"] != nil {
				t.Fatal("writer mutation")
			}
			if method == "" {
				if w["node"] != nil || !reflect.DeepEqual(f.patch["node"], node) || f.patch["exclusion"] != nil {
					t.Fatal(f.patch)
				}
			} else if !reflect.DeepEqual(f.patch["exclusion"], map[string]any{"at": int64(5000), "method": method}) || !reflect.DeepEqual(f.patch["node"], w["node"]) {
				t.Fatal(f.patch)
			}
		})
	}
}

func TestObserveAndReloadWriterContinuesOnNodeBindAndStopsOnExclusion(t *testing.T) {
	baseRoot := func() platformstate.GatewayRoot {
		return platformstate.GatewayRoot{
			GatewayID:       "gw",
			Revision:        "r1",
			CreatedAt:       1000,
			DesiredRelease:  1,
			GatewayClass:    "isolated",
			DesiredStatus:   "running",
			OwnerUID:        new("owner"),
			Allocation:      &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", Generation: 3, LeaseID: "lease", ClaimedByUID: "owner", EphemeralHomeGiB: new(4)},
			EphemeralWriter: map[string]any{"podName": "pod", "podUid": "pod-uid"},
		}
	}

	t.Run("reloads updated root and continues in same tick after binding node", func(t *testing.T) {
		root := baseRoot()
		f := &writerFixture{t: t, observation: kube.WriterObservation{ProviderID: writerProviderID, InstanceID: "123"}}
		reloaded := 0
		next, proceed, err := observeAndReloadWriter(t.Context(), root, nil, 5000, "writer-fixture", f, f, f, func(_ context.Context, id string) (*platformstate.GatewayRoot, error) {
			reloaded++
			if id != "gw" {
				t.Fatalf("unexpected id %s", id)
			}
			updated := root
			updated.Revision = "r2"
			updated.EphemeralWriter = f.patch
			return &updated, nil
		})
		if err != nil || !proceed || reloaded != 1 || next.Revision != "r2" || next.EphemeralWriter["node"] == nil {
			t.Fatalf("next=%+v proceed=%v err=%v reloaded=%d", next, proceed, err, reloaded)
		}
	})

	t.Run("stops same-tick reconciliation after recording exclusion", func(t *testing.T) {
		root := baseRoot()
		f := &writerFixture{t: t, observation: kube.WriterObservation{Terminal: true}}
		next, proceed, err := observeAndReloadWriter(t.Context(), root, nil, 5000, "writer-fixture", f, f, f, func(_ context.Context, _ string) (*platformstate.GatewayRoot, error) {
			updated := root
			updated.Revision = "r2"
			updated.EphemeralWriter = f.patch
			return &updated, nil
		})
		if err != nil || proceed || next.Revision != "r1" {
			t.Fatalf("next=%+v proceed=%v err=%v", next, proceed, err)
		}
	})

	t.Run("stops when reloaded root changed release or retired", func(t *testing.T) {
		root := baseRoot()
		f := &writerFixture{t: t, observation: kube.WriterObservation{ProviderID: writerProviderID, InstanceID: "123"}}
		_, proceed, err := observeAndReloadWriter(t.Context(), root, nil, 5000, "writer-fixture", f, f, f, func(_ context.Context, _ string) (*platformstate.GatewayRoot, error) {
			updated := root
			updated.Revision = "r2"
			updated.DesiredRelease = 2
			updated.EphemeralWriter = f.patch
			return &updated, nil
		})
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
	})

	t.Run("propagates reload error without continuing", func(t *testing.T) {
		root := baseRoot()
		f := &writerFixture{t: t, observation: kube.WriterObservation{ProviderID: writerProviderID, InstanceID: "123"}}
		boom := errors.New("db unavailable")
		_, proceed, err := observeAndReloadWriter(t.Context(), root, nil, 5000, "writer-fixture", f, f, f, func(_ context.Context, _ string) (*platformstate.GatewayRoot, error) {
			return nil, boom
		})
		if !errors.Is(err, boom) || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
	})
}

func TestObserveWriterSuppressedWhileSleeping(t *testing.T) {
	for _, state := range []string{
		platformstate.SleepStateSleeping,
		platformstate.SleepStateWaking,
		platformstate.SleepStateSleepingPrep,
	} {
		t.Run("suppresses terminal-pod during "+state, func(t *testing.T) {
			root := platformstate.GatewayRoot{
				GatewayID:       "gw",
				Revision:        "r1",
				CreatedAt:       1000,
				GatewayClass:    "isolated",
				DesiredStatus:   "running",
				OwnerUID:        new("owner"),
				Allocation:      &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", Generation: 3, LeaseID: "lease", ClaimedByUID: "owner", EphemeralHomeGiB: new(4)},
				EphemeralWriter: map[string]any{"podName": "pod", "podUid": "pod-uid"},
			}
			f := &writerFixture{t: t, observation: kube.WriterObservation{Terminal: true}}
			changed, err := observeWriter(t.Context(), root, nil, 5000, "writer-fixture", f, f, f, state)
			if err != nil || changed || f.observed != 0 || f.writes != 0 {
				t.Fatalf("state=%s: changed=%v err=%v observed=%d writes=%d, want zero observations/writes",
					state, changed, err, f.observed, f.writes)
			}
		})
	}

	t.Run("still records terminal-pod when awake", func(t *testing.T) {
		root := platformstate.GatewayRoot{
			GatewayID:       "gw",
			Revision:        "r1",
			CreatedAt:       1000,
			GatewayClass:    "isolated",
			DesiredStatus:   "running",
			OwnerUID:        new("owner"),
			Allocation:      &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", Generation: 3, LeaseID: "lease", ClaimedByUID: "owner", EphemeralHomeGiB: new(4)},
			EphemeralWriter: map[string]any{"podName": "pod", "podUid": "pod-uid"},
		}
		f := &writerFixture{t: t, observation: kube.WriterObservation{Terminal: true}}
		changed, err := observeWriter(t.Context(), root, nil, 5000, "writer-fixture", f, f, f, platformstate.SleepStateAwake)
		if err != nil || !changed || f.writes != 1 {
			t.Fatalf("awake: changed=%v err=%v writes=%d, want terminal-pod exclusion recorded", changed, err, f.writes)
		}
	})
}
