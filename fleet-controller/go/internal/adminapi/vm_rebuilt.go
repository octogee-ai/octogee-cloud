package adminapi

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// ReplacedComputer reports that the owner's home disk carries the receipt of
// the completed replacement that deleted this gateway's computer and boot disk.
func ReplacedComputer(ctx context.Context, tx *platformstate.Store, id string, owner *platformstate.PlatformUserRecord) (bool, error) {
	if owner == nil || owner.Home.HomeArchive != nil {
		return false, nil
	}
	disk := owner.Home.HomeDisk
	pin, _ := disk["bootImage"].(map[string]any)
	source, _ := pin["sourceComputer"].(map[string]any)
	opID := asString(pin["operationId"])
	if opID == "" || id == "" || source["gatewayId"] != id || pin["homeId"] == nil || pin["homeId"] != disk["id"] {
		return false, nil
	}
	if rollbackNumber(pin["bootDeletedAt"]) > 0 {
		return true, nil
	}
	// Receipts of earlier versions carry no completion time.
	op, err := tx.Journal.GetOperation(ctx, opID)
	if err != nil {
		return false, err
	}
	return op != nil && op.Kind == "gateway-vm" && op.Status == "succeeded" && ptrStringValue(op.GatewayID) == id &&
		op.Input["uid"] == owner.UID && op.Input["action"] == "replace" && op.Output["bootDeleted"] == true, nil
}

// ReplacedHomeBackup reports that the owner's home backup record names a
// computer that a completed replacement deleted. The kept home disk is newer.
func ReplacedHomeBackup(ctx context.Context, tx *platformstate.Store, owner *platformstate.PlatformUserRecord) (bool, error) {
	if owner == nil || owner.Home.HomeCheckpoint == nil {
		return false, nil
	}
	pin, _ := owner.Home.HomeDisk["bootImage"].(map[string]any)
	source, _ := pin["sourceComputer"].(map[string]any)
	instance := asString(source["instanceId"])
	if instance == "" || owner.Home.HomeCheckpoint["instanceId"] != instance {
		return false, nil
	}
	return ReplacedComputer(ctx, tx, asString(source["gatewayId"]), owner)
}

// parkedComputer names the one gateway that still holds a computer of this
// owner. It reads what exists now, never how the computer came to be parked.
func parkedComputer(ctx context.Context, tx *platformstate.Store, uid string) (gateway, instance string, err error) {
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid, GatewayClass: "isolated"})
	if err != nil {
		return "", "", err
	}
	for _, root := range roots {
		rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return "", "", err
		}
		if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VM == nil || expiredRebuildLeftover(root, rt) {
			continue
		}
		if gateway != "" {
			return "", "", computerConflict("owner has more than one parked VM")
		}
		gateway, instance = root.GatewayID, asString(rt.VM["instanceId"])
		if instance == "" || asString(rt.VM["instanceName"]) == "" || asString(rt.VM["zone"]) == "" || rt.VMInstance["ownerUid"] != nil && rt.VMInstance["ownerUid"] != uid {
			return "", "", computerConflict("parked VM record is incomplete")
		}
	}
	if gateway == "" {
		return "", "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "owner has no parked VM"}}
	}
	return gateway, instance, nil
}
