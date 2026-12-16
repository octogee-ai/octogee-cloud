package controller

import (
	"context"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// retiredBuilderLogins returns evidence for the caller's membership check,
// never a grant. A missing gateway alone does not establish its former owner.
// Read all witnesses in the same transaction as the current Builder.
func retiredBuilderLogins(ctx context.Context, tx *platformstate.Store, current gatewayStore, slug string) ([]string, error) {
	if current.uid == "" || current.id == "" || current.scope == "" || slug == "" {
		return nil, nil
	}
	root, err := tx.Gateways.GetRoot(ctx, current.id)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) != current.uid || value(root.BuilderSlug) != slug || root.RetirementClaim != nil || root.DesiredStatus == "retired" {
		return nil, nil
	}
	retired, err := tx.Journal.ListLegacyBuilderRetirements(ctx, current.uid)
	if err != nil || len(retired) == 0 {
		return nil, err
	}
	moves, err := tx.Journal.ListOperationsForUID(ctx, current.uid, "migrate-user", []string{"succeeded"})
	if err != nil {
		return nil, err
	}
	var logins []string
	for _, op := range retired {
		id := textField(op.Input, "gatewayId")
		if id == "" || id == current.id || value(op.GatewayID) != id || op.Input["uid"] != current.uid ||
			number(op.Input["retirementClaimVersion"]) <= 0 || op.CreatedAt <= 0 || op.CompletedAt == nil || *op.CompletedAt < op.CreatedAt ||
			op.SupersededBy != nil || op.RolledBack != nil && *op.RolledBack {
			continue
		}
		if op.Input["userSlug"] == nil {
			ok, err := retiredBuilderTombstone(ctx, tx, current, slug, op)
			if err != nil {
				return nil, err
			}
			if ok {
				logins = append(logins, gatewayStore{id: id, scope: current.scope}.login())
			}
			continue
		}
		if op.Input["userSlug"] != slug || *op.CompletedAt >= root.CreatedAt {
			continue
		}
		if !priorBuilderMove(moves, current.uid, slug, id, op.CreatedAt) {
			// A failed first activation can leave a retired login without
			// ever moving the owner. Never substitute a receipt for a
			// conflicting cutover, even if its indexed UID is missing.
			if value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" || op.CancellationRequestedAt != nil {
				continue
			}
			ok, err := tx.Users.HasUnmovedBuilderRetirement(ctx, current.uid, slug, id, op.ID, op.CreatedAt, *op.CompletedAt)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		old, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, err
		}
		if old != nil {
			continue
		}
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if rt != nil {
			continue
		}
		empty, err := tx.Gateways.IsEmpty(ctx, id)
		if err != nil {
			return nil, err
		}
		if empty {
			logins = append(logins, gatewayStore{id: id, scope: current.scope}.login())
		}
	}
	slices.Sort(logins)
	return slices.Compact(logins), nil
}

func priorBuilderMove(moves []platformstate.OperationRecord, uid, slug, id string, before int64) bool {
	found := false
	for _, m := range moves {
		from, to := textField(m.Input, "fromGatewayId"), textField(m.Input, "toGatewayId")
		if from != id && to != id {
			continue
		}
		if from == "" || to == "" || from == to || m.Input["uid"] != uid || m.Input["userSlug"] != slug ||
			m.CutoverCommittedAt == nil || *m.CutoverCommittedAt < m.CreatedAt || m.CompletedAt == nil || *m.CutoverCommittedAt > *m.CompletedAt || m.CreatedAt <= 0 || *m.CompletedAt < m.CreatedAt || *m.CompletedAt > before || m.SupersededBy != nil || m.RolledBack != nil && *m.RolledBack {
			return false
		}
		found = true
	}
	return found
}
