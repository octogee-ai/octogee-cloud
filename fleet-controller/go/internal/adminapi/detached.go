package adminapi

import (
	"context"
	"errors"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

var errNotDetached = errors.New("parked computer is missing custody or still bound")

// DetachedComputer verifies that retirement released the old gateway. Never
// infer ownership merely from a Compute label or a missing fleet registry.
func DetachedComputer(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) error {
	refusal := errNotDetached
	c := u.Home.Computer
	id, instance := asString(c["gatewayId"]), asString(c["instanceId"])
	checkpoint, _ := c["checkpoint"].(map[string]any)
	if !isValidGatewayID(id) || instance == "" || asString(c["instanceName"]) == "" || asString(c["zone"]) == "" || rollbackNumber(c["parkedAt"]) < 1 || checkpoint["outcome"] != "fresh" && checkpoint["outcome"] != "stale" || c["disposable"] != nil || u.Home.HomeCheckpoint != nil && !ValidHomeCheckpoint(u.Home.HomeCheckpoint, instance) || c["homeCheckpoint"] != nil || u.Home.HomeDisk == nil {
		return refusal
	}
	if raw := c["bootRecovery"]; raw != nil {
		sample, ok := raw.(map[string]any)
		runtime := "gce-vm"
		if !ok || sample == nil || vmhealth.BootRecoveryBlocked(&platformstate.FleetRegistryRecord{Runtime: &runtime, VM: c, VMBootRecovery: sample}) {
			return refusal
		}
	}
	owner, err := tx.Users.FindByVMInstanceID(ctx, instance)
	if err != nil {
		return err
	}
	if owner == nil || owner.UID != u.UID {
		return refusal
	}
	holder, err := tx.FleetRegistry.FindByVMInstanceID(ctx, instance)
	if err != nil {
		return err
	}
	if holder != nil {
		return refusal
	}
	old, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	if old != nil && (old.DesiredStatus != "retired" || old.GatewayClass != "isolated" || ptrStringValue(old.OwnerUID) != u.UID || ptrStringValue(old.BuilderSlug) != ptrStringValue(u.Slug) || old.RuntimeRestartFence != nil) {
		return refusal
	}
	if old != nil && old.RetirementClaim != nil {
		claim := old.RetirementClaim
		version := rollbackNumber(claim["version"])
		if old.RetirementVersion == nil || int64(*old.RetirementVersion) != version || version < 1 || claim["phase"] != "claimed" || rollbackNumber(claim["claimedAt"]) < 1 {
			return refusal
		}
		op, err := tx.Journal.GetOperation(ctx, asString(claim["operationId"]))
		if err != nil {
			return err
		}
		// The journal expires this entry while the owner still has the computer.
		// Completion records home.computer and deletes the registration in one
		// transaction. That record, checked above, and the missing registration,
		// checked below, stand in for the entry.
		if op != nil && (op.Kind != "retire-gateway" || op.Input["gatewayId"] != id || rollbackNumber(op.Input["retirementClaimVersion"]) != version || op.Status != "succeeded" || op.CompletedAt == nil) {
			return refusal
		}
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if rt != nil {
		return refusal
	}
	if rows, err := tx.Gateways.ListAssignments(ctx, id, 0); err != nil {
		return err
	} else if len(rows) != 0 {
		return refusal
	}
	return nil
}

// Recheck the prior failed activation after physical attachment verification.
// Publication and transfer of archive custody use one transaction.
func DetachedArchive(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) (map[string]any, error) {
	l := u.ActivationLease
	q := allocationRequest{uid: u.UID, lease: asString(l["leaseId"]), generation: int(rollbackNumber(l["generation"]))}
	if u.Home.Computer == nil || l["status"] != "provisioning" || q.lease == "" || q.generation < 1 || u.Home.HomeArchive["phase"] != "restored" {
		return nil, leaseConflict("restored demand missing")
	}
	return q.rearmRestore(ctx, tx, u, asString(l["targetGatewayId"]))
}
