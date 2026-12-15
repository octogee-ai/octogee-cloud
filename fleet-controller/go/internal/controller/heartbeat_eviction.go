package controller

import (
	"context"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// The heartbeat is a hint. A fresh source observation and the committed
// transfer must still agree when dispatching the unmount. The supervisor
// rechecks the assignment roster and local receipt before detaching agents.
func (d *deploymentReconciler) evictDeparted(ctx context.Context, id, slug string) error {
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "isolated" || value(root.BuilderSlug) != slug || slug == "" ||
		root.OwnerUID == nil || root.Allocation == nil || root.Allocation.ClaimedByUID != *root.OwnerUID ||
		(root.DesiredStatus != "running" && root.DesiredStatus != "draining") ||
		root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return err
	}
	pod, err := d.isolatedMovePod(ctx, *root, true)
	if err != nil {
		return err
	}
	h, err := d.surge.ReadPodHealth(ctx, pod, id)
	if err != nil || h.Status != "ready" || !h.HandoffReleased || len(h.MigratingIn) != 0 || !slices.Equal(h.MountedCustomers, []string{slug}) {
		return err
	}
	var migration string
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "heartbeat.confirm-departure", ReadOnly: true}, func(tx *platformstate.Store) error {
		var e error
		migration, e = departureMigration(ctx, tx, root)
		return e
	})
	if err != nil || migration == "" {
		return err
	}
	return d.surge.Unmount(ctx, pod, id, migration, slug)
}

func departureMigration(ctx context.Context, tx *platformstate.Store, observed *platformstate.GatewayRoot) (string, error) {
	id, uid, slug := observed.GatewayID, *observed.OwnerUID, *observed.BuilderSlug
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.Revision != observed.Revision {
		return "", err
	}
	local, err := tx.Gateways.ListAssignments(ctx, id, 1)
	if err != nil || len(local) != 0 {
		return "", err
	}
	owner, err := tx.Users.Get(ctx, uid)
	if err != nil || owner == nil || value(owner.Slug) != slug || owner.Gateway == nil || owner.Gateway.GatewayID == id ||
		owner.Fences.Migration != nil || owner.Fences.RestoreFence != nil || owner.Fences.SourceTransferFence != nil ||
		owner.Fences.RuntimeResetPending() || owner.Fences.ComputerRecovery != nil ||
		owner.AccountLifecycle != nil && owner.AccountLifecycle.Status != "active" {
		return "", err
	}
	target := owner.Gateway.GatewayID
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil || len(rows) != 1 || rows[0].GatewayID != target || rows[0].Slug != slug || rows[0].State != "serving" || rows[0].Source != "migrate-user" || rows[0].Epoch < 1 || rows[0].SharedSurgeForwardRecovery != nil {
		return "", err
	}
	active, err := tx.Journal.ListOperationsByKind(ctx, "migrate-user", "pending", "running")
	if err != nil {
		return "", err
	}
	for _, op := range active {
		if op.Input["uid"] == uid || op.Input["fromGatewayId"] == id || op.Input["toGatewayId"] == id {
			return "", nil
		}
	}
	// Never invent a new ID: the original source receipt is scoped to the
	// operation that created this assignment in the same cutover transaction.
	history, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"failed", "succeeded"})
	if err != nil {
		return "", err
	}
	var migration string
	for _, op := range history {
		if op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != rows[0].CreatedAt || op.Input["uid"] != uid || op.Input["userSlug"] != slug || op.Input["fromGatewayId"] != id || op.Input["toGatewayId"] != target {
			continue
		}
		proof := nestedMap(op.SchedulerHandoff, "forwardRecovery")
		if migration != "" || op.RolledBack != nil && *op.RolledBack || proof["sourceEpoch"] != float64(rows[0].Epoch-1) {
			return "", nil
		}
		migration = "mig-" + op.ID
	}
	if migration == "" {
		return "", nil
	}
	tr, err := tx.ScheduleTransfers.Get(ctx, uid, migration)
	if err != nil || tr == nil || tr.SourceGatewayID != id || tr.TargetGatewayID != target || tr.Slug != slug || tr.RestoredTo != target || len(tr.RestoreFailures) != 0 {
		return "", err
	}
	return migration, nil
}
