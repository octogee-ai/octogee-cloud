package controller

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func seedPrewarmRebuildRetry(t *testing.T, db *platformstate.Store, prior platformstate.OperationRecord, sample map[string]any, now int64) func() {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type rec = map[string]any
	const old, slug = "shared-before", "alice"
	id, uid := value(prior.GatewayID), value(prior.InputUID)
	to := textField(prior.Output, "sourceGatewayId")
	epoch := number(prior.Output["sourceAssignmentEpoch"])
	prior.Output["sourceGatewayId"], prior.Output["sourceAssignmentEpoch"] = old, epoch-1
	check(db.Journal.PatchOperation(ctx, prior.ID, rec{"output": prior.Output}, nil))
	oldRow := platformstate.GatewayAssignment{GatewayID: old, UID: uid, Slug: slug, Epoch: int(epoch - 1)}
	moveID := adminapi.SharedDrainMove(oldRow, to, 0).ID
	ack := rec{"phase": "acknowledged", "operationId": moveID, "uid": uid, "slug": slug, "freshRuntimeStores": true,
		"fromGatewayId": old, "gatewayId": to, "assignmentEpoch": epoch, "claimStartedAt": now + 1}
	check(db.Journal.CreateOperation(ctx, rec{"id": moveID, "kind": "migrate-user", "createdBy": "fixture", "origin": "automatic",
		"createdAt": now + 1, "startedAt": now + 1, "cutoverCommittedAt": now + 2, "completedAt": now + 3, "status": "succeeded",
		"inputUid": uid, "gatewayId": to, "schedulerHandoffReleased": true, "steps": []any{},
		"input": rec{"source": "continuous-placement-policy", "durableRebuild": true, "uid": uid, "userSlug": slug,
			"fromGatewayId": old, "toGatewayId": to, "expectedSourceEpoch": epoch - 1},
		"output": rec{"sharedRebuildVersion": "1", "phase": "complete"}, "restoreAttempt": ack}))
	stale := maps.Clone(sample)
	stale["ready"], stale["bundleVersion"], stale["observedAt"] = false, "unavailable", now-50
	container := func(name, repo string) rec {
		ref := "registry/" + repo + "@sha256:" + strings.Repeat("1", 64)
		return rec{"name": name, "running": true, "imageReference": ref, "digests": []any{ref}}
	}
	images := rec{"instanceId": "123", "observedAt": now - 50, "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}
	check(db.FleetRegistry.Patch(ctx, id, rec{"vmBootRecovery": stale, "vmImages": images, "vmHome": rec{"lastCheckpoint": rec{"instanceId": "123", "completedAt": 100}}}, nil))
	return func() {
		check(db.Gateways.PatchAssignment(ctx, to, uid, rec{"updatedByOperationId": moveID, "updatedAt": now + 2}, nil))
	}
}

func testUnavailableRetryReport(t *testing.T, db *platformstate.Store, op platformstate.OperationRecord, rt *platformstate.FleetRegistryRecord, now int64) {
	t.Helper()
	ctx := t.Context()
	sample := maps.Clone(rt.VMBootRecovery)
	sample["ready"], sample["bundleVersion"], sample["observedAt"] = false, "unavailable", now
	if err := db.FleetRegistry.Patch(ctx, rt.GatewayID, map[string]any{"vmBootRecovery": sample}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := number(rt.VM["startedAt"]) + guestResumeReportBound.Milliseconds()
	if _, err := readParkedGuest(ctx, db, op, deadline-1); err != nil {
		t.Fatal("negative boot sample should still wait", err)
	}
	if _, err := readParkedGuest(ctx, db, op, deadline); !errors.Is(err, errGuestReportOverdue) {
		t.Fatal("negative boot sample lost rollback deadline", err)
	}
}
