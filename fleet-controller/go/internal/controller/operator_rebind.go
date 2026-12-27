package controller

import (
	"context"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// A parked computer may outlive its allocation. Only the operator move
// that created this new target can replace the usual demand for an empty
// operation queue. Check it again before each provider write and publication.
func operatorRebindMove(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) (string, int, error) {
	if u == nil || !u.Admitted || u.Gateway == nil || u.OpenClaw.ManagedBy != "operator" ||
		u.UID != value(root.OwnerUID) || value(u.Slug) != value(root.BuilderSlug) ||
		root.Allocation == nil || !strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
		root.DesiredStatus != "running" || u.Home.HomeArchive != nil || len(u.Home.HomeErasure) != 0 ||
		u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" ||
		u.Fences.Migration != nil || u.Fences.ComputerRecovery != nil || u.Fences.RestoreFence != nil || u.Fences.RuntimeResetPending() ||
		!migration.ActivationLeaseSettled(u.ActivationLease) {
		return "", 0, errComputerChanged
	}
	id, source := root.GatewayID, u.Gateway.GatewayID
	shared, err := tx.Gateways.GetRoot(ctx, source)
	if err != nil {
		return "", 0, err
	}
	if shared == nil || shared.GatewayClass != "shared" || shared.RetirementClaim != nil || shared.RuntimeRestartFence != nil ||
		shared.DesiredStatus != "running" && shared.DesiredStatus != "draining" ||
		shared.LiveRelease == nil || *shared.LiveRelease != shared.DesiredRelease {
		return "", 0, errComputerChanged
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, u.UID)
	if err != nil {
		return "", 0, err
	}
	if len(rows) != 1 || rows[0].GatewayID != source || rows[0].Slug != value(u.Slug) ||
		rows[0].State != "serving" || rows[0].Epoch < 0 || rows[0].SharedSurgeForwardRecovery != nil {
		return "", 0, errComputerChanged
	}
	empty, err := tx.Gateways.IsEmpty(ctx, id)
	if err != nil {
		return "", 0, err
	}
	if !empty {
		return "", 0, errComputerChanged
	}
	active := []string{"pending", "running"}
	ops, err := tx.Journal.ListOperationsByStatus(ctx, active)
	if err != nil {
		return "", 0, err
	}
	move := soleOperatorRebindMove(root, source, ops)
	if move == "" {
		return "", 0, errComputerChanged
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, active)
	if err != nil {
		return "", 0, err
	}
	for _, task := range tasks {
		if task.SourceGatewayID == id || task.TargetGatewayID == id || task.Slug == value(u.Slug) {
			return "", 0, errComputerChanged
		}
	}
	return move, rows[0].Epoch, nil
}

func soleOperatorRebindMove(root platformstate.GatewayRoot, source string, ops []platformstate.OperationRecord) string {
	uid := value(root.OwnerUID)
	var move string
	for _, op := range ops {
		keys := resources(op)
		if value(op.InputUID) != uid && !slices.Contains(keys, "u:"+uid) && !slices.Contains(keys, "g:"+root.GatewayID) {
			continue
		}
		if move != "" || !originalMoveTarget(&root, op) || op.Input["fromGatewayId"] != source {
			return ""
		}
		move = op.ID
	}
	return move
}

func preparedOperatorRebind(homeMigration map[string]any, move, source string, epoch int) bool {
	proof := nestedMap(homeMigration, "preparedFor")
	// A missing epoch must never match a newly admitted assignment at epoch zero.
	return move != "" && proof["operatorMoveId"] == move && proof["sourceGatewayId"] == source &&
		proof["sourceAssignmentEpoch"] == float64(epoch)
}
