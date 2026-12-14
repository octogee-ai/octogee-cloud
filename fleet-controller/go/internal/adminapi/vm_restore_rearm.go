package adminapi

import (
	"context"
	"maps"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// FailedRestoreReleased prevents a new demand from taking a snapshot-backed
// guest while an earlier placement or migration still owns it.
func FailedRestoreReleased(ctx context.Context, tx *platformstate.Store, uid string, a map[string]any) error {
	id, lease := asString(a["targetGatewayId"]), asString(a["leaseId"])
	generation, ok := parseJSONNumberInt64(a["generation"])
	refusal := leaseConflict("earlier archive restore is not confirmed released")
	if !ok || generation < 1 || !isValidGatewayID(id) || lease == "" || strings.Contains(lease, "/") {
		return refusal
	}
	receipt, err := tx.Users.GetPlacementReceipt(ctx, uid, lease, int(generation), "activation-failed")
	if err != nil {
		return err
	}
	if receipt["gatewayId"] != id || receipt["leaseId"] != lease || receipt["kind"] != "activation-failed" || rollbackNumber(receipt["generation"]) != generation {
		return refusal
	}
	if opID := asString(receipt["operationId"]); opID != "" {
		op, e := tx.Journal.GetOperation(ctx, opID)
		if e != nil {
			return e
		}
		if op == nil || op.Status != "failed" || op.Kind != "migrate-user" || ptrStringValue(op.InputUID) != uid || op.Input["toGatewayId"] != id {
			return refusal
		}
	}
	member, err := tx.Gateways.GetAssignment(ctx, id, uid)
	if err != nil {
		return err
	}
	if member != nil {
		return refusal
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"running", "pending"})
	if err != nil {
		return err
	}
	for _, op := range active {
		if ptrStringValue(op.GatewayID) == id || op.Input["toGatewayId"] == id {
			return refusal
		}
	}
	return nil
}

func (q allocationRequest) rearmRestore(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, id string) (map[string]any, error) {
	a := u.Home.HomeArchive
	if a == nil || a["phase"] == "archived" {
		return nil, nil
	}
	if a["phase"] != "restored" && a["phase"] != "restoring" || a["releaseProvenForActivation"] != nil || rollbackNumber(a["generation"]) >= int64(q.generation) {
		return nil, leaseConflict("restored backup still in use")
	}
	if f := u.Fences.PendingNativeSchedulerRetirement; f != nil && !reflect.DeepEqual(a["nativeSchedulerRetirement"], f) {
		return nil, leaseConflict("restored scheduler custody changed")
	}
	if err := FailedRestoreReleased(ctx, tx, u.UID, a); err != nil {
		return nil, err
	}
	if a["phase"] == "restored" {
		rt, e := tx.FleetRegistry.Get(ctx, id)
		if e != nil {
			return nil, e
		}
		disk, _ := a["restoredDisk"].(map[string]any)
		var vm map[string]any
		if rt != nil {
			vm = rt.VM
		}
		if c := u.Home.Computer; c != nil && vm == nil {
			if c["gatewayId"] != a["targetGatewayId"] {
				return nil, leaseConflict("restored computer binding changed")
			}
			vm = c
		}
		if a["restoredInstanceId"] == nil || vm["instanceId"] != a["restoredInstanceId"] || vm["zone"] != disk["zone"] || disk["id"] == nil || u.Home.HomeDisk["id"] != disk["id"] || disk["source"] != u.Home.HomeDisk["source"] {
			return nil, leaseConflict("restored VM or disk attachment changed")
		}
	}
	next := maps.Clone(a)
	if a["phase"] == "restoring" && a["previousLeaseId"] == nil {
		next["previousLeaseId"], next["previousGeneration"], next["previousTargetGatewayId"] = a["leaseId"], a["generation"], a["targetGatewayId"]
	}
	next["leaseId"], next["generation"], next["targetGatewayId"] = q.lease, q.generation, id
	return next, nil
}
