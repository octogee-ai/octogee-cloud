package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// A parked computer may outlive its allocation. Only the operator move
// that created this new target can replace the usual demand for an empty
// operation queue. Check it again before each provider write and publication.
func operatorRebindMove(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) (string, int, error) {
	if !eligibleLeaseOwner(root, u) || !u.Admitted || u.Gateway == nil || u.OpenClaw.ManagedBy != "operator" ||
		!strings.HasPrefix(root.Allocation.LeaseID, "operator-") || root.DesiredStatus != "running" ||
		u.Home.HomeArchive != nil || len(u.Home.HomeErasure) != 0 || u.Fences.Migration != nil ||
		!migration.ActivationLeaseSettled(u.ActivationLease) {
		return "", 0, errComputerChanged
	}
	proof, err := verifyBootTransfer(ctx, tx, root, u, true)
	if err != nil {
		return "", 0, err
	}
	return proof.move.ID, proof.assignment.Epoch, nil
}

type bootTransfer struct {
	sourceRevision string
	assignment     platformstate.GatewayAssignment
	move           platformstate.OperationRecord
}

// Both rebind and interrupted first boot require one serving source, an
// unassigned target and no concurrent work except the original operator move.
// Return the exact rows checked so restart can fence them across disk reads.
func verifyBootTransfer(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, operated bool) (*bootTransfer, error) {
	id, source := root.GatewayID, u.Gateway.GatewayID
	shared, err := tx.Gateways.GetRoot(ctx, source)
	if err != nil {
		return nil, err
	}
	if shared == nil || shared.GatewayClass != "shared" || shared.RetirementClaim != nil || shared.RuntimeRestartFence != nil ||
		shared.DesiredStatus != "running" && shared.DesiredStatus != "draining" ||
		shared.LiveRelease == nil || *shared.LiveRelease != shared.DesiredRelease {
		return nil, fmt.Errorf("shared source changed: %w", errComputerChanged)
	}
	row, err := tx.Gateways.StableAssignment(ctx, source, u.UID, value(u.Slug))
	if err != nil {
		return nil, err
	}
	if row == nil || !operated && !provisioningLeaseMatches(root, u, *row) {
		return nil, fmt.Errorf("source assignment or activation changed: %w", errComputerChanged)
	}
	empty, err := tx.Gateways.IsEmpty(ctx, id)
	if err != nil {
		return nil, err
	}
	if !empty {
		return nil, fmt.Errorf("target already has an assignment: %w", errComputerChanged)
	}
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	move, err := firstBootOperation(root, source, ops, operated)
	if err != nil {
		return nil, err
	}
	busy, err := tx.MigrationTasks.InFlight(ctx, &id, &row.Slug)
	if err != nil {
		return nil, err
	}
	if busy {
		return nil, fmt.Errorf("transfer active: %w", errComputerChanged)
	}
	return &bootTransfer{shared.Revision, *row, move}, nil
}

func firstBootOperation(root platformstate.GatewayRoot, source string, ops []platformstate.OperationRecord, operated bool) (platformstate.OperationRecord, error) {
	uid := value(root.OwnerUID)
	var move platformstate.OperationRecord
	for _, op := range ops {
		keys := resources(op)
		if value(op.InputUID) != uid && !slices.Contains(keys, "u:"+uid) && !slices.Contains(keys, "g:"+root.GatewayID) {
			continue
		}
		if !operated || move.ID != "" || !originalMoveTarget(&root, op) || op.Input["fromGatewayId"] != source {
			return platformstate.OperationRecord{}, fmt.Errorf("conflicting operation: %w", errComputerChanged)
		}
		move = op
	}
	if operated && move.ID == "" {
		return move, fmt.Errorf("missing operator move: %w", errComputerChanged)
	}
	return move, nil
}

func preparedOperatorRebind(homeMigration map[string]any, move, source string, epoch int) bool {
	proof := nestedMap(homeMigration, "preparedFor")
	// A missing epoch must never match a newly admitted assignment at epoch zero.
	return move != "" && proof["operatorMoveId"] == move && proof["sourceGatewayId"] == source &&
		proof["sourceAssignmentEpoch"] == float64(epoch)
}
