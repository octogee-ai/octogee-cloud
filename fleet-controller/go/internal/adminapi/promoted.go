package adminapi

import (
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
		ptrStringValue(owner.Slug) == "" || ptrStringValue(root.BuilderSlug) != *owner.Slug || rt.VMInstance["ownerUid"] != owner.UID || rt.VMInstance["builderSlug"] != *owner.Slug {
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
