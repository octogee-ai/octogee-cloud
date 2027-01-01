package adminapi

import (
	"context"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// CurrentBuilderHome distinguishes an owned guest promoted by a completed
// rebuild from a prepared or retired guest. Keep the marker for checkpoint
// provenance. It identifies the original promotion, even after guest upgrades.
func CurrentBuilderHome(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord) bool {
	if rt == nil || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return false
	}
	if rt.VMHome["durableRebuildCandidate"] == nil {
		return true
	}
	if owner == nil || !ParkedCandidate(root, owner, owner.UID) || root.GatewayID != rt.GatewayID || ptrStringValue(rt.Runtime) != "gce-vm" || root.Allocation.EphemeralHomeGiB != nil ||
		ptrStringValue(owner.Slug) == "" || ptrStringValue(root.BuilderSlug) != *owner.Slug || !rt.VMOwnedBy(owner.UID, *owner.Slug) {
		return false
	}
	c := rebuildMap(rt.VMHome["durableRebuildCandidate"])
	prior := asString(c["sourceGatewayId"])
	epoch, valid := parseJSONNumberInt64(c["sourceAssignmentEpoch"])
	target := rebuildMap(c["targetRelease"])
	release, ok := parseJSONNumberInt64(target["release"])
	return c["phase"] == "promoted" && c["uid"] == owner.UID && prior != root.GatewayID && isValidGatewayID(prior) &&
		valid && epoch >= 0 && ok && release > 0 && release <= int64(rt.Release) &&
		sourceSHAPattern.MatchString(asString(target["openclawSourceSha"])) && hashPattern.MatchString(asString(target["payloadHash"])) &&
		positiveIdentity.MatchString(asString(c["instanceId"])) && c["instanceId"] == rt.VM["instanceId"] &&
		ValidRebuildDisk(owner.Home.HomeDisk) && reflect.DeepEqual(c["home"], owner.Home.HomeDisk) && owner.Home.HomeDisk["zone"] == rt.VM["zone"]
}

// retainedSourceFor proves the direct predecessor of the current promoted
// guest. Neither a retired marker alone nor the relative generations suffice.
// Callers must also check that the predecessor has no assignments.
func retainedSourceFor(current *platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord, roots map[string]*platformstate.GatewayRoot, runtimes map[string]*platformstate.FleetRegistryRecord) string {
	rt := runtimes[current.GatewayID]
	if rt == nil || rt.VMHome["durableRebuildCandidate"] == nil || !CurrentBuilderHome(current, rt, owner) ||
		current.Allocation.ClaimedByUID != owner.UID {
		return ""
	}
	id := asString(rebuildMap(rt.VMHome["durableRebuildCandidate"])["sourceGatewayId"])
	old, prior := roots[id], runtimes[id]
	if !ParkedCandidate(old, owner, owner.UID) || old.DesiredStatus != "paused" ||
		old.Allocation.ClaimedByUID != owner.UID || old.Allocation.EphemeralHomeGiB != nil ||
		ptrStringValue(old.BuilderSlug) != *owner.Slug || owner.Home.Computer["gatewayId"] == id ||
		prior == nil || prior.GatewayID != id || ptrStringValue(prior.Runtime) != "gce-vm" ||
		!prior.VMOwnedBy(owner.UID, *owner.Slug) || prior.VMStopOnPark != nil || prior.VM["status"] != "TERMINATED" {
		return ""
	}
	retired := rebuildMap(prior.VMHome["durableRebuildRetiredHome"])
	disk := rebuildMap(retired["home"])
	if retired["uid"] != owner.UID || old.UpdatedBy == "" || retired["operationId"] != old.UpdatedBy ||
		!positiveIdentity.MatchString(asString(retired["instanceId"])) || retired["instanceId"] != prior.VM["instanceId"] ||
		!ValidRebuildDisk(disk) || disk["id"] == owner.Home.HomeDisk["id"] || disk["source"] == owner.Home.HomeDisk["source"] {
		return ""
	}
	return id
}

func uniqueParkedComputer(ctx context.Context, tx *platformstate.Store, owner *platformstate.PlatformUserRecord, matches map[string]*platformstate.GatewayRoot) (*platformstate.GatewayRoot, error) {
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		for _, root := range matches {
			return root, nil
		}
	case 2:
		// Recheck the pair in this transaction, regardless of the placement snapshot.
		runtimes := map[string]*platformstate.FleetRegistryRecord{}
		for id := range matches {
			rt, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return nil, err
			}
			runtimes[id] = rt
		}
		for _, root := range matches {
			id := retainedSourceFor(root, owner, matches, runtimes)
			if id == "" {
				continue
			}
			empty, err := tx.Gateways.IsEmpty(ctx, id)
			if err != nil {
				return nil, err
			}
			if empty {
				return root, nil
			}
		}
	}
	return nil, leaseConflict("more than one parked computer matches this request")
}
