package internalroutes

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// A return is a request to placement, not a new activation or a migration.
// Patch the lease under its original fences. In particular, never refresh
// lastActiveAt, replace the activation metadata or invent a return operation.
func adminLeaseIntent(ctx context.Context, tx LeaseStore, user *platformstate.PlatformUserRecord, b map[string]any, fence *platformstate.ActivationLeaseFence, now int64) (map[string]any, bool, error) {
	existing := user.ActivationLease
	terminate := b["reason"] == "admin-terminate"
	status := bodyString(existing, "status")
	legacy := b["status"] == "returning"
	if b["expectedLeaseId"] == nil || b["expectedGeneration"] == nil || fence.LeaseID == nil || fence.Generation == nil ||
		b["leaseId"] != *fence.LeaseID || agentNumber(b["generation"]) != int64(*fence.Generation) {
		return nil, false, invalidLease
	}
	if existing["leaseId"] != *fence.LeaseID || agentNumber(existing["generation"]) != int64(*fence.Generation) ||
		!slices.Contains(leaseStatuses, status) || !terminate && status != "active" {
		return nil, false, &platformstate.FenceMismatchError{}
	}
	// Earlier Product releases supplied status=returning for both intents
	// and omitted expectedStatuses on termination. Fence the observed status
	// there too, rather than ever copying the requested status into the row.
	if legacy && terminate && len(fence.Statuses) == 0 {
		fence.Statuses = []string{status}
	}
	if len(fence.Statuses) != 1 || fence.Statuses[0] != status || (!legacy && b["status"] != status) {
		return nil, false, &platformstate.FenceMismatchError{}
	}
	field := "returnRequested"
	if terminate {
		field = "operatorTerminateRequested"
	}
	meta := agentObject(b["metadata"])
	prefix := field
	if terminate && legacy && meta[field+"At"] == nil {
		prefix = "terminationRequested"
	}
	at, by := agentNumber(meta[prefix+"At"]), strings.TrimSpace(bodyString(meta, prefix+"By"))
	if at <= 0 || at > 9007199254740991 || by == "" || len(meta) != 2 {
		return nil, false, invalidLease
	}
	adopted := agentNumber(existing[field+"At"]) > 0 && (!terminate || status == "returning")
	if terminate {
		if err := checkTermination(ctx, tx, user, now, adopted); err != nil {
			return nil, false, err
		}
	}
	if adopted {
		return existing, true, nil
	}
	next := maps.Clone(existing)
	if terminate {
		// A failed/stale activation already on Shared has no move to enqueue.
		// The returning phase lets placement retire the unused destination.
		next["status"] = "returning"
		next["operatorTerminateRequestedAt"], next["operatorTerminateRequestedBy"] = at, by
	}
	// Termination can follow a separate return. Preserve its original audit pair.
	if existing["returnRequestedAt"] == nil {
		next["returnRequestedAt"], next["returnRequestedBy"] = at, by
	}
	return next, false, nil
}

func checkTermination(ctx context.Context, tx LeaseStore, user *platformstate.PlatformUserRecord, now int64, adopted bool) error {
	lease := user.ActivationLease
	target := bodyString(lease, "targetGatewayId")
	conflict := &platformstate.FenceMismatchError{}
	if target == "" || user.Gateway == nil || user.Gateway.GatewayID == "" || user.Gateway.GatewayID == target {
		return conflict
	}
	current := user.Gateway.GatewayID
	shared, err := tx.GetGatewayRoot(ctx, current)
	if err != nil {
		return err
	}
	if shared == nil || shared.GatewayID != current || shared.GatewayClass != "shared" ||
		!slices.Contains([]string{"running", "draining", "paused"}, shared.DesiredStatus) {
		return conflict
	}
	a, err := tx.GetAssignment(ctx, current, user.UID)
	if err != nil {
		return err
	}
	if a == nil || a.UID != user.UID || a.GatewayID != current || a.State != "serving" || a.Epoch < 0 {
		return conflict
	}
	if adopted {
		return nil
	}
	root, err := tx.GetGatewayRoot(ctx, target)
	if err != nil {
		return err
	}
	if root == nil || root.GatewayID != target || root.GatewayClass != "isolated" || root.OwnerUID == nil || *root.OwnerUID != user.UID {
		return conflict
	}
	alloc := root.Allocation
	if alloc == nil || alloc.Kind != "disposable-builder" || alloc.ClaimedByUID != user.UID ||
		alloc.LeaseID != lease["leaseId"] || int64(alloc.Generation) != agentNumber(lease["generation"]) {
		return conflict
	}
	at := lease["provisionedAt"]
	if lease["status"] == "activating" {
		at = lease["activatingAt"]
	} else if at == nil {
		at = lease["requestedAt"]
	}
	if stamp := agentNumber(at); lease["status"] != "failed" && (stamp <= 0 || now-stamp <= (10*time.Minute).Milliseconds()) {
		return conflict
	}
	return nil
}
