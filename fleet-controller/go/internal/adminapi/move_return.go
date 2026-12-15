package adminapi

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// Product queues a live return before calling advance. Bind both under the
// enqueue transaction so a worker can never claim a half-transitioned lease.
// The separate advance remains idempotent for this exact operation.
func (m PlacementMove) bindReturn(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, src *platformstate.GatewayRoot, a platformstate.GatewayAssignment, now int64, dry bool) error {
	l, alloc := u.ActivationLease, src.Allocation
	deny := leaseConflict("lease return changed")
	if alloc == nil || alloc.Kind != "disposable-builder" || src.DesiredStatus != "running" && src.DesiredStatus != "draining" || a.SharedSurgeForwardRecovery != nil || l["builderSlug"] != nil && l["builderSlug"] != m.Slug {
		return deny
	}
	q := leaseCommand{uid: m.UID, id: alloc.LeaseID, generation: alloc.Generation, target: m.From, operation: m.ID}
	if q.canonical("return") != m.ID {
		return deny
	}
	next := leaseSnapshot(u)
	from := asString(l["status"])
	switch from {
	case "active":
		if !leaseOwned(u, src, &a, q.id, q.generation) || l["returnOperationId"] != nil || l["returningAt"] != nil {
			return deny
		}
	case "returning":
		if l["returnOperationId"] == m.ID {
			return q.prepareReturn(ctx, tx, l, now)
		}
		if l["returnOperationId"] != nil || l["returningAt"] != nil || l["reason"] != "admin-return" || l["returnRequestedAt"] != nil || l["returnRequestedBy"] != nil {
			return deny
		}
		// Earlier Product admin requests wrote the request inside metadata and
		// marked the lease returning without assigning a return operation.
		meta, _ := l["metadata"].(map[string]any)
		by := strings.TrimSpace(asString(meta["returnRequestedBy"]))
		at, ok := parseJSONNumberInt64(meta["returnRequestedAt"])
		active, valid := parseJSONNumberInt64(l["activeAt"])
		epoch, matched := parseJSONNumberInt64(l["sourceAssignmentEpoch"])
		if !ok || !valid || active <= 0 || at < active || at > now || by == "" || by == "unknown" || !matched || epoch < 0 || epoch != int64(a.Epoch)-1 ||
			l["activationOperationId"] != q.canonical("activate") || a.Source != "migrate-user" || u.Gateway.GatewayAssignedAt == nil || *u.Gateway.GatewayAssignedAt != a.CreatedAt {
			return deny
		}
		op, err := tx.Journal.GetOperation(ctx, q.canonical("activate"))
		if err != nil {
			return err
		}
		if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || ptrStringValue(op.Origin) != "automatic" || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != a.CreatedAt || active < a.CreatedAt ||
			op.CompletedAt == nil || *op.CompletedAt < a.CreatedAt || *op.CompletedAt > now || op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.RolledBack == nil || *op.RolledBack ||
			op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || *op.SchedulerHandoffReleasedAt != *op.CompletedAt ||
			ptrStringValue(op.InputUID) != m.UID || ptrStringValue(op.GatewayID) != m.From || op.Input["uid"] != m.UID || op.Input["userSlug"] != m.Slug || op.Input["source"] != leaseSource ||
			asString(l["sourceGatewayId"]) == "" || op.Input["fromGatewayId"] != l["sourceGatewayId"] || op.Input["toGatewayId"] != m.From {
			return deny
		}
		next["returnRequestedAt"], next["returnRequestedBy"] = at, by
	default:
		return deny
	}
	if raw := next["returnRequestedAt"]; raw != nil {
		at, ok := parseJSONNumberInt64(raw)
		if !ok || at <= 0 || at > now {
			return deny
		}
	}
	if err := q.prepareReturn(ctx, tx, next, now); err != nil {
		return err
	}
	if dry {
		return nil
	}
	next["status"], next["returningAt"], next["returnOperationId"] = "returning", now, m.ID
	return tx.Users.SetActivationLease(ctx, m.UID, next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.id, HasGeneration: true, Generation: &q.generation, Statuses: []string{from}})
}
