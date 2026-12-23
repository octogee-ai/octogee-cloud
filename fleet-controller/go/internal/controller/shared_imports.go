package controller

import (
	"context"
	"errors"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

var errImportPending = errors.New("Shared import pin lacks a completed handoff")

// A successful restore leaves a long-lived eviction pin. During a serial
// drain keep that pin in place, and prove it belongs to a previous owner on
// this exact recipient. An active transfer never counts as a completed import.
func (d *deploymentReconciler) checkCompletedImports(ctx context.Context, id, pod string, rows []platformstate.GatewayAssignment, pins []string, incoming, from string) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.confirm-completed-shared-imports"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.ListAssignments(ctx, id, 0)
		if err != nil {
			return err
		}
		hasMigrating := slices.ContainsFunc(current, func(a platformstate.GatewayAssignment) bool { return a.State == "migrating" })
		if id == "" || pod == "" || incoming == "" || len(current) != len(rows) || len(pins) == 0 && !(from != "" && hasMigrating) {
			return errImportPending
		}
		revisions := map[string]string{}
		for _, a := range rows {
			revisions[a.UID] = a.Revision
		}
		for _, a := range current {
			if a.UID == incoming || a.Revision != revisions[a.UID] {
				return errImportPending
			}
		}
		return confirmImportPins(ctx, tx, id, pod, current, pins, from, incoming, nil)
	})
}

func concurrentPeerSourcePodMatches(op platformstate.OperationRecord, sourcePod string) bool {
	if op.Input["durableRebuild"] == true {
		return sourcePod == "" || op.Input["sourcePodUid"] == sourcePod
	}
	sp := textField(op.Output, "sourcePodUid")
	return sourcePod == "" || sp == "" || sp == sourcePod
}

func (d *deploymentReconciler) checkConcurrentSourceQuiescing(ctx context.Context, from, to, sourcePod string, rows []platformstate.GatewayAssignment, incoming string) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.confirm-concurrent-shared-source"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.ListAssignments(ctx, from, 0)
		if err != nil {
			return err
		}
		if len(current) != len(rows) {
			return errSharedEndpointNotSettled
		}
		revisions := map[string]string{}
		for _, a := range rows {
			revisions[a.UID] = a.Revision
		}
		ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"running"})
		if err != nil {
			return err
		}
		running := map[string]platformstate.OperationRecord{}
		for _, op := range ops {
			running[op.ID] = op
		}
		for _, a := range current {
			if a.Revision != revisions[a.UID] {
				return errSharedEndpointNotSettled
			}
			if a.State == "serving" {
				continue
			}
			if a.State != "quiescing" || a.UID == incoming || a.UpdatedByOperationID == nil {
				return errSharedEndpointNotSettled
			}
			peer, ok := running[*a.UpdatedByOperationID]
			if !ok {
				return errSharedEndpointNotSettled
			}
			uid, slug, valid := concurrentPeerSharedDrain(peer, from, to, "", incoming)
			if !valid || uid != a.UID || slug != a.Slug || !concurrentPeerSourcePodMatches(peer, sourcePod) {
				return errSharedEndpointNotSettled
			}
		}
		return nil
	})
}

func concurrentPeerSharedDrain(op platformstate.OperationRecord, from, id, pod, incoming string) (string, string, bool) {
	if op.Kind != "migrate-user" || op.Status != "running" ||
		value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" ||
		op.Input["source"] != "continuous-placement-policy" || op.Input["durableRecovery"] != nil ||
		op.Input["fromGatewayId"] != from || op.Input["toGatewayId"] != id ||
		op.RolledBack != nil && *op.RolledBack {
		return "", "", false
	}
	uid, slug := textField(op.Input, "uid"), textField(op.Input, "userSlug")
	if uid == "" || slug == "" || uid == incoming || op.InputUID != nil && *op.InputUID != uid {
		return "", "", false
	}
	switch op.Input["durableRebuild"] {
	case true:
		targetPod := textField(nestedMap(op.Input, "plannedSharedRestore"), "targetPodUid")
		if op.Output["sharedRebuildVersion"] != "1" || targetPod == "" || pod != "" && targetPod != pod || op.SourceRuntimeRecovery["sharedSourceRollback"] != nil {
			return "", "", false
		}
	case nil:
		if target := nestedMap(op.Output, "targetEndpoint"); pod != "" && target["uid"] != nil && target["uid"] != pod {
			return "", "", false
		}
	default:
		return "", "", false
	}
	return uid, slug, true
}

func collectConcurrentPeers(ops []platformstate.OperationRecord, from, to, targetPod, sourcePod, excludeUID string) (byUID, bySlug map[string]platformstate.OperationRecord, byOpID map[string]bool, ok bool) {
	byUID = map[string]platformstate.OperationRecord{}
	bySlug = map[string]platformstate.OperationRecord{}
	byOpID = map[string]bool{}
	for _, op := range ops {
		uid, slug, valid := concurrentPeerSharedDrain(op, from, to, targetPod, excludeUID)
		if !valid || !concurrentPeerSourcePodMatches(op, sourcePod) {
			continue
		}
		if _, dupUID := byUID[uid]; dupUID {
			return nil, nil, nil, false
		}
		if _, dupSlug := bySlug[slug]; dupSlug {
			return nil, nil, nil, false
		}
		byUID[uid] = op
		bySlug[slug] = op
		byOpID[op.ID] = true
	}
	return byUID, bySlug, byOpID, true
}

func finalImportAttempted(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, slug, from, to string) (bool, error) {
	task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+op.ID, "final"))
	if err != nil || task == nil {
		return false, err
	}
	return task.MigrationID == "mig-"+op.ID && task.Slug == slug && task.SourceGatewayID == from && task.TargetGatewayID == to && task.Attempt > 0, nil
}

// For a Builder move or Shared-to-Shared departure there is no common drain
// source for existing pins. Each peer must name its own completed operation,
// including the exact original source and epoch.
func confirmImportPins(ctx context.Context, tx *platformstate.Store, id, pod string, current []platformstate.GatewayAssignment, pins []string, from, incoming string, departure *migration.MoveState) error {
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return err
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return err
	}
	allowConcurrentTarget := departure == nil && from != "" && incoming != ""
	allowConcurrentSource := departure != nil && departure.Request.BuilderLease == "" && departure.Request.ReturnLease == "" &&
		departure.Source.GatewayClass == "shared" && departure.Target.GatewayClass == "shared" && automaticSharedPolicy(*departure)
	activePeersByUID := map[string]platformstate.OperationRecord{}
	activePeersBySlug := map[string]platformstate.OperationRecord{}
	activePeerOpIDs := map[string]bool{}
	activeLiveTaskBySlug := map[string]bool{}
	if allowConcurrentTarget {
		var valid bool
		activePeersByUID, activePeersBySlug, activePeerOpIDs, valid = collectConcurrentPeers(ops, from, id, pod, "", incoming)
		if !valid {
			return errImportPending
		}
		for _, task := range tasks {
			if task.SourceGatewayID == from && task.TargetGatewayID == id {
				if peer, ok := activePeersBySlug[task.Slug]; ok && peer.Input["durableRebuild"] == nil && task.MigrationID == "mig-"+peer.ID {
					activeLiveTaskBySlug[task.Slug] = true
				}
			}
		}
	}
	sourcePeersByUID := map[string]platformstate.OperationRecord{}
	sourcePeersBySlug := map[string]platformstate.OperationRecord{}
	sourcePeerOpIDs := map[string]bool{}
	if allowConcurrentSource {
		var valid bool
		sourcePeersByUID, sourcePeersBySlug, sourcePeerOpIDs, valid = collectConcurrentPeers(ops, departure.Request.From, departure.Request.To, "", pod, departure.Request.UID)
		if !valid {
			return errImportPending
		}
	}
	bySlug := map[string]platformstate.GatewayAssignment{}
	for _, a := range current {
		if a.GatewayID != id || a.UID == "" || a.Revision == "" || a.Slug == "" || bySlug[a.Slug].UID != "" {
			return errImportPending
		}
		switch a.State {
		case "serving":
		case "migrating":
			peer, ok := activePeersByUID[a.UID]
			if !allowConcurrentTarget || !ok || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || value(a.UpdatedByOperationID) != peer.ID || textField(peer.Input, "userSlug") != a.Slug {
				return errImportPending
			}
		case "quiescing":
			peer, ok := sourcePeersByUID[a.UID]
			if !allowConcurrentSource || !ok || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != peer.ID || textField(peer.Input, "userSlug") != a.Slug {
				return errImportPending
			}
		default:
			return errImportPending
		}
		bySlug[a.Slug] = a
	}
	owners := map[string]bool{}
	seenPins := map[string]bool{}
	betweenAttempts := ""
	for _, slug := range pins {
		if slug == "" || seenPins[slug] {
			return errImportPending
		}
		seenPins[slug] = true
		a, ok := bySlug[slug]
		if allowConcurrentTarget {
			if peer, active := activePeersBySlug[slug]; active {
				if !ok {
					if peer.Input["durableRebuild"] != nil {
						return errImportPending
					}
					if !activeLiveTaskBySlug[slug] {
						attempted, err := finalImportAttempted(ctx, tx, peer, slug, from, id)
						if err != nil {
							return err
						}
						if !attempted || betweenAttempts != "" {
							return errImportPending
						}
						betweenAttempts = slug
					}
					continue
				}
				if a.UID == textField(peer.Input, "uid") && value(a.UpdatedByOperationID) == peer.ID && a.Source == "migrate-user" && a.Epoch >= 1 && a.SharedSurgeForwardRecovery == nil &&
					(a.State == "migrating" || a.State == "serving" && peer.CutoverCommittedAt != nil) {
					continue
				}
				return errImportPending
			}
		}
		_, quiescingPeer := sourcePeersByUID[a.UID]
		if !ok || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || owners[a.UID] ||
			a.State != "serving" && !(allowConcurrentSource && a.State == "quiescing" && quiescingPeer) {
			return errImportPending
		}
		owners[a.UID] = true
		// Preserve the existing single-owner proof for Builder moves and
		// legacy returns without an automatic drain operation ID. Mixed pin
		// sets and shared drains with linked receipts must prove every receipt.
		if departure != nil && a.UID == departure.Request.UID && (a.UpdatedByOperationID == nil || len(pins) == 1 && !allowConcurrentSource) {
			continue
		}
		if a.State == "quiescing" {
			ok, err := confirmQuiescingPeerImport(ctx, tx, a, id, pod)
			if err != nil {
				return err
			}
			if !ok {
				return errImportPending
			}
		} else {
			// A live cutover records the assignment at the exact commit time.
			// Older writers omit updatedByOperationId. The automatic move ID
			// is deterministic for the prior epoch and this specific pair.
			prior := platformstate.GatewayAssignment{UID: a.UID, Slug: slug, GatewayID: from, Epoch: a.Epoch - 1}
			opID := value(a.UpdatedByOperationID)
			if a.UpdatedByOperationID == nil && from != "" {
				opID = adminapi.SharedDrainMove(prior, id, 0).ID
			}
			if opID == "" {
				return errImportPending
			}
			op, err := tx.Journal.GetOperation(ctx, opID)
			if err != nil {
				return err
			}
			if op == nil {
				return errImportPending
			}
			ok, err := completedPinImport(ctx, tx, *op, a, id, pod, from, true)
			if err != nil {
				return err
			}
			if !ok {
				return errImportPending
			}
		}
		u, err := tx.Users.Get(ctx, a.UID)
		if err != nil {
			return err
		}
		if u == nil || u.Gateway == nil || u.Gateway.GatewayID != id || value(u.Slug) != slug || u.Fences.RestoreFence != nil {
			return errImportPending
		}
		if u.Fences.Migration != nil {
			peer, active := sourcePeersByUID[a.UID]
			ownRetry := departure != nil && a.UID == departure.Request.UID && departure.QueuedRetry && u.Fences.Migration["operationId"] == departure.Operation.ID
			if !ownRetry && (!allowConcurrentSource || !active || u.Fences.Migration["operationId"] != peer.ID) {
				return errImportPending
			}
		}
	}
	if departure != nil {
		owners[departure.Request.UID] = true
	}
	for _, op := range ops {
		touchesGateway := value(op.GatewayID) == id || op.Input["fromGatewayId"] == id || op.Input["toGatewayId"] == id || op.Input["gatewayId"] == id
		touchesOwner := owners[value(op.InputUID)] || owners[textField(op.Input, "uid")]
		if !touchesOwner && (!touchesGateway || departure == nil && op.Status != "running") {
			continue
		}
		if allowConcurrentTarget && !touchesOwner && activePeerOpIDs[op.ID] {
			continue
		}
		if allowConcurrentSource && sourcePeerOpIDs[op.ID] {
			continue
		}
		if departure != nil && (op.ID == departure.Operation.ID || queuedOtherBuilder(ctx, tx, op, *departure) || queuedOtherSharedDrain(ctx, tx, op, *departure)) {
			continue
		}
		return errImportPending
	}
	for _, task := range tasks {
		if task.SourceGatewayID == id || task.TargetGatewayID == id {
			if allowConcurrentTarget && task.SourceGatewayID == from && task.TargetGatewayID == id {
				if peer, ok := activePeersBySlug[task.Slug]; ok && peer.Input["durableRebuild"] == nil && task.MigrationID == "mig-"+peer.ID {
					continue
				}
			}
			if allowConcurrentSource && task.SourceGatewayID == id && task.TargetGatewayID == departure.Request.To {
				if peer, ok := sourcePeersBySlug[task.Slug]; ok && peer.Input["durableRebuild"] == nil && task.MigrationID == "mig-"+peer.ID {
					continue
				}
			}
			return errImportPending
		}
		if owners[bySlug[task.Slug].UID] {
			return errImportPending
		}
	}
	return nil
}

func confirmQuiescingPeerImport(ctx context.Context, tx *platformstate.Store, a platformstate.GatewayAssignment, id, pod string) (bool, error) {
	history, err := tx.Journal.ListOperationsForUID(ctx, a.UID, "migrate-user", []string{"succeeded"})
	if err != nil {
		return false, err
	}
	for _, op := range history {
		if op.CutoverCommittedAt == nil || *op.CutoverCommittedAt < a.CreatedAt || textField(op.Input, "toGatewayId") != id {
			continue
		}
		// Live cutover and diskless return create the target assignment at cutover
		// time; durable rebuild creates the migrating assignment at holding time.
		if op.Output["sharedRebuildVersion"] != "1" && *op.CutoverCommittedAt != a.CreatedAt {
			continue
		}
		ok, err := completedPinImport(ctx, tx, op, a, id, pod, "", false)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func completedPinImport(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, a platformstate.GatewayAssignment, id, pod, from string, matchUpdatedBy bool) (bool, error) {
	if op.Kind != "migrate-user" || op.Status != "succeeded" || op.CompletedAt == nil || op.CutoverCommittedAt == nil || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil {
		return false, nil
	}
	switch op.Output["sharedMoveVersion"] {
	case "1":
		prior := platformstate.GatewayAssignment{UID: a.UID, Slug: a.Slug, GatewayID: from, Epoch: a.Epoch - 1}
		if from == "" {
			prior.GatewayID = textField(op.Input, "fromGatewayId")
		}
		if op.ID != adminapi.SharedDrainMove(prior, id, 0).ID || !completedLiveImport(op, a, prior.GatewayID, pod) {
			return false, nil
		}
		transfer, err := tx.ScheduleTransfers.Get(ctx, a.UID, "mig-"+op.ID)
		if err != nil {
			return false, err
		}
		if transfer == nil || transfer.Slug != a.Slug || transfer.SourceGatewayID != prior.GatewayID || transfer.TargetGatewayID != id || transfer.RestoredTo != id || transfer.RestoredAt <= 0 || len(transfer.RestoreFailures) != 0 {
			return false, nil
		}
		return true, nil
	default:
		if op.Output["disklessReturnVersion"] == "1" {
			return completedDisklessReturnImport(op, a, pod, matchUpdatedBy), nil
		}
		return completedRebuildImportForOp(op, a, pod, matchUpdatedBy), nil
	}
}

// An untouched activation for a different tenant of the same Shared pod
// holds no transfer. Recheck its ownership and lease before treating it as queued.
func queuedOtherBuilder(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, departing migration.MoveState) bool {
	if op.Kind != "migrate-user" || !untouchedMigration(op) || (op.Input["source"] != "builder-activation-lease" && !untouchedOperatorMove(op)) ||
		op.Input["fromGatewayId"] != departing.Request.From || op.Input["uid"] == departing.Request.UID || op.Input["toGatewayId"] == departing.Request.To ||
		len(op.Progress) != 0 || op.StallPark != nil || op.CancelledByDeletionID != nil || op.RetryRequestedAt != nil || op.RestoreRuntimeRecovery != nil || op.MigrationCancellationDeferred() {
		return false
	}
	other, err := migration.ReadMove(ctx, tx, op)
	return err == nil && !other.QueuedRetry && other.Request.BuilderLease != "" && other.Assignment.State == "serving" && other.User.Fences.Migration == nil
}

// An untouched automatic Shared-to-Shared drain for another tenant on the same
// source gateway holds no transfer yet. When departing to a Shared target,
// require the same Shared target gateway; when activating a Builder, allow
// queued Shared drains targeting any Shared gateway.
func queuedOtherSharedDrain(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, departing migration.MoveState) bool {
	if op.Kind != "migrate-user" || !untouchedMigration(op) ||
		op.Input["fromGatewayId"] != departing.Request.From || op.Input["uid"] == departing.Request.UID ||
		len(op.Progress) != 0 || op.StallPark != nil || op.CancelledByDeletionID != nil || op.RetryRequestedAt != nil || op.RestoreRuntimeRecovery != nil || op.MigrationCancellationDeferred() {
		return false
	}
	if departing.Request.BuilderLease == "" && op.Input["toGatewayId"] != departing.Request.To {
		return false
	}
	other, err := migration.ReadMove(ctx, tx, op)
	return err == nil && !other.QueuedRetry && automaticSharedPolicy(other) && other.Assignment.State == "serving" && other.User.Fences.Migration == nil
}

func restoreAttemptEnvelopeMatches(op platformstate.OperationRecord, a platformstate.GatewayAssignment, matchUpdatedBy bool) bool {
	i, r := op.Input, op.RestoreAttempt
	return (!matchUpdatedBy || value(a.UpdatedByOperationID) == op.ID) &&
		i["uid"] == a.UID && i["userSlug"] == a.Slug && i["toGatewayId"] == a.GatewayID &&
		r["operationId"] == op.ID && r["phase"] == "acknowledged" && r["gatewayId"] == a.GatewayID && r["uid"] == a.UID &&
		number(r["assignmentEpoch"]) == int64(a.Epoch)
}

func freshRestoreReceiptMatches(op platformstate.OperationRecord, a platformstate.GatewayAssignment, pod string, matchUpdatedBy bool) bool {
	receipt := nestedMap(op.RestoreAttempt, "freshRuntimeStoreReceipt")
	return restoreAttemptEnvelopeMatches(op, a, matchUpdatedBy) &&
		receipt["podUid"] == pod && number(receipt["boundAt"]) > 0
}

func completedRebuildImport(op platformstate.OperationRecord, a platformstate.GatewayAssignment, pod string) bool {
	return completedRebuildImportForOp(op, a, pod, true)
}

func completedRebuildImportForOp(op platformstate.OperationRecord, a platformstate.GatewayAssignment, pod string, matchUpdatedBy bool) bool {
	i := op.Input
	return freshRestoreReceiptMatches(op, a, pod, matchUpdatedBy) &&
		op.Output["sharedRebuildVersion"] == "1" && op.Output["phase"] == "complete" &&
		i["durableRebuild"] == true && nestedMap(i, "plannedSharedRestore")["targetPodUid"] == pod &&
		number(i["expectedSourceEpoch"]) == int64(a.Epoch-1)
}

func completedDisklessReturnImport(op platformstate.OperationRecord, a platformstate.GatewayAssignment, pod string, matchUpdatedBy bool) bool {
	r := op.RestoreAttempt
	if !restoreAttemptEnvelopeMatches(op, a, matchUpdatedBy) ||
		op.Output["disklessReturnVersion"] != "1" || op.Output["phase"] != "complete" ||
		op.Output["targetPodUid"] != pod || op.Input["durableRecovery"] != true {
		return false
	}
	if r["freshRuntimeStores"] == true {
		return freshRestoreReceiptMatches(op, a, pod, matchUpdatedBy)
	}
	return r["freshRuntimeStores"] == nil && r["freshRuntimeStoreReceipt"] == nil
}

func completedLiveImport(op platformstate.OperationRecord, a platformstate.GatewayAssignment, from, pod string) bool {
	i, h := op.Input, op.SchedulerHandoff
	recovery := nestedMap(h, "forwardRecovery")
	target := nestedMap(op.Output, "targetEndpoint")
	return from != "" && from != a.GatewayID && value(op.Origin) == "automatic" && value(op.CreatedBy) == "glm-controller-placement-policy" &&
		i["source"] == "continuous-placement-policy" && i["durableRebuild"] == nil && i["durableRecovery"] == nil &&
		i["uid"] == a.UID && i["userSlug"] == a.Slug && i["fromGatewayId"] == from && i["toGatewayId"] == a.GatewayID &&
		op.RolledBack != nil && !*op.RolledBack && op.CutoverCommittedAt != nil && *op.CutoverCommittedAt == a.CreatedAt &&
		h["scheduleTransfer"] == true && h["uid"] == a.UID && h["slug"] == a.Slug && h["fromGatewayId"] == from && h["toGatewayId"] == a.GatewayID &&
		recovery["phase"] == "source-flushed" && number(recovery["schemaVersion"]) == 1 && number(recovery["sourceEpoch"]) == int64(a.Epoch-1) &&
		target["uid"] == pod && target["ready"] == true && target["terminating"] == false && target["crashLooping"] == false && target["gatewayContainerRunning"] == true
}
