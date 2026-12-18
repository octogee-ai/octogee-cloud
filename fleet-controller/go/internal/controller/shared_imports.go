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

func (d *deploymentReconciler) checkConcurrentSourceQuiescing(ctx context.Context, from, to, sourcePod string, rows []platformstate.GatewayAssignment, incoming string) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.confirm-concurrent-shared-source"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.ListAssignments(ctx, from, 0)
		if err != nil {
			return err
		}
		if len(current) != len(rows) {
			return errors.New("shared migration endpoint not settled")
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
				return errors.New("shared migration endpoint not settled")
			}
			if a.State == "serving" {
				continue
			}
			if a.State != "quiescing" || a.UID == incoming || a.UpdatedByOperationID == nil {
				return errors.New("shared migration endpoint not settled")
			}
			peer, ok := running[*a.UpdatedByOperationID]
			if !ok {
				return errors.New("shared migration endpoint not settled")
			}
			uid, slug, valid := concurrentPeerSharedDrain(peer, from, to, "", incoming)
			if !valid || uid != a.UID || slug != a.Slug {
				return errors.New("shared migration endpoint not settled")
			}
			if peer.Input["durableRebuild"] == true {
				if sourcePod != "" && peer.Input["sourcePodUid"] != sourcePod {
					return errors.New("shared migration endpoint not settled")
				}
			} else if sp := textField(peer.Output, "sourcePodUid"); sourcePod != "" && sp != "" && sp != sourcePod {
				return errors.New("shared migration endpoint not settled")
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

// For a Builder move there is no common drain source. Each peer must name
// its own completed operation, including the exact original source and epoch.
func confirmImportPins(ctx context.Context, tx *platformstate.Store, id, pod string, current []platformstate.GatewayAssignment, pins []string, from, incoming string, departure *migration.MoveState) error {
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return err
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return err
	}
	allowConcurrentDrain := departure == nil && from != "" && incoming != ""
	activePeersByUID := map[string]platformstate.OperationRecord{}
	activePeersBySlug := map[string]platformstate.OperationRecord{}
	activePeerOpIDs := map[string]bool{}
	activeLiveTaskBySlug := map[string]bool{}
	if allowConcurrentDrain {
		for _, op := range ops {
			uid, slug, ok := concurrentPeerSharedDrain(op, from, id, pod, incoming)
			if !ok {
				continue
			}
			if _, dupUID := activePeersByUID[uid]; dupUID {
				return errImportPending
			}
			if _, dupSlug := activePeersBySlug[slug]; dupSlug {
				return errImportPending
			}
			activePeersByUID[uid] = op
			activePeersBySlug[slug] = op
			activePeerOpIDs[op.ID] = true
		}
		for _, task := range tasks {
			if task.SourceGatewayID == from && task.TargetGatewayID == id {
				if peer, ok := activePeersBySlug[task.Slug]; ok && peer.Input["durableRebuild"] == nil && task.MigrationID == "mig-"+peer.ID {
					activeLiveTaskBySlug[task.Slug] = true
				}
			}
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
			if !allowConcurrentDrain || !ok || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || value(a.UpdatedByOperationID) != peer.ID || textField(peer.Input, "userSlug") != a.Slug {
				return errImportPending
			}
		default:
			return errImportPending
		}
		bySlug[a.Slug] = a
	}
	owners := map[string]bool{}
	seenPins := map[string]bool{}
	for _, slug := range pins {
		if slug == "" || seenPins[slug] {
			return errImportPending
		}
		seenPins[slug] = true
		a, ok := bySlug[slug]
		if allowConcurrentDrain {
			if peer, active := activePeersBySlug[slug]; active {
				if !ok {
					if peer.Input["durableRebuild"] == nil && activeLiveTaskBySlug[slug] {
						continue
					}
					return errImportPending
				}
				if a.UID == textField(peer.Input, "uid") && value(a.UpdatedByOperationID) == peer.ID && a.Source == "migrate-user" && a.Epoch >= 1 && a.SharedSurgeForwardRecovery == nil &&
					(a.State == "migrating" || a.State == "serving" && peer.CutoverCommittedAt != nil) {
					continue
				}
				return errImportPending
			}
		}
		if !ok || a.State != "serving" || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || owners[a.UID] {
			return errImportPending
		}
		owners[a.UID] = true
		// Preserve the existing single-owner proof, including Builder
		// returns that do not carry an automatic drain operation ID.
		// Mixed pin sets must also prove every linked drain receipt.
		if departure != nil && a.UID == departure.Request.UID && (len(pins) == 1 || a.UpdatedByOperationID == nil) {
			continue
		}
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
		if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || op.CompletedAt == nil || op.CutoverCommittedAt == nil || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil {
			return errImportPending
		}
		if op.Output["sharedMoveVersion"] == "1" {
			if from == "" {
				prior.GatewayID = textField(op.Input, "fromGatewayId")
			}
			if op.ID != adminapi.SharedDrainMove(prior, id, 0).ID || !completedLiveImport(*op, a, prior.GatewayID, pod) {
				return errImportPending
			}
			transfer, err := tx.ScheduleTransfers.Get(ctx, a.UID, "mig-"+op.ID)
			if err != nil {
				return err
			}
			if transfer == nil || transfer.Slug != slug || transfer.SourceGatewayID != prior.GatewayID || transfer.TargetGatewayID != id || transfer.RestoredTo != id || transfer.RestoredAt <= 0 || len(transfer.RestoreFailures) != 0 {
				return errImportPending
			}
		} else if !completedRebuildImport(*op, a, pod) {
			return errImportPending
		}
		u, err := tx.Users.Get(ctx, a.UID)
		if err != nil {
			return err
		}
		if u == nil || u.Gateway == nil || u.Gateway.GatewayID != id || value(u.Slug) != slug || u.Fences.Migration != nil || u.Fences.RestoreFence != nil {
			return errImportPending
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
		if allowConcurrentDrain && !touchesOwner && activePeerOpIDs[op.ID] {
			continue
		}
		if departure != nil && (op.ID == departure.Operation.ID || queuedOtherBuilder(ctx, tx, op, *departure)) {
			continue
		}
		return errImportPending
	}
	for _, task := range tasks {
		if owners[bySlug[task.Slug].UID] {
			return errImportPending
		}
		if task.SourceGatewayID == id || task.TargetGatewayID == id {
			if allowConcurrentDrain && task.SourceGatewayID == from && task.TargetGatewayID == id {
				if peer, ok := activePeersBySlug[task.Slug]; ok && peer.Input["durableRebuild"] == nil && task.MigrationID == "mig-"+peer.ID {
					continue
				}
			}
			return errImportPending
		}
	}
	return nil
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

func completedRebuildImport(op platformstate.OperationRecord, a platformstate.GatewayAssignment, pod string) bool {
	i, r := op.Input, op.RestoreAttempt
	receipt := nestedMap(r, "freshRuntimeStoreReceipt")
	return value(a.UpdatedByOperationID) == op.ID && op.Output["sharedRebuildVersion"] == "1" && op.Output["phase"] == "complete" &&
		i["uid"] == a.UID && i["userSlug"] == a.Slug && i["toGatewayId"] == a.GatewayID && i["durableRebuild"] == true && nestedMap(i, "plannedSharedRestore")["targetPodUid"] == pod && number(i["expectedSourceEpoch"]) == int64(a.Epoch-1) &&
		r["operationId"] == op.ID && r["phase"] == "acknowledged" && r["gatewayId"] == a.GatewayID && r["uid"] == a.UID && number(r["assignmentEpoch"]) == int64(a.Epoch) && receipt["podUid"] == pod && number(receipt["boundAt"]) > 0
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
