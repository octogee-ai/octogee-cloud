package adminapi

import (
	"context"
	"maps"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// Called inside the ordinary audited user migrate transaction after both
// endpoints, allocation, sole serving assignment and owner checks.
func retryOperatorRebind(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, source, target platformstate.GatewayRoot, epoch int, actor string, now int64, dry bool) (string, error) {
	refuse := func(reason string) (string, error) {
		return "", leaseConflict("operator rebind retry refused: " + reason)
	}
	home := u.Home.HomeMigration
	prepared := rebuildMap(home["preparedFor"])
	previous := asString(prepared["operatorMoveId"])
	if previous == "" || u.Home.Computer != nil || u.Home.HomeArchive != nil || len(u.Home.HomeErasure) != 0 || actor == "" || actor == "unknown" {
		return refuse("missing operator or retained home")
	}
	if !dry {
		for _, endpoint := range []platformstate.GatewayRoot{source, target} {
			locked, err := tx.Gateways.GetRootForUpdate(ctx, endpoint.GatewayID)
			if err != nil {
				return "", err
			}
			if locked == nil || locked.Revision != endpoint.Revision {
				return refuse("migration endpoint changed")
			}
		}
	}
	if err := refuseSharedReleaseDuringMove(ctx, tx, &source); err != nil {
		return "", err
	}
	q := isolatedRepair{leaseCommand: leaseCommand{uid: u.UID, target: target.GatewayID}}
	clear, err := q.noCompetingWork(ctx, tx)
	if err != nil {
		return "", err
	}
	if !clear {
		return refuse("target occupied or another operation active")
	}
	old, err := tx.Journal.GetOperation(ctx, previous)
	if err != nil {
		return "", err
	}
	// The product controller releases a hold once a rollback leaves its
	// owner on Shared with no pending operations. Validate the proposed
	// hold on this value copy. Only commit it together with the new move.
	previousManager := u.OpenClaw.ManagedBy
	if previousManager != "operator" && previousManager != "cowboy" {
		return refuse("unexpected owner management")
	}
	u.OpenClaw.ManagedBy = "operator"
	if err := migration.VerifyOperatorRebindRollback(ctx, tx, u, source, target, epoch, old, now); err != nil {
		return refuse("original return or pre-copy rollback not verified")
	}
	from, err := tx.FleetRegistry.Get(ctx, source.GatewayID)
	if err != nil {
		return "", err
	}
	if !ReadyForPlacement(&source, from, now) || rollbackNumber(from.Heartbeat["lastHeartbeatAt"]) <= *old.CompletedAt {
		return refuse("Shared not ready")
	}
	mounted, _ := from.Heartbeat["mountedCustomers"].([]any)
	if !slices.Contains(mounted, any(*u.Slug)) {
		return refuse("Shared mount missing")
	}
	rt, err := tx.FleetRegistry.Get(ctx, target.GatewayID)
	if err != nil {
		return "", err
	}
	rel, err := tx.Gateways.GetRelease(ctx, target.GatewayID, target.DesiredRelease)
	if err != nil {
		return "", err
	}
	// The worker rechecks the installed images before transfer. Do not spend
	// the single rollback retry on an already incompatible release pair.
	shared, err := tx.Gateways.GetRelease(ctx, source.GatewayID, source.DesiredRelease)
	if err != nil {
		return "", err
	}
	if shared == nil || rel == nil || shared.PayloadHash != helm.CanonicalFingerprint(shared.Payload) || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) ||
		!SameGuestImages(shared.Payload, rel.Payload) || from.OpenClawHealthyBuild != shared.Payload["openclawSourceSha"] {
		return refuse("Shared and guest releases missing, unverified or incompatible")
	}
	if !GuestInstalled(target, rt, rel.Payload, now) || vmhealth.BootRecoveryBlocked(rt) || rt.VMBootRecovery["ready"] != true ||
		rollbackNumber(rt.VM["startedAt"]) <= 0 || rollbackNumber(rt.VM["startedAt"]) > *old.StartedAt ||
		rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMHome["returnOperationId"] != nil ||
		rt.VMHome["restoreCheckpoint"] != nil || rt.VMHome["durableRebuildCandidate"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return refuse("guest release, boot or home changed")
	}
	for _, obs := range []any{rt.VMBootRecovery["observedAt"], rt.VMImages["observedAt"], rt.Heartbeat["lastHeartbeatAt"]} {
		if at := rollbackNumber(obs); at <= *old.CompletedAt || at > now || now-at > 180000 {
			return refuse("stale guest observation")
		}
	}
	claim := rebuildMap(rt.Heartbeat["configuredBuilder"])
	process := rebuildMap(rt.Heartbeat["openclawProcess"])
	if claim["state"] != "claimed" || rollbackNumber(claim["generation"]) != 1 || process["state"] != "serving" || process["migrationId"] != nil || rebuildMap(rt.Heartbeat["configStatus"])["runtimeReady"] != true {
		return refuse("guest claim or process changed")
	}
	for _, k := range []string{"mountedCustomers", "migratingIn"} {
		if roster, ok := rt.Heartbeat[k].([]any); !ok || len(roster) != 0 {
			return refuse("guest roster not empty")
		}
	}
	if dry {
		return "", nil
	}

	// The guest's cancellation receipt permanently rejects the old migration
	// ID. Keep it intact and bind a single new operator move to this home.
	input := maps.Clone(old.Input)
	input["retryOf"] = old.ID
	input["previousManager"] = previousManager
	id, err := tx.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": actor, "createdAt": now, "gatewayId": target.GatewayID, "inputUid": u.UID, "input": input, "steps": []any{}})
	if err != nil {
		return "", err
	}
	superseded := map[string]any{"kind": "operator-rebind-retry", "operationId": id}
	if err := tx.Journal.PatchOperation(ctx, old.ID, map[string]any{"supersededBy": superseded}, &platformstate.OperationFence{Revision: old.Revision, Statuses: []string{"failed"}}); err != nil {
		return "", err
	}
	prepared["operatorMoveId"] = id
	if err := tx.Users.Patch(ctx, u.UID, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}, "home": map[string]any{"homeMigration": home}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
		return "", err
	}
	return id, nil
}
