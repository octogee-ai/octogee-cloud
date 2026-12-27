package controller

import (
	"context"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

// TypeScript kept the retired VM record for home recovery when an unused
// rebuild preparation expired. Its retirement has no slug in the journal.
// Require the original claim, the terminated candidate and no move history.
// The handoff still checks the disabled database role and its sessions.
func retiredBuilderTombstone(ctx context.Context, tx *platformstate.Store, current gatewayStore, slug string, op platformstate.OperationRecord) (bool, error) {
	id := textField(op.Input, "gatewayId")
	if op.ID != "expired-rebuild-preparation-"+id || value(op.CreatedBy) != "durable-rebuild-preparation-expiry" || value(op.Origin) != "automatic" || op.Input["expiredDurableRebuildPreparation"] != true || op.Input["rebuildOperationId"] != nil || op.CancellationRequestedAt != nil {
		return false, nil
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return false, err
	}
	if !matchesRetirement(root, op) || root.GatewayClass != "isolated" || value(root.OwnerUID) != current.uid || value(root.BuilderSlug) != slug || root.CreatedAt <= 0 || op.CreatedAt-root.CreatedAt < (30*time.Minute).Milliseconds() || number(root.RetirementClaim["claimedAt"]) > *op.CompletedAt {
		return false, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return false, err
	}
	if !expiredBuilderGuest(rt, current.uid, op) {
		return false, nil
	}
	bundle, _, err := tx.Gateways.GetVMRuntime(ctx, id)
	if err != nil || bundle != nil {
		return false, err
	}
	empty, err := tx.Gateways.IsEmpty(ctx, id)
	if err != nil || !empty {
		return false, err
	}
	moved, err := tx.Journal.HasGatewayMigration(ctx, id)
	return !moved && err == nil, err
}

func expiredBuilderGuest(rt *platformstate.FleetRegistryRecord, uid string, op platformstate.OperationRecord) bool {
	if rt == nil || rt.RetiredAt == nil || *rt.RetiredAt < op.CreatedAt || *rt.RetiredAt > *op.CompletedAt || rt.Lifecycle != "failed" || value(rt.Runtime) != "gce-vm" ||
		rt.VM["status"] != "TERMINATED" || rt.VMInstance != nil || rt.VMStopOnPark != nil || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return false
	}
	candidate := nestedMap(rt.VMHome, "durableRebuildCandidate")
	instance := textField(rt.VM, "instanceId")
	return guestID.MatchString(instance) && candidate["instanceId"] == instance && candidate["uid"] == uid && candidate["phase"] == "preparing" && adminapi.ValidRebuildDisk(nestedMap(candidate, "home"))
}
