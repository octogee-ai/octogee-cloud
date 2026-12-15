package fleetbroker

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestDisklessSnapshot(t *testing.T) {
	f, b, d, _ := freshFixture(t, true)
	src, u, op := f.roots["gw1"], f.users["u1"], f.operation
	const id = "builder-return-gw1-g1"
	cutover := int64(900000)
	owner, slug, rev, size := "u1", "alice", 1, 10
	src.GatewayClass, src.OwnerUID, src.BuilderSlug, src.LiveRelease, src.UpdatedBy, src.DesiredStatus = "isolated", &owner, &slug, &rev, id, "paused"
	src.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", Generation: 1, LeaseID: "lease", ClaimedByUID: owner, EphemeralHomeGiB: &size}
	src.EphemeralWriter = recoveryObject{"podUid": "old", "podName": "writer", "exclusion": recoveryObject{"at": 800000, "method": "terminal-pod"}}
	f.release["gw1"].Payload = maps.Clone(f.release["gw2"].Payload)
	op.ID, op.CutoverCommittedAt = id, &cutover
	op.SchedulerHandoff["migrationId"], op.SchedulerHandoff["stageAfterCutover"] = "mig-"+id, true
	op.Input = recoveryObject{"uid": owner, "userSlug": slug, "fromGatewayId": "gw1", "toGatewayId": "gw2", "durableRecovery": true, "source": "builder-activation-lease"}
	pin := op.RestoreAttempt["targetRelease"]
	commits := recoveryObject{"workspace": strings.Repeat("a", 40)}
	op.RestoreAttempt = recoveryObject{"uid": owner, "slug": slug, "operationId": id, "gatewayId": "gw2", "fromGatewayId": "gw1", "claimStartedAt": 800000, "dispatchClaimStartedAt": 800000, "phase": "dispatched", "dispatchedAt": cutover, "assignmentEpoch": 3, "attemptId": id + "-800000", "targetRelease": pin, "workspaceCommits": commits}
	op.Output = recoveryObject{"targetRelease": pin, "disklessReturnVersion": "1", "phase": "dispatched", "targetPodUid": b.PodUID, "targetPodName": b.PodName, "writer": maps.Clone(src.EphemeralWriter)}
	u.Gateway.GatewayID = "gw2"
	u.Fences.Migration = nil
	u.Fences.RestoreFence = maps.Clone(op.RestoreAttempt)
	u.ActivationLease = recoveryObject{"status": "returning", "targetGatewayId": "gw1", "leaseId": "lease", "generation": 1}
	delete(f.assignments, "gw1")
	f.assignments["gw2"][0].State = "serving"
	const body = `{"uid":"u1"}`
	get := func(code int) recoveryObject {
		return asObject(postFleet(t, d, b, "/user-snapshot", body, code)["user"])
	}
	snap := get(200)
	if !sameRecoveryValue(snap["restoreWorkspaceCommits"], commits) || asObject(snap["restoreAuthority"])["operationId"] != id || snap["runtimeMutationFenced"] != true {
		t.Fatal("missing scope")
	}
	if _, err := RestoreAuthority(context.Background(), f, b, owner, slug, 1000000); err == nil {
		t.Fatal("unexpected fresh-store grant")
	}
	for _, tc := range []struct {
		m recoveryObject
		k string
		v any
	}{
		{op.Output, "targetPodUid", "wrong"},
		{op.Output, "phase", "restored"},
		{u.Fences.RestoreFence, "assignmentEpoch", 4},
		{u.Fences.RestoreFence, "workspaceCommits", recoveryObject{"workspace": strings.Repeat("b", 40)}},
		{u.ActivationLease, "generation", 2},
		{f.release["gw1"].Payload, "imageTag", "different"},
		{src.EphemeralWriter, "exclusion", nil},
	} {
		before := tc.m[tc.k]
		tc.m[tc.k] = tc.v
		get(403)
		tc.m[tc.k] = before
	}
	get(200)
}
