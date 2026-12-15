package adminapi

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// Bind the proposed repair to the audit target before creating a child. The
// release creator is only a lookup key. Validate the entire receipt below.
func retrySourceRepair(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord) (string, error) {
	root, err := tx.Gateways.GetRoot(ctx, asString(op.Input["fromGatewayId"]))
	if err != nil || root == nil || root.LiveRelease == nil || int64(*root.LiveRelease) == rollbackNumber(rebuildMap(op.Input["sourceRelease"])["release"]) {
		return "", err
	}
	rel, err := tx.Gateways.GetRelease(ctx, root.GatewayID, *root.LiveRelease)
	if err != nil || rel == nil {
		return "", err
	}
	return rel.CreatedBy, nil
}

// Only the original rollback before any transfer can transition to a live
// handoff. Require one recover-source release directly from that writer to
// the original paired target's exact payload. ReadSharedWriter still checks
// both original pod identities and fresh observations against these pins.
func repairedSharedPin(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, a platformstate.GatewayAssignment, id string, now int64) (map[string]any, error) {
	conflict := rebuildConflict("Shared retry lacks a completed same-pod repair to the original target")
	i := op.Input
	old, target := rebuildMap(i["sourceRelease"]), rebuildMap(i["targetRelease"])
	from, to := a.GatewayID, asString(i["toGatewayId"])
	if i["sharedRebuildRetryOf"] != nil || i["sharedSourceRepairId"] != nil || op.SchedulerHandoffReleasedAt != nil || len(op.Steps) != 2 ||
		!reflect.DeepEqual(op.Steps, rebuildMap(op.AttemptHistory[len(op.AttemptHistory)-1])["steps"]) || rollbackNumber(old["release"]) <= 0 || asString(old["payloadHash"]) == asString(target["payloadHash"]) {
		return nil, conflict
	}
	for _, migration := range []string{"mig-" + op.ID, "mig-" + SharedRetryID(op.ID)} {
		for _, mode := range []string{"keys", "pre", "final"} {
			task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(migration, mode))
			if err != nil {
				return nil, err
			}
			if task != nil {
				return nil, conflict
			}
		}
	}
	if t, err := tx.ScheduleTransfers.Get(ctx, a.UID, "mig-"+SharedRetryID(op.ID)); err != nil {
		return nil, err
	} else if t != nil {
		return nil, conflict
	}
	root, err := tx.Gateways.GetRoot(ctx, from)
	if err != nil {
		return nil, err
	}
	if root == nil || root.LiveRelease == nil || *root.LiveRelease != root.LatestRelease || root.LatestRelease != root.DesiredRelease || root.DesiredStatus != "draining" {
		return nil, conflict
	}
	paired, err := sourcerecovery.PairedTarget(ctx, tx, root)
	if err != nil || paired != to {
		return nil, conflict
	}
	rel, err := tx.Gateways.GetRelease(ctx, from, root.LatestRelease)
	if err != nil {
		return nil, err
	}
	if rel == nil || rel.CreatedBy != id || rel.SourceRelease == nil || int64(*rel.SourceRelease) != rollbackNumber(old["release"]) ||
		rel.PayloadHash != target["payloadHash"] || asString(rel.Payload["openclawSourceSha"]) != asString(target["openclawSourceSha"]) {
		return nil, conflict
	}
	original, err := tx.Gateways.GetRelease(ctx, from, *rel.SourceRelease)
	if err != nil {
		return nil, err
	}
	if original == nil || original.PayloadHash != old["payloadHash"] || original.PayloadHash != helm.CanonicalFingerprint(original.Payload) || asString(original.Payload["openclawSourceSha"]) != asString(old["openclawSourceSha"]) {
		return nil, conflict
	}
	if err := CheckSourcePair(ctx, tx, root, rel.Payload, now); err != nil {
		return nil, conflict
	}
	repair, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	if repair == nil || !completedRepairStep(*repair, from, "restart-gateway", *op.CompletedAt, now) || !MatchesRepairReceipt(*repair, *rel, a, asString(i["sourcePodUid"])) {
		return nil, conflict
	}
	roll, err := tx.Journal.GetOperation(ctx, asString(rebuildMap(repair.SourceRuntimeRecovery["release"])["operationId"]))
	if err != nil {
		return nil, err
	}
	if roll == nil || !completedRepairStep(*roll, from, "rollout", rel.CreatedAt, now) || ptrStringValue(roll.CreatedBy) != id || ptrStringValue(roll.Origin) != "operator" ||
		roll.CreatedAt != rel.CreatedAt || rollbackNumber(roll.Input["targetRelease"]) != int64(rel.Release) || roll.Input["imageTag"] != rel.Payload["imageTag"] ||
		roll.Output["gatewayId"] != from || rollbackNumber(roll.Output["release"]) != int64(rel.Release) || roll.Output["imageTag"] != rel.Payload["imageTag"] ||
		retryStep(roll.Steps, "release-roll", "done") != *roll.CompletedAt {
		return nil, conflict
	}
	pin := maps.Clone(target)
	pin["release"] = rel.Release
	return pin, nil
}

func completedRepairStep(op platformstate.OperationRecord, gw, kind string, earliest, now int64) bool {
	return op.Kind == kind && op.Status == "succeeded" && op.Error == nil && op.SupersededBy == nil && op.SourceRecoverySupersededBy == nil &&
		op.CancellationRequestedAt == nil && op.RolledBack == nil && ptrStringValue(op.GatewayID) == gw && op.Input["gatewayId"] == gw &&
		op.StartedAt != nil && op.CompletedAt != nil && earliest <= op.CreatedAt && op.CreatedAt <= *op.StartedAt && *op.StartedAt <= *op.CompletedAt && *op.CompletedAt <= now
}

// MatchesRepairReceipt binds a repaired pod to its original owner snapshot,
// doctor, installed digest and release.
func MatchesRepairReceipt(op platformstate.OperationRecord, rel platformstate.GatewayRelease, a platformstate.GatewayAssignment, pod string) bool {
	if op.StartedAt == nil || op.CompletedAt == nil || rel.SourceRelease == nil || op.ID == "" || rel.CreatedBy != op.ID || pod == "" {
		return false
	}
	input, r := rebuildMap(op.Input["sourceRecovery"]), op.SourceRuntimeRecovery
	root, installed := rebuildMap(input["root"]), rebuildMap(r["installedImage"])
	health, doctor, release := rebuildMap(r["managementHealth"]), rebuildMap(r["doctor"]), rebuildMap(r["release"])
	images, err := RecoveryImages(rel.Payload)
	if err != nil || input["schedulerStateRecovery"] != true || input["pairedRelease"] != nil || !sourceSHAPattern.MatchString(asString(input["sourceSha"])) ||
		!reflect.DeepEqual(input["payload"], rel.Payload) || !reflect.DeepEqual(input["images"], images) || !reflect.DeepEqual(r["images"], images) ||
		root["gatewayId"] != a.GatewayID || root["desiredStatus"] != "draining" || rollbackNumber(root["liveRelease"]) != int64(*rel.SourceRelease) ||
		rollbackNumber(root["desiredRelease"]) != int64(*rel.SourceRelease) || rollbackNumber(root["latestRelease"]) != int64(rel.Release-1) ||
		r["gatewayId"] != a.GatewayID || r["sourceSha"] != input["sourceSha"] || r["podUid"] != pod || installed["podUid"] != pod ||
		surge.ImmutableImage(asString(installed["gatewayImageId"])) != surge.ImmutableImage(asString(images["gateway"])) ||
		health["attemptId"] != op.ID || health["health"] != true || rollbackNumber(health["version"]) != 1 || asString(health["bootId"]) == "" ||
		doctor["requestId"] != op.ID || doctor["error"] != nil || asString(doctor["releaseKey"]) == "" ||
		rollbackNumber(release["release"]) != int64(rel.Release) || asString(release["operationId"]) == "" ||
		op.Output["gatewayId"] != a.GatewayID || !reflect.DeepEqual(op.Output["release"], release) || rollbackNumber(r["completedAt"]) != rel.CreatedAt {
		return false
	}
	times := []int64{*op.StartedAt, rollbackNumber(installed["verifiedAt"]), rollbackNumber(doctor["startedAt"]), rollbackNumber(doctor["completedAt"]), rel.CreatedAt, *op.CompletedAt}
	if !slices.IsSorted(times) {
		return false
	}
	owners, _ := input["assignments"].([]any)
	verified, _ := doctor["verifiedAgentIds"].([]any)
	stores, _ := input["postgresAgentStores"].([]any)
	if len(stores) != len(verified) {
		return false
	}
	for i, raw := range stores {
		if id := asString(rebuildMap(raw)["agentId"]); id == "" || verified[i] != id {
			return false
		}
	}
	found := false
	for _, raw := range owners {
		owner := rebuildMap(raw)
		if owner["uid"] != a.UID && owner["slug"] != a.Slug {
			continue
		}
		coach := "octogee-" + a.Slug + "-coach"
		if found || owner["uid"] != a.UID || owner["slug"] != a.Slug || owner["agentId"] != coach || !slices.Contains(verified, any(coach)) ||
			rollbackNumber(owner["assignmentEpoch"]) != int64(a.Epoch) || !sourcerecovery.Same(owner["assignment"], assignmentSnapshot(a)) {
			return false
		}
		found = true
	}
	return found
}

// sourceRecovery snapshots deliberately omit the PostgreSQL row revision.
func assignmentSnapshot(a platformstate.GatewayAssignment) map[string]any {
	var out map[string]any
	raw, err := json.Marshal(a)
	if err != nil || json.Unmarshal(raw, &out) != nil {
		return nil
	}
	delete(out, "revision")
	return out
}
