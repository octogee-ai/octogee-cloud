package adminapi

import (
	"context"
	"fmt"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type retirementRefusal string

func (e retirementRefusal) Error() string { return string(e) }

func RetirementUnoccupied(ctx context.Context, tx *platformstate.Store, id, opID string) error {
	return retirementUnoccupied(ctx, tx, id, opID, "")
}

func retirementUnoccupied(ctx context.Context, tx *platformstate.Store, id, opID, releasing string) error {
	if !isValidGatewayID(id) {
		return retirementRefusal("invalid gateway ID")
	}
	empty, err := tx.Gateways.IsEmpty(ctx, id)
	if err != nil {
		return err
	}
	if !empty {
		return retirementRefusal(fmt.Sprintf("gateway %s still has assigned users", id))
	}
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, op := range active {
		if op.ID != opID && op.ID != releasing && (op.Input["fromGatewayId"] == id || op.Input["toGatewayId"] == id || op.Input["gatewayId"] == id || ptrStringValue(op.GatewayID) == id) {
			return retirementRefusal("gateway operation in flight")
		}
	}
	busy, err := tx.MigrationTasks.InFlight(ctx, &id, nil)
	if busy {
		return retirementRefusal("gateway transfer in flight")
	}
	return err
}

func RetirementHeartbeat(rt *platformstate.FleetRegistryRecord, release int, now int64) (map[string]any, error) {
	if rt == nil || rt.Release != release {
		return nil, retirementRefusal("retirement release changed")
	}
	h := rt.Heartbeat
	mounted, ok := h["mountedCustomers"].([]any)
	if !ok || len(mounted) > 0 {
		return nil, retirementRefusal("gateway still mounted or telemetry unavailable")
	}
	if incoming, ok := h["migratingIn"].([]any); ok && len(incoming) > 0 {
		return nil, retirementRefusal("gateway import active")
	}
	if now > 0 {
		at, ok := parseJSONNumberInt64(h["lastHeartbeatAt"])
		if !ok || at <= 0 || at > now+15000 || now-at > 180000 {
			return nil, retirementRefusal("mount telemetry expired")
		}
	}
	started, ok := parseJSONNumberInt64(h["startedAt"])
	if !ok || asString(h["version"]) == "" || asString(h["openclawVersion"]) == "" {
		return nil, nil
	}
	return map[string]any{"version": h["version"], "startedAt": started, "openclawVersion": h["openclawVersion"]}, nil
}

const ExpiredRebuildPreparationActor = "durable-rebuild-preparation-expiry"

func preparingRebuildCandidate(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) bool {
	if root == nil || root.GatewayClass != "isolated" || ptrStringValue(root.OwnerUID) == "" ||
		rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return false
	}
	candidate := rebuildMap(rt.VMHome["durableRebuildCandidate"])
	return candidate["phase"] == "preparing" && candidate["uid"] == *root.OwnerUID
}

func ClosingWithoutComputer(owner *platformstate.PlatformUserRecord, rt *platformstate.FleetRegistryRecord) bool {
	if owner == nil || rt == nil || rt.VM != nil || rt.VMInstance != nil {
		return false
	}
	l, h := owner.AccountLifecycle, owner.Home
	return l != nil && (l.Status == "deletion_scheduled" || l.Status == "erasing") && h.Computer["gatewayId"] != rt.GatewayID && (h.HomeArchive["phase"] != "archived" || h.HomeArchive["gatewayId"] != rt.GatewayID)
}

// ClosingIsolatedClusterGateway reports an isolated cluster gateway whose owner
// is closing their account. Unconverged or dead pods on a closing account must
// not deadlock suspend-user / erase-user retirement.
func ClosingIsolatedClusterGateway(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, actor, source string) bool {
	if actor != "account-lifecycle" || source != "account-lifecycle" || root == nil || root.GatewayClass != "isolated" || ptrStringValue(root.OwnerUID) == "" || owner == nil || owner.UID != *root.OwnerUID {
		return false
	}
	if rt != nil && ptrStringValue(rt.Runtime) == "gce-vm" {
		return false
	}
	l := owner.AccountLifecycle
	return l != nil && (l.Status == "deletion_scheduled" || l.Status == "erasing")
}

// NeverMovedIn reports that the current allocation has not served its owner.
// The lease must show it, or its receipt once a later demand has replaced the
// lease.
func NeverMovedIn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord) (bool, error) {
	if root == nil || owner == nil || root.Allocation == nil {
		return false, nil
	}
	a, lease := root.Allocation, owner.ActivationLease
	requested := rollbackNumber(lease["requestedAt"])
	if lease["leaseId"] == a.LeaseID && rollbackNumber(lease["generation"]) == int64(a.Generation) {
		waiting := lease["status"] == "provisioning" || lease["status"] == "activating" || lease["status"] == "failed"
		terminated := lease["operatorTerminateRequestedAt"] != nil && (lease["status"] == "returning" || lease["status"] == "parked")
		if !waiting && !terminated || lease["targetGatewayId"] != root.GatewayID || lease["activeAt"] != nil {
			return false, nil
		}
	} else {
		receipts := map[string]map[string]any{}
		for _, kind := range []string{"activated", "activation-failed", "returned"} {
			receipt, err := tx.Users.GetPlacementReceipt(ctx, owner.UID, a.LeaseID, a.Generation, kind)
			if err != nil {
				return false, err
			}
			receipts[kind] = receipt
		}
		receipt := receipts["activation-failed"]
		if receipt == nil && receipts["returned"]["operatorTerminated"] == true {
			receipt = receipts["returned"]
		}
		if receipts["activated"] != nil || receipt["gatewayId"] != root.GatewayID {
			return false, nil
		}
		requested = rollbackNumber(receipt["requestedAt"])
	}
	if requested <= 0 {
		return false, nil
	}
	moves, err := tx.Journal.ListOperationsForUID(ctx, owner.UID, "migrate-user", nil)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(moves, func(op platformstate.OperationRecord) bool {
		return op.Input["toGatewayId"] == root.GatewayID && op.CutoverCommittedAt != nil && *op.CutoverCommittedAt >= requested
	}), nil
}

// RecoveredWithoutComputer reports that an isolated gce-vm gateway was
// recovered with zero workloads before it ever converged or created a VM.
func RecoveredWithoutComputer(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord, rt *platformstate.FleetRegistryRecord) (bool, error) {
	if root == nil || owner == nil || rt == nil || root.GatewayClass != "isolated" ||
		root.LiveRelease != nil || rt.Lifecycle != "provisioning" || rt.Release != 0 ||
		rt.VM != nil || rt.VMInstance != nil || rt.VMHome != nil ||
		owner.Home.Computer["gatewayId"] == rt.GatewayID ||
		owner.Home.HomeArchive["gatewayId"] == rt.GatewayID {
		return false, nil
	}
	recovered, err := RecoveredWithoutWorkload(ctx, tx, root)
	if err != nil || !recovered {
		return false, err
	}
	return NeverMovedIn(ctx, tx, root, owner)
}

func ClaimRetirement(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, opID, actor string, at int64, options map[string]any) error {
	return claimRetirement(ctx, tx, root, opID, actor, at, options, false, "")
}

// ClaimRebuiltRetirement claims a stopped gateway whose computer the running
// replacement releases later in this same transaction. The caller has verified
// that computer and must make no read after this call.
func ClaimRebuiltRetirement(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, opID, actor string, at int64, replacement string) error {
	if root == nil || replacement == "" || root.DesiredStatus != "paused" || root.GatewayClass != "isolated" || ptrStringValue(root.OwnerUID) == "" {
		return retirementRefusal("gateway unavailable for retirement")
	}
	return claimRetirement(ctx, tx, root, opID, actor, at, map[string]any{"reason": "computer-rebuilt", "rebuildOperationId": replacement}, false, replacement)
}
func claimRetirement(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, opID, actor string, at int64, options map[string]any, dry bool, releasing string) error {
	if root == nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || (root.DesiredStatus != "paused" && root.DesiredStatus != "running" && root.DesiredStatus != "draining") {
		return retirementRefusal("gateway unavailable for retirement")
	}
	id := root.GatewayID
	if err := retirementUnoccupied(ctx, tx, id, opID, releasing); err != nil {
		return err
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	expiredRebuildCandidate := options["expiredDurableRebuildPreparation"] == true &&
		actor == ExpiredRebuildPreparationActor &&
		preparingRebuildCandidate(root, rt)
	closingCluster := false
	if actor == "account-lifecycle" && asString(options["source"]) == "account-lifecycle" && root.GatewayClass == "isolated" && ptrStringValue(root.OwnerUID) != "" && (rt == nil || ptrStringValue(rt.Runtime) != "gce-vm") {
		owner, e := tx.Users.Get(ctx, *root.OwnerUID)
		if e != nil {
			return e
		}
		closingCluster = ClosingIsolatedClusterGateway(root, rt, owner, actor, asString(options["source"]))
	}
	var identity map[string]any
	if !expiredRebuildCandidate && !closingCluster && root.DesiredStatus != "paused" && (root.LiveRelease != nil || rt != nil) {
		if root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
			return retirementRefusal("gateway release not converged")
		}
		identity, err = RetirementHeartbeat(rt, root.DesiredRelease, at)
		if err != nil {
			return err
		}
	}
	if !expiredRebuildCandidate && releasing == "" && rt != nil && ptrStringValue(rt.Runtime) == "gce-vm" && (root.DesiredStatus != "paused" || rt.VM["status"] != "SUSPENDED" && rt.VM["status"] != "TERMINATED" && rt.VM["status"] != "STOPPED") {
		if root.DesiredStatus != "paused" || root.GatewayClass != "isolated" || rt.VM != nil || rt.VMInstance != nil || ptrStringValue(root.OwnerUID) == "" {
			return retirementRefusal("park the isolated computer before retiring it")
		}
		if !preparingRebuildCandidate(root, rt) {
			owner, e := tx.Users.Get(ctx, *root.OwnerUID)
			if e != nil {
				return e
			}
			if !ClosingWithoutComputer(owner, rt) {
				recoveredNoVM, e := RecoveredWithoutComputer(ctx, tx, root, owner, rt)
				if e != nil {
					return e
				}
				if !recoveredNoVM {
					if owner == nil || owner.Home.HomeArchive["phase"] != "archived" || owner.Home.HomeArchive["gatewayId"] != id {
						return retirementRefusal("park the isolated computer before retiring it")
					}
					if e = ArchivedHomeProof(ctx, tx, owner); e != nil {
						return e
					}
				}
			}
		}
	}
	version := ptrIntValue(root.RetirementVersion) + 1
	if version < 1 {
		return retirementRefusal("invalid retirement version")
	}
	if dry {
		return nil
	}
	claim := map[string]any{"operationId": opID, "claimedAt": at, "phase": "claimed", "version": version, "liveRelease": root.LiveRelease, "liveRuntimeIdentity": identity, "previousDesiredStatus": root.DesiredStatus}
	origin := "operator"
	if options["source"] != nil || actor == placementActor || actor == ExpiredRebuildPreparationActor {
		origin = "automatic"
	}
	options["gatewayId"], options["retirementClaimVersion"] = id, version
	if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "retired", "retirementVersion": version, "retirementClaim": claim, "updatedAt": at, "updatedBy": actor}, &platformstate.GatewayRootFence{Revision: root.Revision, HasRetirementVersion: true, RetirementVersion: root.RetirementVersion}); err != nil {
		return err
	}
	return tx.Journal.CreateOperation(ctx, map[string]any{"id": opID, "kind": "retire-gateway", "status": "pending", "origin": origin, "createdBy": actor, "createdAt": at, "gatewayId": id, "input": options, "steps": []any{}})
}
