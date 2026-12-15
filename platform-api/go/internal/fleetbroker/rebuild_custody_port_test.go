package fleetbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type heldCandidate struct {
	f     *anchorFixture
	b     *middleware.BoundTenant
	d     FleetDeps
	blobs *recordingMetadataBlobs
}

func heldCandidateFixture(t *testing.T) heldCandidate {
	f, b, d, _ := freshFixture(t, false)
	f.slugs = map[string]*platformstate.PlatformUserRecord{"alice": f.users["u1"]}
	blobs := &recordingMetadataBlobs{BlobStore: newMemBlobStore(), meta: &BlobMetadata{Size: "4", Generation: "10", MD5Hash: strings.Repeat("a", 22) + "=="}}
	d.Blobs = blobs
	return heldCandidate{f, &b, d, blobs}
}

func (h heldCandidate) materialize(t *testing.T, slug string, status int) {
	t.Helper()
	postFleet(t, h.d, *h.b, "/blob/materialization/read-url", `{"slug":"`+slug+`","workspace":true,"path":"assets/file.bin","size":4,"sha256":"`+strings.Repeat("a", 64)+`"}`, status)
}

func TestHeldRebuildCandidateReachesOnlyItsDispatchedRestore(t *testing.T) {
	h := heldCandidateFixture(t)
	h.materialize(t, "alice", 200)
	if len(h.blobs.signed) != 1 || h.blobs.signed[0].GCSPath != "customers/alice/.objects/"+strings.Repeat("a", 64) || h.blobs.signed[0].Generation != "10" {
		t.Fatalf("signed %+v", h.blobs.signed)
	}
	betty := "betty"
	h.f.slugs[betty] = &platformstate.PlatformUserRecord{UID: "u2", Slug: &betty}
	h.materialize(t, "betty", 403)
	postFleet(t, h.d, *h.b, "/blob/download-url", `{"slug":"alice","path":"assets/file.bin"}`, 403)
	postFleet(t, h.d, *h.b, "/npm-registry-credentials", `{"uid":"u1","slug":"alice"}`, 403)
	postFleet(t, h.d, *h.b, "/configured-builder-bootstrap", `{"revisionId":"gw2","slug":"alice"}`, 404)
	if len(h.blobs.signed) != 1 {
		t.Fatalf("signed outside the restore: %+v", h.blobs.signed)
	}
	user := asObject(postFleet(t, h.d, *h.b, "/user-snapshot", `{"uid":"u1"}`, 200)["user"])
	authority := asObject(user["restoreAuthority"])
	if user["gatewayId"] != "gw2" || user["runtimeMutationFenced"] != true || authority["phase"] != "dispatched" || authority["gatewayId"] != "gw2" || authority["freshRuntimeStores"] != true {
		t.Fatalf("snapshot %v", user)
	}
	if h.f.users["u1"].Gateway.GatewayID != "gw1" || h.f.patches != 0 {
		t.Fatalf("restore moved the owner mirror or wrote anchors")
	}
}

func TestHeldRebuildCandidateWithoutExactCustodyGetsNothing(t *testing.T) {
	edge := func(ref string) func(heldCandidate) {
		return func(h heldCandidate) {
			for _, c := range h.f.fleet["gw2"].VMImages["containers"].([]any) {
				if row := asObject(c); row["name"] == "gateway-edge" {
					row["imageReference"], row["digests"] = ref, []any{ref}
				}
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(heldCandidate)
	}{
		{"a stale instance", func(h heldCandidate) { h.b.PodUID, h.b.PodName = "43", "octogee-gateway-gw2-vm-43" }},
		{"generic preparation without a restore", func(h heldCandidate) {
			h.f.operation = nil
			h.f.users["u1"].Fences.RestoreFence, h.f.users["u1"].Fences.Migration = nil, nil
			delete(h.f.assignments, "gw2")
		}},
		{"a foreign restore fence", func(h heldCandidate) { h.f.users["u1"].Fences.RestoreFence["attemptId"] = "foreign" }},
		{"images observed before the instance started", func(h heldCandidate) { h.f.fleet["gw2"].VMImages["observedAt"] = 800000 }},
		{"a changed edge image", edge("test/edge@sha256:" + strings.Repeat("e", 64))},
		{"a changed release", func(h heldCandidate) { h.f.release["gw2"].Payload["openclawSourceSha"] = strings.Repeat("e", 40) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := heldCandidateFixture(t)
			tc.change(h)
			h.materialize(t, "alice", 403)
			postFleet(t, h.d, *h.b, "/reconcile-project-coach-membership", `{"gatewayId":"gw2","uid":"u1"}`, 403)
			postFleet(t, h.d, *h.b, "/user-snapshot", `{"uid":"u1"}`, 403)
			if len(h.blobs.metaRead)+len(h.blobs.signed) != 0 || h.f.patches != 0 {
				t.Fatalf("read %v signed %+v patches %d", h.blobs.metaRead, h.blobs.signed, h.f.patches)
			}
		})
	}
}

func TestSharedConfigCheckpointRecordsOnlyThePublishedWriterOfItsSingleUser(t *testing.T) {
	commit := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name     string
		change   func(*mockFleetStore, *middleware.BoundTenant)
		recorded bool
	}{
		{"the published unowned writer", func(*mockFleetStore, *middleware.BoundTenant) {}, true},
		{"a stale writer pod", func(_ *mockFleetStore, b *middleware.BoundTenant) { b.PodUID = "stale" }, false},
		{"a second assigned user", func(s *mockFleetStore, _ *middleware.BoundTenant) {
			s.assignments["gw1"] = append(s.assignments["gw1"], platformstate.GatewayAssignment{GatewayID: "gw1", UID: "u2", Slug: "betty", Epoch: 1, State: "serving"})
		}, false},
		{"another mounted customer", func(s *mockFleetStore, _ *middleware.BoundTenant) {
			s.fleet["gw1"].Heartbeat["mountedCustomers"] = []any{"former-owner"}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, b := snapshotFixture()
			store.roots["gw1"].EphemeralWriter = recoveryObject{"podUid": b.PodUID, "podName": b.PodName}
			store.fleet["gw1"].Heartbeat = recoveryObject{"mountedCustomers": []any{"alice"}}
			tc.change(store, &b)
			postFleet(t, FleetDeps{Store: store, Now: func() time.Time { return time.UnixMilli(1000000) }}, b, "/system-config-status",
				`{"revisionId":"gw1","status":{"state":"clean","acceptedCommit":"`+commit+`"}}`, 204)
			checkpoint := asObject(asObject(store.fleet["gw1"].Heartbeat["configStatus"])["acceptedCheckpoint"])
			if !tc.recorded {
				if checkpoint != nil {
					t.Fatalf("recorded %v", checkpoint)
				}
				return
			}
			if checkpoint["uid"] != "u1" || !sameInt(checkpoint["assignmentEpoch"], 2) || checkpoint["commit"] != commit || checkpoint["podUid"] != "p1" {
				t.Fatalf("checkpoint %v", checkpoint)
			}
		})
	}
}

func TestReservedSharedRebuildSnapshotBelongsOnlyToTheExactTargetPod(t *testing.T) {
	snapshot := func(t *testing.T, d FleetDeps, b middleware.BoundTenant, uid string, status int) recoveryObject {
		t.Helper()
		return asObject(postFleet(t, d, b, "/user-snapshot", `{"uid":"`+uid+`"}`, status)["user"])
	}
	t.Run("the target gets the fenced restore and the source keeps its own view", func(t *testing.T) {
		f, b, d, _ := freshFixture(t, true)
		user := snapshot(t, d, b, "u1", 200)
		authority := asObject(user["restoreAuthority"])
		if user["gatewayId"] != "gw2" || user["runtimeMutationFenced"] != true || authority["gatewayId"] != "gw2" || authority["operationId"] != "test" || authority["attemptId"] != "a" || !sameInt(authority["assignmentEpoch"], 3) {
			t.Fatalf("target snapshot %v", user)
		}
		source := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", PodName: "octogee-gateway-gw1-0", PodUID: "p1"}
		mirror := snapshot(t, d, source, "u1", 200)
		if mirror["gatewayId"] != "gw1" || mirror["runtimeMutationFenced"] != true || mirror["restoreAuthority"] != nil {
			t.Fatalf("source snapshot %v", mirror)
		}
		if f.users["u1"].Gateway.GatewayID != "gw1" {
			t.Fatal("snapshot moved the owner mirror")
		}
	})
	for _, tc := range []struct {
		name   string
		uid    string
		change func(*anchorFixture, *middleware.BoundTenant, *FleetDeps)
	}{
		{"a foreign user", "u2", func(f *anchorFixture, _ *middleware.BoundTenant, _ *FleetDeps) {
			betty := "betty"
			f.users["u2"] = &platformstate.PlatformUserRecord{UID: "u2", Slug: &betty, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}}
		}},
		{"a stale target pod", "u1", func(_ *anchorFixture, b *middleware.BoundTenant, _ *FleetDeps) { b.PodUID = "old-pod" }},
		{"a target assignment bound to another operation", "u1", func(f *anchorFixture, _ *middleware.BoundTenant, _ *FleetDeps) {
			other := "other-operation"
			f.assignments["gw2"][0].UpdatedByOperationID = &other
		}},
		{"custody superseded during the policy lookup", "u1", func(f *anchorFixture, _ *middleware.BoundTenant, d *FleetDeps) {
			d.ReadRuntimePolicies = func(_ context.Context, uids []string) (map[string]RuntimePolicy, error) {
				f.users["u1"].Fences.RestoreFence = nil
				policies := map[string]RuntimePolicy{}
				for _, uid := range uids {
					policies[uid] = DefaultRuntimePolicy()
				}
				return policies, nil
			}
		}},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			f, b, d, _ := freshFixture(t, true)
			tc.change(f, &b, &d)
			if user := postFleet(t, d, b, "/user-snapshot", `{"uid":"`+tc.uid+`"}`, 403)["user"]; user != nil {
				t.Fatalf("leaked %v", user)
			}
		})
	}
}
