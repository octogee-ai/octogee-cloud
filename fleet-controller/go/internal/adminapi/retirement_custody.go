package adminapi

import (
	"context"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func retainedHomeMatches(u platformstate.PlatformUserRecord, retirement map[string]any) bool {
	home, archive, lease := u.Home.HomeDisk, u.Home.HomeArchive, u.ActivationLease
	if home["id"] == retirement["homeDiskId"] && home["source"] == retirement["homeDiskSource"] {
		return true
	}
	if archive["phase"] != "restored" || lease["status"] != "parked" || archive["gatewayId"] != retirement["sourceGatewayId"] || !reflect.DeepEqual(archive["nativeSchedulerRetirement"], retirement) {
		return false
	}
	for _, key := range []string{"leaseId", "targetGatewayId"} {
		if value := asString(lease[key]); value == "" || archive[key] != value {
			return false
		}
	}
	generation, ok := parseJSONNumberInt64(lease["generation"])
	restoredGeneration, valid := parseJSONNumberInt64(archive["generation"])
	if !ok || !valid || generation != restoredGeneration {
		return false
	}
	snapshot, _ := archive["snapshot"].(map[string]any)
	restored, _ := archive["restoredDisk"].(map[string]any)
	return snapshot["sourceDiskId"] == retirement["homeDiskId"] && snapshot["sourceDisk"] == retirement["homeDiskSource"] &&
		asString(home["id"]) != "" && home["id"] == restored["id"] && asString(home["source"]) != "" && home["source"] == restored["source"]
}

func ConfirmedSchedulerRetirement(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord) (bool, error) {
	r := u.Fences.PendingNativeSchedulerRetirement
	if r == nil {
		return true, nil
	}
	for _, key := range []string{"uid", "slug", "returnOperationId", "migrationId", "sourceGatewayId", "sharedGatewayId", "instanceName", "instanceId", "zone", "homeDiskId", "homeDiskSource"} {
		if asString(r[key]) == "" {
			return false, nil
		}
	}
	cutover, valid := parseJSONNumberInt64(r["cutoverCommittedAt"])
	completed, ok := parseJSONNumberInt64(r["completedAt"])
	if !valid || cutover <= 0 || !ok || completed < cutover || r["uid"] != u.UID || r["slug"] != ptrStringValue(u.Slug) || !retainedHomeMatches(u, r) {
		return false, nil
	}
	op, err := tx.Journal.GetOperation(ctx, asString(r["returnOperationId"]))
	if err != nil || op == nil {
		return false, err
	}
	if op.Kind != "migrate-user" || op.Status != "succeeded" || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != cutover || op.CompletedAt == nil || *op.CompletedAt < completed {
		return false, nil
	}
	h := op.SchedulerHandoff
	for _, v := range []map[string]any{op.Input, h} {
		if v["uid"] != u.UID || v["fromGatewayId"] != r["sourceGatewayId"] || v["toGatewayId"] != r["sharedGatewayId"] {
			return false, nil
		}
	}
	return h["migrationId"] == r["migrationId"] && h["slug"] == r["slug"], nil
}
