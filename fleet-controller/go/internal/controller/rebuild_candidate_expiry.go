package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

const rebuildPreparationTTL = 30 * time.Minute

func expiredRebuildPreparationOperationID(gatewayID string) string {
	return "expired-rebuild-preparation-" + gatewayID
}

func preparingRebuildCandidate(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) (map[string]any, string, bool) {
	if root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) == "" ||
		rt == nil || value(rt.Runtime) != "gce-vm" || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return nil, "", false
	}
	cand := nestedMap(rt.VMHome, "durableRebuildCandidate")
	if cand["phase"] != "preparing" || cand["uid"] != *root.OwnerUID {
		return nil, "", false
	}
	return cand, *root.OwnerUID, true
}

func completedDurableRebuildRollback(op platformstate.OperationRecord, gatewayID string, candidate map[string]any) bool {
	if op.Kind != "migrate-user" || op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack ||
		op.CutoverCommittedAt != nil || op.Input["durableRebuild"] != true ||
		op.Input["uid"] != candidate["uid"] || op.Input["toGatewayId"] != gatewayID ||
		op.Output["durableRebuildRollbackCompleted"] != true {
		return false
	}
	if candidate["instanceId"] != nil && op.Input["targetInstanceId"] != candidate["instanceId"] {
		return false
	}
	return true
}

func matchesFailedRebuild(op platformstate.OperationRecord, owner *platformstate.PlatformUserRecord, id string, cand map[string]any) bool {
	in := op.Input
	return op.Kind == "migrate-user" && op.Status == "failed" && op.CompletedAt != nil &&
		value(op.InputUID) == owner.UID && in["uid"] == owner.UID && cand["uid"] == owner.UID &&
		in["source"] == "operator-durable-rebuild" && in["durableRebuild"] == true &&
		value(op.GatewayID) == id && in["toGatewayId"] == id &&
		textField(cand, "instanceId") != "" && in["targetInstanceId"] == cand["instanceId"] &&
		textField(cand, "sourceGatewayId") != "" && cand["sourceGatewayId"] != id && in["fromGatewayId"] == cand["sourceGatewayId"] &&
		number(cand["sourceAssignmentEpoch"]) > 0 && number(in["expectedSourceEpoch"]) == number(cand["sourceAssignmentEpoch"])
}

// Both decline paths unreserve the target and resume the source before
// writing the terminal steps with the source's serving assignment.
func completedRebuildDecline(op platformstate.OperationRecord, owner *platformstate.PlatformUserRecord, id string, cand map[string]any, rt *platformstate.FleetRegistryRecord) bool {
	in, out := op.Input, op.Output
	source := textField(in, "sourceInstanceId")
	// Approval changes have an exact two-field output and no rollback flag.
	// Never infer this outcome from a missing flush receipt.
	if value(op.Error) == errRebuildApproval.Error() {
		if op.RolledBack != nil || len(out) != 2 {
			return false
		}
	} else if op.RolledBack == nil || !*op.RolledBack || out["durableRebuildFlushDeclineCompleted"] != true || out["durableRebuildRollbackCompleted"] != nil {
		return false
	}
	if !matchesFailedRebuild(op, owner, id, cand) || out["rebuildVersion"] != "1" || out["phase"] != "failed" ||
		in["sourcePodUid"] != nil || in["wakeLease"] != nil || !guestID.MatchString(source) || source == cand["instanceId"] ||
		!guestID.MatchString(textField(cand, "instanceId")) || rt.VM["instanceId"] != cand["instanceId"] || in["userSlug"] != value(owner.Slug) ||
		op.CutoverCommittedAt != nil || op.SourceRuntimeRecovery != nil || op.RestoreAttempt != nil || op.RestoreRuntimeRecovery != nil ||
		op.SourceTransferExecution != nil || op.UserMigrationV2 != nil || op.SchedulerHandoff != nil || op.SchedulerHandoffLost != nil ||
		op.SchedulerHandoffReleased != nil || op.SchedulerHandoffReleasedAt != nil || op.SourceRecoveryRequestedAt != nil ||
		op.SourceRecoverySupersededBy != nil || len(op.NativeReturnSourceRecoveryReceipts) != 0 || op.StallPark != nil ||
		op.CancellationRequestedAt != nil || op.CancelledByDeletionID != nil || op.SupersededBy != nil || op.RetryRequestedAt != nil {
		return false
	}
	expected := [...]struct{ name, status string }{{"reserve-target", "done"}, {"quiesce-source", "failed"}, {"resume-source", "done"}}
	if len(op.Steps) != len(expected) || op.StartedAt == nil || *op.StartedAt <= 0 {
		return false
	}
	at := *op.StartedAt
	for i, want := range expected {
		step, _ := op.Steps[i].(map[string]any)
		if step["name"] != want.name || step["status"] != want.status || number(step["startedAt"]) != at || number(step["completedAt"]) < at {
			return false
		}
		at = number(step["completedAt"])
	}
	return at == *op.CompletedAt
}

// Account deletion cancels queued moves in the same transaction as the
// deletion claim. An unstarted candidate has no rollback receipt. Only the
// matching deletion may retire it, with all disk and assignment fences intact.
func cancelledBeforeRebuild(op platformstate.OperationRecord, owner *platformstate.PlatformUserRecord, id string, cand map[string]any) bool {
	lc := owner.AccountLifecycle
	if lc == nil || lc.DeletionID == "" || (lc.Status != "deletion_scheduled" && lc.Status != "erasing") || value(op.CancelledByDeletionID) != lc.DeletionID {
		return false
	}
	return matchesFailedRebuild(op, owner, id, cand) && op.RolledBack == nil &&
		op.LastProgressAt == nil && op.SchedulerHandoffReleased == nil && op.SchedulerHandoffReleasedAt == nil &&
		op.SourceRecoveryRequestedAt == nil && op.SourceRecoverySupersededBy == nil && len(op.NativeReturnSourceRecoveryReceipts) == 0 &&
		hasNoMoveExecution(op)
}

func candidateOwnsOwnerHome(owner *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, cand map[string]any) bool {
	if owner == nil {
		return false
	}
	if owner.Gateway != nil && owner.Gateway.GatewayID == root.GatewayID {
		return true
	}
	if c := owner.Home.Computer; c != nil && (c["gatewayId"] == root.GatewayID || rt.VM != nil && c["instanceId"] == rt.VM["instanceId"]) {
		return true
	}
	candHome := nestedMap(cand, "home")
	if candHome != nil && owner.Home.HomeDisk != nil && (candHome["id"] == owner.Home.HomeDisk["id"] || candHome["source"] == owner.Home.HomeDisk["source"]) {
		return true
	}
	return false
}

func unrelatedCandidateMigration(ctx context.Context, tx *platformstate.Store, owner *platformstate.PlatformUserRecord, gatewayID string, rt *platformstate.FleetRegistryRecord, cand map[string]any) (bool, error) {
	if owner == nil || owner.Fences.Migration == nil {
		return true, nil
	}
	opID := textField(owner.Fences.Migration, "operationId")
	if opID == "" {
		return false, nil
	}
	mig, err := tx.Journal.GetOperation(ctx, opID)
	if err != nil {
		return false, err
	}
	if mig == nil || mig.Kind != "migrate-user" || mig.Input["uid"] != owner.UID {
		return false, nil
	}
	if mig.Input["fromGatewayId"] == gatewayID || mig.Input["toGatewayId"] == gatewayID || value(mig.GatewayID) == gatewayID {
		return false, nil
	}
	if targetInst := mig.Input["targetInstanceId"]; targetInst != nil {
		if cand["instanceId"] == targetInst || (rt != nil && rt.VM != nil && rt.VM["instanceId"] == targetInst) {
			return false, nil
		}
	}
	return true, nil
}

func retirableRebuildCandidate(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, cand map[string]any, uid string) (bool, error) {
	if owner == nil || owner.UID != uid || owner.Fences.ComputerRecovery != nil || owner.Fences.RestoreFence != nil || owner.Fences.RuntimeResetPending() {
		return false, nil
	}
	unrelated, err := unrelatedCandidateMigration(ctx, tx, owner, root.GatewayID, rt, cand)
	if err != nil || !unrelated {
		return false, err
	}
	if candidateOwnsOwnerHome(owner, root, rt, cand) {
		return false, nil
	}
	empty, err := tx.Gateways.IsEmpty(ctx, root.GatewayID)
	if err != nil || !empty {
		return false, err
	}
	moved, err := tx.Journal.HasGatewayMigration(ctx, root.GatewayID)
	if err != nil {
		return false, err
	}
	if !moved {
		return true, nil
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", nil)
	if err != nil {
		return false, err
	}
	finished := func(op platformstate.OperationRecord) bool {
		if op.Output["durableRebuildFlushDeclineCompleted"] != nil || value(op.Error) == errRebuildApproval.Error() {
			return completedRebuildDecline(op, owner, root.GatewayID, cand, rt)
		}
		return completedDurableRebuildRollback(op, root.GatewayID, cand) || cancelledBeforeRebuild(op, owner, root.GatewayID, cand)
	}
	matched := false
	for _, op := range ops {
		if op.Input["toGatewayId"] != root.GatewayID && op.Input["fromGatewayId"] != root.GatewayID && value(op.GatewayID) != root.GatewayID {
			continue
		}
		if !finished(op) {
			return false, nil
		}
		matched = true
	}
	byGateway, err := tx.Journal.ListOperationsByGateway(ctx, root.GatewayID, 0)
	if err != nil {
		return false, err
	}
	for _, op := range byGateway {
		if op.Kind == "migrate-user" && !finished(op) {
			return false, nil
		}
	}
	return matched, nil
}

func rebuildCandidateExpiredOrSuperseded(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord, cand map[string]any, now int64) (bool, error) {
	if root.CreatedAt > 0 && now-root.CreatedAt >= rebuildPreparationTTL.Milliseconds() {
		return true, nil
	}
	if root.DesiredStatus != "running" || root.LiveRelease != nil {
		return false, nil
	}
	if root.DesiredRelease != 1 || root.LatestRelease != 1 {
		return true, nil
	}
	sourceID := textField(cand, "sourceGatewayId")
	if sourceID == "" || cand["sourceAssignmentEpoch"] == nil {
		return false, nil
	}
	if owner == nil || owner.Gateway == nil || owner.Gateway.GatewayID != sourceID {
		return true, nil
	}
	assigned, err := tx.Gateways.GetAssignment(ctx, sourceID, owner.UID)
	if err != nil {
		return false, err
	}
	if assigned == nil || int64(assigned.Epoch) > number(cand["sourceAssignmentEpoch"]) {
		return true, nil
	}
	if lease := owner.ActivationLease; len(lease) > 0 && root.Allocation != nil {
		if lease["leaseId"] != root.Allocation.LeaseID || number(lease["generation"]) > int64(root.Allocation.Generation) {
			return true, nil
		}
	}
	return false, nil
}

func (d *deploymentReconciler) maybeRetireRebuildCandidate(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) (bool, error) {
	if root.DesiredStatus == "retired" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
		return false, nil
	}
	initialCand, initialUID, ok := preparingRebuildCandidate(&root, rt)
	if !ok {
		return false, nil
	}
	now := d.now().UnixMilli()
	initFailure := func(store *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) (string, error) {
		if root.DesiredStatus != "running" || root.LiveRelease != nil {
			return "", nil
		}
		bundle, _, err := store.Gateways.GetVMRuntime(ctx, root.GatewayID)
		return vmhealth.RepeatedInitFailure(rt, bundle, now), err
	}
	failure, err := initFailure(d.store, &root, rt)
	if err != nil {
		return false, err
	}
	expired := failure != "" || root.CreatedAt > 0 && now-root.CreatedAt >= rebuildPreparationTTL.Milliseconds()
	if !expired && (root.DesiredStatus != "running" || root.LiveRelease != nil) {
		return false, nil
	}
	if !expired {
		var superseded bool
		err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.check-superseded", ReadOnly: true}, func(tx *platformstate.Store) error {
			owner, err := tx.Users.Get(ctx, initialUID)
			if err != nil {
				return err
			}
			superseded, err = rebuildCandidateExpiredOrSuperseded(ctx, tx, &root, owner, initialCand, now)
			return err
		})
		if err != nil || !superseded {
			return false, err
		}
	}
	claimed := false
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.expire-candidate"}, func(tx *platformstate.Store) error {
		claimed = false
		current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || current.DesiredStatus == "retired" || current.RetirementClaim != nil || current.RuntimeRestartFence != nil {
			return nil
		}
		live, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if live == nil || live.Revision != rt.Revision {
			return nil
		}
		cand, uid, ok := preparingRebuildCandidate(current, live)
		if !ok || uid != initialUID || cand["instanceId"] != initialCand["instanceId"] {
			return nil
		}
		owner, err := tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		failure, err := initFailure(tx, current, live)
		if err != nil {
			return err
		}
		if failure == "" {
			stale, err := rebuildCandidateExpiredOrSuperseded(ctx, tx, current, owner, cand, now)
			if err != nil || !stale {
				return err
			}
		}
		retirable, err := retirableRebuildCandidate(ctx, tx, current, live, owner, cand, uid)
		if err != nil || !retirable {
			return err
		}
		opID := expiredRebuildPreparationOperationID(current.GatewayID)
		prior, err := tx.Journal.GetOperation(ctx, opID)
		if err != nil {
			return err
		}
		if prior != nil {
			return nil
		}
		input := map[string]any{"uid": uid, "expiredDurableRebuildPreparation": true}
		if failure != "" {
			input["reason"] = failure
		}
		if err := adminapi.ClaimRetirement(ctx, tx, current, opID, adminapi.ExpiredRebuildPreparationActor, now, input); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return claimed, err
}

func (d *deploymentReconciler) deleteRebuildCandidateVM(ctx context.Context, r retirement, check func() error) error {
	if !r.rebuildCandidate || r.rt == nil || value(r.rt.Runtime) != "gce-vm" {
		return nil
	}
	if d.vm == nil {
		return errors.New("rebuild candidate VM client unavailable")
	}
	root, rt := r.root, r.rt
	id, uid := root.GatewayID, value(root.OwnerUID)
	ownerLabel := strings.ToLower(uid)
	gatewayLabel := strings.ToLower(id)
	cand := nestedMap(rt.VMHome, "durableRebuildCandidate")
	candidateHome := nestedMap(cand, "home")
	invalid := errors.New("rebuild candidate VM identity or disk custody changed")

	var vm *compute.VmDescription
	var err error
	if rt.VM != nil {
		name, zone, instID := textField(rt.VM, "instanceName"), textField(rt.VM, "zone"), textField(rt.VM, "instanceId")
		if name == "" || zone == "" || !guestID.MatchString(instID) {
			return invalid
		}
		vm, err = d.vm.Get(ctx, zone, name)
		if err != nil {
			return err
		}
		if vm != nil && (vm.ID != instID || vm.Name != name || vm.Zone != zone) {
			return invalid
		}
	} else if d.releaseEnvironment == "test" || d.releaseEnvironment == "prod" {
		found, listErr := d.vm.List(ctx, "", map[string]string{
			"octogee-environment": d.releaseEnvironment,
			"octogee-owner-uid":   ownerLabel,
			"purpose":             "octogee-rebuild-candidate",
			"octogee-gateway-id":  gatewayLabel,
		})
		if listErr != nil {
			return listErr
		}
		if len(found) > 1 {
			return invalid
		}
		if len(found) == 1 {
			expectedName := rebuiltComputerName(d.releaseEnvironment, uid, id)
			if found[0].Name != expectedName {
				return invalid
			}
			vm = &found[0]
		}
	}

	if vm != nil {
		if vm.Labels["purpose"] != "octogee-rebuild-candidate" ||
			vm.Labels["octogee-gateway-id"] != gatewayLabel ||
			vm.Labels["octogee-owner-uid"] != ownerLabel ||
			vm.Metadata["gateway-id"] != id ||
			vm.Metadata["octogee-owner-uid"] != uid {
			return invalid
		}
		if verifier, ok := d.vm.(diskVerifier); ok {
			disks, err := verifier.VerifiedGuestDisks(ctx, *vm, uid, id)
			if err != nil {
				return err
			}
			if disks.Home["id"] == nil || disks.Home["source"] == nil {
				return invalid
			}
			if r.user != nil && r.user.Home.HomeDisk != nil && (disks.Home["id"] == r.user.Home.HomeDisk["id"] || disks.Home["source"] == r.user.Home.HomeDisk["source"]) {
				return invalid
			}
			if candidateHome != nil && (disks.Home["id"] != candidateHome["id"] || disks.Home["source"] != candidateHome["source"]) {
				return invalid
			}
			candidateHome = disks.Home
		}
		if err := check(); err != nil {
			return err
		}
		if err := d.vm.Delete(ctx, vm.Zone, vm.Name); err != nil {
			return err
		}
		after, err := d.vm.Get(ctx, vm.Zone, vm.Name)
		if err != nil {
			return err
		}
		if after != nil {
			return errors.New("rebuild candidate VM still present after deletion")
		}
	}

	if candidateHome != nil {
		if r.user != nil && r.user.Home.HomeDisk != nil && (candidateHome["id"] == r.user.Home.HomeDisk["id"] || candidateHome["source"] == r.user.Home.HomeDisk["source"]) {
			return invalid
		}
		eraser, ok := d.vm.(retiredHomeEraser)
		if !ok {
			return errors.New("rebuild candidate home disk erasure unavailable")
		}
		if err := eraser.EraseDetachedOwnerHome(ctx, candidateHome, uid, check); err != nil {
			return err
		}
	}
	return nil
}
