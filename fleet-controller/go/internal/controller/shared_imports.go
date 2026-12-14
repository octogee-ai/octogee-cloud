package controller

import (
	"context"
	"errors"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

var errImportPending = errors.New("Shared import pin lacks a completed handoff")

// A successful restore leaves a long-lived eviction pin. During a serial
// drain keep that pin in place, and prove it belongs to a previous owner on
// this exact recipient. An active transfer never counts as a completed import.
func (d *deploymentReconciler) checkCompletedImports(ctx context.Context, id, pod string, rows []platformstate.GatewayAssignment, pins []string, incoming string) error {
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
			if !ok || a.Source != "migrate-user" || a.Epoch < 1 || value(a.UpdatedByOperationID) == "" || owners[a.UID] {
				return errImportPending
			}
			owners[a.UID] = true
			op, err := tx.Journal.GetOperation(ctx, *a.UpdatedByOperationID)
			if err != nil {
				return err
			}
			if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || op.CompletedAt == nil || op.CutoverCommittedAt == nil || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || op.Output["sharedRebuildVersion"] != "1" || op.Output["phase"] != "complete" {
				return errImportPending
			}
			i, r := op.Input, op.RestoreAttempt
			if i["uid"] != a.UID || i["userSlug"] != slug || i["toGatewayId"] != id || i["durableRebuild"] != true || nestedMap(i, "plannedSharedRestore")["targetPodUid"] != pod || number(i["expectedSourceEpoch"]) != int64(a.Epoch-1) {
				return errImportPending
			}
			receipt := nestedMap(r, "freshRuntimeStoreReceipt")
			if r["operationId"] != op.ID || r["phase"] != "acknowledged" || r["gatewayId"] != id || r["uid"] != a.UID || number(r["assignmentEpoch"]) != int64(a.Epoch) || receipt["podUid"] != pod || number(receipt["boundAt"]) <= 0 {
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
