package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// Terminalize only an interrupted, committed activation whose *claimed*
// writer has been positively excluded. The assignment, transfer and durable
// checkpoints remain intact for independent recovery admission.
func (d *deploymentReconciler) finishExcludedActivation(ctx context.Context, expected platformstate.OperationRecord, cause error) error {
	if expected.Status != "running" || expected.CutoverCommittedAt == nil || expected.Input["source"] != "builder-activation-lease" || expected.Output["disklessWriter"] == nil || expected.Output["targetPodUid"] == nil {
		return cause
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.excluded-activation"}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, expected.ID)
		if err != nil {
			return err
		}
		if op == nil || op.Revision != expected.Revision || op.Kind != "migrate-user" || op.Status != "running" || value(op.Origin) != "automatic" ||
			op.StartedAt == nil || *op.StartedAt <= 0 || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt < *op.StartedAt ||
			op.CompletedAt != nil || op.CancellationRequestedAt != nil || op.SupersededBy != nil ||
			op.SchedulerHandoffLost != nil || op.SchedulerHandoffReleased == nil || *op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt != nil ||
			op.SourceTransferExecution != nil || op.SourceRuntimeRecovery != nil || op.UserMigrationV2 != nil || op.RestoreAttempt != nil || len(op.Steps) == 0 {
			return cause
		}
		uid, slug := textField(op.Input, "uid"), textField(op.Input, "userSlug")
		from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
		if uid == "" || uid != value(op.InputUID) || slug == "" || to == "" || to != value(op.GatewayID) || from == "" || from == to ||
			op.Input["source"] != "builder-activation-lease" || op.Output["sharedMoveVersion"] != "1" || op.Input["durableRecovery"] != nil {
			return cause
		}
		root, err := tx.Gateways.GetRoot(ctx, to)
		if err != nil {
			return err
		}
		now := d.now().UnixMilli()
		if root == nil || root.Allocation == nil || root.DesiredStatus != "running" ||
			!adminapi.DisklessWriterExcluded(root, now) || number(nestedMap(root.EphemeralWriter, "exclusion")["at"]) < *op.CutoverCommittedAt {
			return cause
		}
		u, err := tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		// Use the same ownership constraints as admission for the subsequent return.
		gen := root.Allocation.Generation
		recovery := adminapi.PlacementMove{UID: uid, Slug: slug, From: to, To: from, ID: fmt.Sprintf("builder-return-%s-g%d", to, gen), Source: "builder-activation-lease"}
		if !recovery.DisklessOwner(u, root, now) || u.Fences.RestoreFence != nil ||
			op.ID != fmt.Sprintf("builder-activate-%s-g%d", to, gen) ||
			u.Gateway.GatewayID != to || u.Gateway.GatewayAssignedAt == nil || *u.Gateway.GatewayAssignedAt != *op.CutoverCommittedAt {
			return cause
		}
		l := u.ActivationLease
		if l["status"] != "activating" || l["activationOperationId"] != op.ID || l["returnOperationId"] != nil || l["sourceGatewayId"] != from {
			return cause
		}
		rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].GatewayID != to || rows[0].State != "serving" || rows[0].Slug != slug ||
			rows[0].Source != "migrate-user" || rows[0].CreatedAt != *op.CutoverCommittedAt ||
			rows[0].Epoch < 1 || rows[0].SharedSurgeForwardRecovery != nil || l["sourceAssignmentEpoch"] != float64(rows[0].Epoch-1) {
			return cause
		}
		in := migration.HandoffRequest{OperationID: op.ID, MigrationID: "mig-" + op.ID, ClaimStartedAt: *op.StartedAt, UID: uid, Slug: slug, From: from, To: to, BuilderLease: root.Allocation.LeaseID, Epoch: rows[0].Epoch - 1, Diskless: true}
		if err := migration.CheckExcludedActivation(ctx, tx, *root, *op, in); err != nil {
			return err
		}
		steps := slices.Clone(op.Steps)
		last, _ := steps[len(steps)-1].(map[string]any)
		if last["status"] != "running" || !slices.Contains([]string{"final-sync-state", "verify-target", "restore-schedules", "unmount-source"}, textField(last, "name")) {
			return cause
		}
		last = maps.Clone(last)
		last["status"], last["completedAt"], last["error"] = "failed", now, adminapi.DisklessActivationExcluded
		steps[len(steps)-1] = last
		patch := map[string]any{"steps": steps, "status": "failed", "error": adminapi.DisklessActivationExcluded, "rolledBack": false, "completedAt": now, "lastProgressAt": now, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": now, "nextAttemptAt": platformstate.Clear, "waitingOn": platformstate.Clear}
		return tx.Journal.PatchOperation(ctx, op.ID, patch, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}
