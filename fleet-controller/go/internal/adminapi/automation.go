package adminapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"slices"
)

func (deps *ServerDeps) ReconcilePlacement(ctx context.Context) error {
	cfg, err := deps.Store.Config.GetOrchestrator(ctx)
	if err != nil || placementOwnership(cfg)["phase"] != "fleet-controller" {
		return err
	}
	users, err := deps.Store.Users.ListPendingPlacement(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for i := range users {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := deps.ReconcileActivation(ctx, &users[i]); err != nil {
			failures = append(failures, fmt.Errorf("activation: %w", err))
		}
	}
	if cfg != nil && cfg.SharedGatewayAutoscaling != nil && cfg.SharedGatewayAutoscaling.Enabled {
		if err := deps.enqueuePairedMoves(ctx, cfg.SharedGatewayAutoscaling.BuildersPerGateway); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (deps *ServerDeps) enqueuePairedMoves(ctx context.Context, limit int) error {
	scaler, err := deps.Store.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil || scaler == nil || len(scaler.Replacements) == 0 || limit < 1 {
		return err
	}
	active, err := deps.Store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, pair := range scaler.Replacements {
		from, to := asString(pair["sourceGatewayId"]), asString(pair["targetGatewayId"])
		if from == "" || to == "" || from == to || slices.ContainsFunc(active, func(op platformstate.OperationRecord) bool {
			return op.Input["fromGatewayId"] == from || op.Input["toGatewayId"] == to
		}) {
			continue
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, from)
		if err != nil {
			return err
		}
		if root == nil || root.DesiredStatus != "draining" || root.GatewayClass != "shared" {
			continue
		}
		target, err := deps.Store.Gateways.GetRoot(ctx, to)
		if err != nil {
			return err
		}
		rt, err := deps.Store.FleetRegistry.Get(ctx, to)
		if err != nil {
			return err
		}
		now := deps.Now().UnixMilli()
		if !ReadyForPlacement(target, rt, now) {
			continue
		}
		rows, err := deps.Store.Gateways.ListAssignments(ctx, from, 0)
		if err != nil {
			return err
		}
		for _, a := range rows {
			if a.State != "serving" || a.SharedSurgeForwardRecovery != nil {
				continue
			}
			u, err := deps.Store.Users.Get(ctx, a.UID)
			if err != nil {
				return err
			}
			if u == nil || u.OpenClaw.ManagedBy == "operator" || u.Fences.Migration != nil || len(u.ActivationLease) > 0 && (u.ActivationLease["status"] != "parked" || u.ActivationLease["pendingDemand"] != nil) {
				continue
			}
			if _, err := SharedDrainMove(a, to, int64(limit-1)).Enqueue(ctx, deps.Store, now, false, false); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func (deps *ServerDeps) ReconcileActivation(ctx context.Context, u *platformstate.PlatformUserRecord) error {
	if u == nil || !u.Admitted || u.OpenClaw.ManagedBy == "operator" || u.OpenClaw.Status != "complete" || u.Gateway == nil || ptrStringValue(u.Slug) == "" || u.Fences.Migration != nil || u.Fences.ComputerRecovery != nil || u.Fences.SourceTransferFence != nil || u.Fences.RestoreFence != nil || u.Fences.RuntimeReset != nil || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return nil
	}
	l := u.ActivationLease
	gen, ok := parseJSONNumberInt64(l["generation"])
	id, status, target := asString(l["leaseId"]), asString(l["status"]), asString(l["targetGatewayId"])
	if !ok || gen < 1 || id == "" {
		return leaseConflict("activation identity unavailable")
	}
	if status == "requested" {
		epoch, ok := parseJSONNumberInt64(l["sourceAssignmentEpoch"])
		q := allocationRequest{uid: u.UID, source: asString(l["sourceGatewayId"]), lease: id, generation: int(gen), epoch: int(epoch), tier: asString(l["sizingTier"]), key: asString(l["entitlementTier"]), controller: true}
		if q.key == "" {
			q.key = asString(l["sizingKey"])
		}
		if !ok || epoch < 0 || q.source == "" || q.key == "" {
			return leaseConflict("activation source unavailable")
		}
		profile, err := deps.Store.Config.GetSizingProfile(ctx, q.key)
		if err != nil {
			return err
		}
		if q.tier == "" {
			q.tier = asString(profile["sizingTier"])
		}
		q.refresh = true
		out, err := q.apply(ctx, deps, false)
		if err != nil || out["outcome"] != "already-current" {
			return err
		}
		computer, _ := profile["computer"].(map[string]any)
		if computer["runtime"] == "gce-vm" {
			if _, err := q.prepare(ctx, deps, false); err != nil {
				return err
			}
		}
		q.refresh = false
		_, err = q.apply(ctx, deps, false)
		return err
	}
	if target == "" || status != "provisioning" && status != "activating" {
		return nil
	}
	root, err := deps.Store.Gateways.GetRoot(ctx, target)
	if err != nil {
		return err
	}
	if root == nil || root.DesiredStatus != "running" || root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease {
		return nil
	}
	a := root.Allocation
	if a == nil || a.ClaimedByUID != u.UID || a.LeaseID != id || int64(a.Generation) != gen || ptrStringValue(root.OwnerUID) != u.UID || ptrStringValue(root.BuilderSlug) != *u.Slug {
		return leaseConflict("activation owner changed")
	}
	cmd := leaseCommand{uid: u.UID, controller: true, id: id, generation: int(gen), target: target, from: status, to: "activating"}
	cmd.operation = cmd.canonical("activate")
	op, err := deps.Store.Journal.GetOperation(ctx, cmd.operation)
	if err != nil {
		return err
	}
	if op == nil {
		if u.Gateway.GatewayID != l["sourceGatewayId"] {
			return leaseConflict("activation assignment changed")
		}
		m := PlacementMove{UID: u.UID, Slug: *u.Slug, From: u.Gateway.GatewayID, To: target, Source: leaseSource, ID: cmd.operation}
		if _, err := m.Enqueue(ctx, deps.Store, deps.Now().UnixMilli(), false, false); err != nil {
			return err
		}
	} else {
		if op.Kind != "migrate-user" || op.Input["uid"] != u.UID || op.Input["toGatewayId"] != target || op.Input["source"] != leaseSource {
			return leaseConflict("activation operation changed")
		}
		switch op.Status {
		case "succeeded":
			if op.CutoverCommittedAt == nil || u.Gateway.GatewayID != target {
				return leaseConflict("activation cutover absent")
			}
			cmd.to = "active"
		case "pending", "running":
		default:
			return leaseConflict("activation requires recovery")
		}
	}
	if cmd.to == status {
		return nil
	}
	_, err = cmd.apply(ctx, deps, false)
	return err
}
