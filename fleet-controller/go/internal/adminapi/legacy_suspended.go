package adminapi

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// TypeScript requested the checkpoint before cutover and saved the instance
// on the user's retirement receipt instead of the operation output. Accept
// only that original suspended VM. FrozenReturn has already checked the
// held recovery point, both image digests and the matching park state.
func legacySuspendedReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord, op *platformstate.OperationRecord, ack, done, now int64) (bool, error) {
	r, disk := u.Fences.PendingNativeSchedulerRetirement, u.Home.HomeDisk
	park, _ := op.Output["nativeSourcePark"].(map[string]any)
	if rt.VM["status"] != "SUSPENDED" || !ParkedCandidate(root, u, u.UID) || root.Allocation.EphemeralHomeGiB != nil ||
		u.OpenClaw.ManagedBy == "operator" || u.Home.HomeArchive != nil || len(u.Home.HomeErasure) > 0 ||
		r["returnOperationId"] != op.ID || r["sourceGatewayId"] != root.GatewayID || r["sharedGatewayId"] != u.Gateway.GatewayID ||
		!positiveIdentity.MatchString(asString(r["instanceId"])) || r["instanceId"] != rt.VM["instanceId"] ||
		r["instanceName"] != rt.VM["instanceName"] || r["zone"] != rt.VM["zone"] ||
		!positiveIdentity.MatchString(asString(r["homeDiskId"])) || r["homeDiskId"] != disk["id"] || r["homeDiskSource"] != disk["source"] ||
		ptrStringValue(op.Origin) != "automatic" || ptrStringValue(op.CreatedBy) != placementActor || ptrStringValue(op.InputUID) != u.UID ||
		ptrStringValue(op.GatewayID) != u.Gateway.GatewayID || op.Input["source"] != leaseSource || op.Input["userSlug"] != *u.Slug ||
		op.CancellationRequestedAt != nil || op.RolledBack != nil && *op.RolledBack || op.Error != nil ||
		len(op.Output) != 1 || len(park) != 1 || park["parked"] != "suspended" {
		return false, nil
	}
	claim := migration.SchedulerClaimTime(op.ID, asString(r["migrationId"]))
	completed, ok := parseJSONNumberInt64(r["completedAt"])
	if !ok || op.CreatedAt <= 0 || claim < op.CreatedAt || claim != *op.StartedAt || claim > ack || ack >= *op.CutoverCommittedAt || done > completed ||
		*op.CutoverCommittedAt > completed || completed > *op.CompletedAt || !legacyReturnSteps(op, ack, done, completed) {
		return false, nil
	}
	confirmed, err := ConfirmedSchedulerRetirement(ctx, tx, *u)
	if err != nil || !confirmed {
		return false, err
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, u.UID)
	if err != nil || len(assignments) != 1 {
		return false, err
	}
	a := assignments[0]
	if a.State != "serving" || a.Source != "migrate-user" || ptrStringValue(a.UpdatedByOperationID) != op.ID || a.SharedSurgeForwardRecovery != nil ||
		a.GatewayID != u.Gateway.GatewayID || a.Slug != *u.Slug {
		return false, nil
	}
	return legacyPlacement(ctx, tx, root, u, op, a, claim, now)
}

// The parked lease remains on the root until allocation. The only other
// allowed generation is its direct successor on this exact Shared epoch.
func legacyPlacement(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, op *platformstate.OperationRecord, a platformstate.GatewayAssignment, claim, now int64) (bool, error) {
	rows, more, err := tx.Users.ListPlacementReceipts(ctx, u.UID, 200)
	if err != nil || more || len(rows) == 0 {
		return false, err
	}
	p := rows[0]
	gen, valid := parseJSONNumberInt64(p["generation"])
	at, timed := parseJSONNumberInt64(p["at"])
	prior := asString(p["leaseId"])
	if !valid || gen <= 0 || !timed || at < *op.CompletedAt || at > now || prior == "" || strings.HasPrefix(prior, "operator-") ||
		p["kind"] != "returned" || p["operationId"] != op.ID || op.ID != fmt.Sprintf("builder-return-%s-g%d", root.GatewayID, gen) ||
		p["gatewayId"] != root.GatewayID || p["sharedGatewayId"] != a.GatewayID || p["builderSlug"] != a.Slug ||
		p["error"] != nil || p["retirementOperationId"] != nil || p["operatorTerminated"] == true {
		return false, nil
	}
	for _, old := range rows[1:] {
		n, ok := parseJSONNumberInt64(old["generation"])
		when := rollbackNumber(old["at"])
		if !ok || n <= 0 || n > gen || old["operationId"] == op.ID ||
			n == gen && (old["kind"] != "activated" || old["leaseId"] != prior || old["gatewayId"] != root.GatewayID ||
				old["builderSlug"] != a.Slug || when <= 0 || when > claim) {
			return false, nil
		}
	}
	allocation, l := root.Allocation, u.ActivationLease
	current := asString(l["leaseId"])
	generation, ok := parseJSONNumberInt64(l["generation"])
	if !ok || current == "" || strings.HasPrefix(current, "operator-") {
		return false, nil
	}
	original := allocation.LeaseID == prior && int64(allocation.Generation) == gen && root.DesiredStatus == "paused"
	if l["status"] == "parked" {
		return original && current == prior && generation == gen && l["targetGatewayId"] == root.GatewayID, nil
	}
	if current == prior || generation != gen+1 || l["sourceGatewayId"] != a.GatewayID || a.Epoch < 0 ||
		rollbackNumber(l["sourceAssignmentEpoch"]) != int64(a.Epoch) || l["requestedAt"] != nil && (rollbackNumber(l["requestedAt"]) < at || rollbackNumber(l["requestedAt"]) > now) {
		return false, nil
	}
	if l["status"] == "requested" {
		return original && l["targetGatewayId"] == nil, nil
	}
	return l["status"] == "provisioning" && l["targetGatewayId"] == root.GatewayID && root.DesiredStatus == "running" &&
		allocation.LeaseID == current && int64(allocation.Generation) == generation, nil
}

// The old worker initialized schedulerHandoffReleased=false before dispatch.
// A successful TypeScript return left that retry marker untouched. Require
// its ordered, timed completion evidence instead. The retirement receipt is
// written after verification. It still has to be consumed on the next move.
func legacyReturnSteps(op *platformstate.OperationRecord, ack, done, completed int64) bool {
	if op.SchedulerHandoffReleased == nil || *op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt != nil || op.SchedulerHandoffLost != nil {
		return false
	}
	names := []string{
		"request-native-checkpoint", "cutover-firestore", "checkpoint-native-computer",
		"release-native-writers", "retire-source-scheduler", "unmount-source",
		"park-native-computer", "activate-scheduler", "verify-target",
	}
	if len(op.Steps) < len(names) {
		return false
	}
	last := *op.StartedAt
	staged := false
	for _, raw := range op.Steps[:len(op.Steps)-len(names)] {
		step, _ := raw.(map[string]any)
		name := asString(step["name"])
		if name == "" || slices.Contains(names, name) {
			return false
		}
		if name == "stage-scheduler" {
			start, end := rollbackNumber(step["startedAt"]), rollbackNumber(step["completedAt"])
			if staged || start < last || end < start || end > ack || step["status"] != "done" || step["error"] != nil {
				return false
			}
			staged, last = true, end
		}
	}
	if !staged {
		return false
	}
	for i, raw := range op.Steps[len(op.Steps)-len(names):] {
		step, _ := raw.(map[string]any)
		start, end := rollbackNumber(step["startedAt"]), rollbackNumber(step["completedAt"])
		if step["name"] != names[i] || step["status"] != "done" || step["error"] != nil || start < last || end < start || end > completed {
			return false
		}
		switch names[i] {
		case "request-native-checkpoint":
			if ack < start || ack > end {
				return false
			}
		case "cutover-firestore":
			if *op.CutoverCommittedAt < start || *op.CutoverCommittedAt > end {
				return false
			}
		case "checkpoint-native-computer":
			if done > end {
				return false
			}
		}
		last = end
	}
	return true
}
