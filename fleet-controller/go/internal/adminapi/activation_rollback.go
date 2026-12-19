package adminapi

import (
	"context"
	"maps"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// Do not release the activation lease until the provider confirms suspension.
// The existing failed operation names the only pause the VM worker can finish.
func (q isolatedRepair) requestRollbackPark(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, now int64, dry bool) (bool, error) {
	if root.Allocation.LeaseID != q.id || q.operation != q.canonical("activate") || u.ActivationLease["leaseId"] != q.id || rollbackNumber(u.ActivationLease["generation"]) != int64(q.generation) || u.ActivationLease["targetGatewayId"] != q.target || u.ActivationLease["activationOperationId"] != q.operation {
		return false, leaseConflict("activation changed")
	}
	if root.DesiredStatus == "paused" && root.UpdatedBy == q.operation {
		switch u.ActivationLease["status"] {
		case "activating":
			// Already requested. The VM worker still checks custody before suspension.
			return true, nil
		case "parked":
			receipt, err := tx.Users.GetPlacementReceipt(ctx, q.uid, q.id, q.generation, "activation-failed")
			return receipt["gatewayId"] == q.target && receipt["operationId"] == q.operation && receipt["retirementOperationId"] == nil, err
		}
	}
	if root.DesiredStatus != "running" {
		return false, leaseConflict("activation target changed")
	}
	rt, err := tx.FleetRegistry.Get(ctx, q.target)
	if err != nil {
		return false, err
	}
	if err = CheckRollbackPark(ctx, tx, *root, rt, q.operation, now, false); err != nil {
		return false, err
	}
	if dry {
		return true, nil
	}
	return true, tx.Gateways.PatchRoot(ctx, q.target, map[string]any{"desiredStatus": "paused", "updatedBy": q.operation, "updatedAt": now}, &platformstate.GatewayRootFence{Revision: root.Revision})
}

// CheckRollbackPark accepts only a released early rollback on the original
// retained VM. The unchanged serving assignment is owned by Shared throughout.
func CheckRollbackPark(ctx context.Context, tx *platformstate.Store, r platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, opID string, now int64, suspended bool) error {
	if suspended && (r.DesiredStatus != "paused" || r.UpdatedBy != opID) {
		return leaseConflict("activation pause changed")
	}
	// The initiating transaction checks placement ownership. After its
	// committed pause the VM worker can finish across a controller handoff.
	uid := ptrStringValue(r.OwnerUID)
	if uid == "" || r.Allocation == nil || r.RetireAfter != nil || r.Allocation.EphemeralHomeGiB != nil || r.Allocation.Generation < 2 || r.Allocation.LeaseID == "" || r.LiveRelease == nil || *r.LiveRelease != r.DesiredRelease ||
		rt == nil || rt.GatewayID != r.GatewayID || rt.Lifecycle != "serving" || rt.Release != r.DesiredRelease || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VM["status"] != "RUNNING" ||
		rt.VMInstance["ownerUid"] != uid || rt.VMInstance["builderSlug"] != ptrStringValue(r.BuilderSlug) || rollbackNumber(rt.VMInstance["replicas"]) != 1 ||
		rt.VMStopOnPark != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMHome["returnOperationId"] != nil ||
		rt.VMHome["restoreCheckpoint"] != nil || rt.VMHome["durableRebuildCandidate"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return leaseConflict("activation rollback refused: runtime custody changed")
	}
	rel, err := tx.Gateways.GetRelease(ctx, r.GatewayID, r.DesiredRelease)
	if err != nil {
		return err
	}
	heldUnreserved := rel != nil && rt.Heartbeat["status"] == "booting" && vmhealth.UnavailableBootSample(rt, now) && PrelaunchGuest(r, rt, rel.Payload, now, "")
	if !heldUnreserved && vmhealth.BootRecoveryBlocked(rt) {
		return leaseConflict("activation rollback refused: runtime custody changed")
	}
	u, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return err
	}
	if !ParkedCandidate(&r, u, uid) || !u.Admitted || u.Gateway == nil || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" ||
		u.Slug == nil || *u.Slug != ptrStringValue(r.BuilderSlug) || len(u.Home.HomeErasure) != 0 || !rollbackFencesMatch(u) {
		return leaseConflict("activation rollback refused: owner is no longer eligible")
	}
	l := u.ActivationLease
	q := isolatedRepair{leaseCommand: leaseCommand{uid: uid, target: r.GatewayID, id: r.Allocation.LeaseID, generation: r.Allocation.Generation}}
	if opID != q.canonical("activate") || l["status"] != "activating" || l["targetGatewayId"] != r.GatewayID || l["activationOperationId"] != opID || l["leaseId"] != q.id || rollbackNumber(l["generation"]) != int64(q.generation) ||
		l["builderSlug"] != *u.Slug || l["sourceGatewayId"] != u.Gateway.GatewayID || l["activeAt"] != nil || l["returnOperationId"] != nil {
		return leaseConflict("activation rollback refused: lease changed")
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0].GatewayID != u.Gateway.GatewayID || rows[0].State != "serving" || rows[0].Slug != *u.Slug || rows[0].SharedSurgeForwardRecovery != nil || int64(rows[0].Epoch) != rollbackNumber(l["sourceAssignmentEpoch"]) {
		return leaseConflict("activation rollback refused: Shared assignment changed")
	}
	src, err := tx.Gateways.GetRoot(ctx, u.Gateway.GatewayID)
	if err != nil {
		return err
	}
	if src == nil || src.GatewayClass != "shared" || src.DesiredStatus != "running" && src.DesiredStatus != "draining" || src.RetirementClaim != nil || src.RuntimeRestartFence != nil {
		return leaseConflict("activation rollback refused: Shared source changed")
	}
	clear, err := q.noCompetingWork(ctx, tx)
	if err != nil {
		return err
	}
	if !clear {
		return leaseConflict("activation rollback refused: another operation is active")
	}
	op, err := tx.Journal.GetOperation(ctx, opID)
	if err != nil {
		return err
	}
	claim, _ := rt.Heartbeat["configuredBuilder"].(map[string]any)
	process, _ := rt.Heartbeat["openclawProcess"].(map[string]any)
	if op == nil || op.CompletedAt == nil || op.StartedAt == nil || rollbackNumber(rt.VM["startedAt"]) <= 0 || rollbackNumber(rt.VM["startedAt"]) > *op.StartedAt || (!heldUnreserved && rt.Heartbeat["status"] != "ready") || claim["state"] != "claimed" || rollbackNumber(claim["generation"]) != int64(q.generation) || process["migrationId"] != nil {
		return leaseConflict("activation rollback refused: guest claim changed")
	}
	for _, key := range []string{"mountedCustomers", "migratingIn"} {
		if v, ok := rt.Heartbeat[key].([]any); !ok || len(v) != 0 {
			return leaseConflict("activation rollback refused: guest roster is not empty")
		}
	}
	samples := []any{rt.VMImages["observedAt"], rt.Heartbeat["lastHeartbeatAt"]}
	if !heldUnreserved {
		samples = append(samples, rt.VMBootRecovery["observedAt"])
	}
	for _, v := range samples {
		at := rollbackNumber(v)
		if at < *op.CompletedAt || at > now || now-at > 180000 && (!suspended || r.UpdatedAt-at > 180000) {
			return leaseConflict("activation rollback refused: guest observation is stale")
		}
	}
	if rel == nil || rt.VMImages["instanceId"] != rt.VM["instanceId"] || (!heldUnreserved && rt.OpenClawHealthyBuild != rel.Payload["openclawSourceSha"]) || !guestImageProof(rt, rel.Payload) {
		return leaseConflict("activation rollback refused: image proof changed")
	}
	if err := migration.VerifyRolledBackActivation(ctx, tx, *u, r.GatewayID, asString(rt.VM["instanceId"]), now); err != nil {
		return err
	}
	if !slices.ContainsFunc(op.Steps, func(v any) bool {
		s, _ := v.(map[string]any)
		return s["name"] == "quiesce-source" && s["status"] == "done"
	}) {
		return nil // A rollback before Shared quiesced never changed the Shared writer.
	}
	// A source that was quiesced must have resumed on the same writer. Its
	// serving assignment must be the one committed with schedule restoration.
	live, err := tx.FleetRegistry.Get(ctx, src.GatewayID)
	if err != nil {
		return err
	}
	done, pod := *op.CompletedAt, asString(op.Output["sourcePodUid"])
	if rows[0].UpdatedAt != done || ptrStringValue(rows[0].UpdatedByOperationID) != opID ||
		pod == "" || src.EphemeralWriter != nil && (src.EphemeralWriter["exclusion"] != nil || src.EphemeralWriter["podUid"] != pod) ||
		live == nil || live.Lifecycle != "serving" || ptrStringValue(live.Runtime) != "cluster" || src.LiveRelease == nil || live.Release != *src.LiveRelease || live.Release != src.DesiredRelease {
		return leaseConflict("activation rollback refused: Shared writer changed")
	}
	pods, _ := live.Kubernetes["pods"].([]any)
	mounted, _ := live.Heartbeat["mountedCustomers"].([]any)
	incoming, ok := live.Heartbeat["migratingIn"].([]any)
	if len(pods) != 1 || rebuildMap(pods[0])["uid"] != pod || live.Kubernetes["status"] != "ready" ||
		live.Heartbeat["status"] != "ready" || !slices.Contains(mounted, any(*u.Slug)) ||
		!ok && live.Heartbeat["migratingIn"] != nil || slices.Contains(incoming, any(*u.Slug)) {
		return leaseConflict("activation rollback refused: Shared owner not serving")
	}
	for _, at := range []int64{rollbackNumber(live.Kubernetes["observedAt"]), rollbackNumber(live.Heartbeat["lastHeartbeatAt"])} {
		if at <= done || at > now || now-at > 180000 {
			return leaseConflict("activation rollback refused: Shared observation is stale")
		}
	}
	return nil
}

// FinishRollbackPark records the failure receipt without consuming the prior
// scheduler retirement. The caller commits the matching provider observation
// in this transaction after CheckRollbackPark verifies the suspended guest.
func FinishRollbackPark(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, r platformstate.GatewayRoot, now int64) error {
	q := leaseCommand{uid: u.UID, id: r.Allocation.LeaseID, generation: r.Allocation.Generation, target: r.GatewayID, to: "failed", operation: r.UpdatedBy, message: "activation failed before final sync; source retained"}
	receipt := q.receipt(leaseSnapshot(u), "", now)
	receipt["retirementOperationId"] = nil
	if err := tx.Users.CreatePlacementReceipt(ctx, u.UID, receipt); err != nil {
		return err
	}
	next := maps.Clone(u.ActivationLease)
	next["status"], next["parkedAt"], next["failedAt"] = "parked", now, now
	next["lastError"] = map[string]any{"at": now, "code": "activation-migration-failed", "message": q.message, "operationId": q.operation}
	return tx.Users.SetActivationLease(ctx, q.uid, next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.id, HasGeneration: true, Generation: &q.generation, Statuses: []string{"activating"}})
}
