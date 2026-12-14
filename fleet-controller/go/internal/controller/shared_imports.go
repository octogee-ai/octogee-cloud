package controller

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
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
		if id == "" || pod == "" || incoming == "" || len(current) != len(rows) || len(pins) == 0 {
			return errImportPending
		}
		revisions := map[string]string{}
		for _, a := range rows {
			revisions[a.UID] = a.Revision
		}
		bySlug := map[string]platformstate.GatewayAssignment{}
		for _, a := range current {
			if a.State != "serving" || a.GatewayID != id || a.UID == incoming || a.Revision == "" || a.Revision != revisions[a.UID] || a.Slug == "" || bySlug[a.Slug].UID != "" {
				return errImportPending
			}
			bySlug[a.Slug] = a
		}
		owners := map[string]bool{}
		for _, slug := range pins {
			a, ok := bySlug[slug]
			if !ok || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || owners[a.UID] {
				return errImportPending
			}
			owners[a.UID] = true
			// A live cutover records the assignment at the exact commit time.
			// Older writers omit updatedByOperationId. The automatic move ID
			// is deterministic for the prior epoch and this specific pair.
			prior := platformstate.GatewayAssignment{UID: a.UID, Slug: slug, GatewayID: from, Epoch: a.Epoch - 1}
			liveID := adminapi.SharedDrainMove(prior, id, 0).ID
			opID := liveID
			if a.UpdatedByOperationID != nil {
				opID = *a.UpdatedByOperationID
			}
			op, err := tx.Journal.GetOperation(ctx, opID)
			if err != nil {
				return err
			}
			if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || op.CompletedAt == nil || op.CutoverCommittedAt == nil || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil {
				return errImportPending
			}
			if op.Output["sharedMoveVersion"] == "1" {
				if op.ID != liveID || !completedLiveImport(*op, a, from, pod) {
					return errImportPending
				}
				transfer, err := tx.ScheduleTransfers.Get(ctx, a.UID, "mig-"+op.ID)
				if err != nil {
					return err
				}
				if transfer == nil || transfer.Slug != slug || transfer.SourceGatewayID != from || transfer.TargetGatewayID != id || transfer.RestoredTo != id || transfer.RestoredAt <= 0 || len(transfer.RestoreFailures) != 0 {
					return errImportPending
				}
			} else if !completedRebuildImport(*op, a, pod) {
				return errImportPending
			}
			u, err := tx.Users.Get(ctx, a.UID)
			if err != nil {
				return err
			}
			if u == nil || u.Gateway == nil || u.Gateway.GatewayID != id || value(u.Slug) != slug || u.Fences.Migration != nil || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil {
				return errImportPending
			}
		}
		ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"running", "pending"})
		if err != nil {
			return err
		}
		for _, op := range ops {
			if owners[value(op.InputUID)] || owners[textField(op.Input, "uid")] || op.Status == "running" && (value(op.GatewayID) == id || op.Input["fromGatewayId"] == id || op.Input["toGatewayId"] == id || op.Input["gatewayId"] == id) {
				return errImportPending
			}
		}
		tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running", "pending"})
		if err != nil {
			return err
		}
		for _, task := range tasks {
			if task.SourceGatewayID == id || task.TargetGatewayID == id || owners[bySlug[task.Slug].UID] {
				return errImportPending
			}
		}
		return nil
	})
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
