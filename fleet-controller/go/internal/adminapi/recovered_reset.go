package adminapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const resetRecoveryKind = "recover-disposable-customer-runtime-reset"

type recoveredReset struct {
	uid, slug, target, previous, id string
	epoch                           int
}

func handleRecoveredRuntimeReset(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		text := func(key string) string { return strings.TrimSpace(asString(body[key])) }
		q := recoveredReset{uid: r.PathValue("uid"), slug: text("slug"), target: text("targetGatewayId"),
			previous: text("previousRecoveryOperationId"), epoch: int(rollbackNumber(body["expectedAssignmentEpoch"]))}
		if err != nil || !isValidAddressableID(q.uid) || !isValidAddressableID(q.slug) || !isValidGatewayID(q.target) ||
			!isValidAddressableID(q.previous) || q.epoch < 1 || q.epoch >= 9007199254740991 {
			writeJSON(w, 400, map[string]any{"error": "slug, targetGatewayId, previousRecoveryOperationId and positive expectedAssignmentEpoch required"})
			return
		}
		q.id = fmt.Sprintf("recover-disposable-reset-%s-%s-%d", q.uid, q.target, q.epoch)
		runSharedAction(w, deps, MutationInput{
			Req: r, What: "reset recovered isolated runtime", Why: "the user was recovered onto a shared gateway from an isolated gateway",
			Target:          map[string]any{"gatewayId": q.target, "uid": q.uid},
			PreActionStatus: map[string]any{"expectedAssignmentEpoch": q.epoch, "previousRecoveryOperationId": q.previous},
			Mutation: map[string]any{"kind": "reset-recovered-runtime", "operationId": q.id, "uid": q.uid, "targetGatewayId": q.target,
				"expectedAssignmentEpoch": q.epoch, "previousRecoveryOperationId": q.previous},
		}, q.apply)
	}
}

func (q recoveredReset) targetRoot(ctx context.Context, tx *platformstate.Store) (*platformstate.GatewayRoot, error) {
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
	if err != nil {
		return nil, err
	}
	configured := false
	for _, root := range roots {
		if !isValidGatewayID(root.GatewayID) || !slices.Contains([]string{"running", "paused", "draining"}, root.DesiredStatus) {
			continue
		}
		configured = true
		if root.GatewayID == q.target {
			return &root, nil
		}
	}
	if !configured {
		return nil, sharedRefusal("shared-pool-unconfigured", "the shared gateway pool is not configured")
	}
	return nil, sharedRefusal("target-not-shared", "target is not in the shared gateway pool")
}

func (q recoveredReset) priorMatches(op *platformstate.OperationRecord) bool {
	if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || ptrStringValue(op.Origin) != "automatic" ||
		ptrStringValue(op.CreatedBy) != placementPolicyActor || ptrStringValue(op.GatewayID) != q.target || ptrStringValue(op.InputUID) != q.uid {
		return false
	}
	i := op.Input
	lease, _ := i["disposableLease"].(map[string]any)
	return i["uid"] == q.uid && i["slug"] == q.slug && i["recoveryKind"] == "recover-disposable-customer" &&
		i["toGatewayId"] == q.target && rollbackNumber(i["sourceEpoch"]) == int64(q.epoch-1) && asString(i["fromGatewayId"]) != "" &&
		asString(lease["leaseId"]) != "" && rollbackNumber(lease["generation"]) >= 0
}

func (q recoveredReset) apply(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	root, err := q.targetRoot(ctx, tx)
	if err != nil {
		return nil, err
	}
	u, err := tx.Users.Get(ctx, q.uid)
	if err != nil {
		return nil, err
	}
	if u == nil || u.Fences.SourceTransferFence != nil || u.Fences.RestoreFence != nil {
		return nil, sharedRefusal("fleet-state-changed", "user unavailable or restore or transfer unresolved")
	}
	prior, err := tx.Journal.GetOperation(ctx, q.previous)
	if err != nil {
		return nil, err
	}
	if !q.priorMatches(prior) {
		return nil, sharedRefusal("fleet-state-changed", "previous disposable recovery fence changed")
	}
	lease := prior.Input["disposableLease"].(map[string]any)
	a, err := tx.Gateways.GetAssignment(ctx, q.target, q.uid)
	if err != nil {
		return nil, err
	}
	op, err := tx.Journal.GetOperation(ctx, q.id)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"operationId": q.id, "outcome": "committed"}
	if op != nil {
		// Replays must match the original request timestamp, even after an ACK.
		f := u.Fences.RuntimeReset
		if op.Kind != "migrate-user" || op.Status != "succeeded" || op.Input["recoveryKind"] != resetRecoveryKind ||
			op.Input["previousRecoveryOperationId"] != q.previous || a == nil || a.Epoch != q.epoch+1 || ptrStringValue(a.UpdatedByOperationID) != q.id ||
			f["status"] != "pending" && f["status"] != "acknowledged" || f["uid"] != q.uid || f["slug"] != q.slug || f["operationId"] != q.id ||
			f["sourceGatewayId"] != prior.Input["fromGatewayId"] || f["targetGatewayId"] != q.target || rollbackNumber(f["generation"]) != int64(q.epoch+1) ||
			f["disposableLeaseId"] != lease["leaseId"] || rollbackNumber(f["disposableLeaseGeneration"]) != rollbackNumber(lease["generation"]) ||
			rollbackNumber(f["requestedAt"]) != op.CreatedAt {
			return nil, sharedRefusal("fleet-state-changed", "recovered runtime reset conflicts with current state")
		}
		result["outcome"] = "already-committed"
		return result, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, q.target)
	if err != nil {
		return nil, err
	}
	changed := sharedRefusal("fleet-state-changed", "recovered disposable runtime reset fence changed")
	if root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || rt == nil ||
		rt.Release != *root.LiveRelease || rt.Lifecycle != "serving" || u.Gateway == nil || u.Gateway.GatewayID != q.target || u.Fences.RuntimeReset != nil ||
		a == nil || a.Slug != q.slug || a.Source != "repair" || a.State != "serving" || a.Epoch != q.epoch || ptrStringValue(a.UpdatedByOperationID) != q.previous {
		return nil, changed
	}
	at := rollbackNumber(rt.Heartbeat["lastHeartbeatAt"])
	mounted, ok := rt.Heartbeat["mountedCustomers"].([]any)
	if at < 0 || at > now || now-at > 180000 || !ok || slices.Contains(mounted, any(q.slug)) {
		return nil, changed
	}
	if dry {
		return result, nil
	}
	marker := map[string]any{"status": "pending", "uid": q.uid, "slug": q.slug, "operationId": q.id, "sourceGatewayId": prior.Input["fromGatewayId"],
		"targetGatewayId": q.target, "generation": q.epoch + 1, "disposableLeaseId": lease["leaseId"], "disposableLeaseGeneration": lease["generation"], "requestedAt": now}
	if err := tx.Users.SetFence(ctx, q.uid, "runtimeReset", marker, "absent"); err != nil {
		return nil, err
	}
	patch := map[string]any{"epoch": q.epoch + 1, "updatedAt": now, "updatedByOperationId": q.id}
	if err := tx.Gateways.PatchAssignment(ctx, q.target, q.uid, patch, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &q.epoch}); err != nil {
		return nil, err
	}
	input := map[string]any{"uid": q.uid, "slug": q.slug, "recoveryKind": resetRecoveryKind, "previousRecoveryOperationId": q.previous,
		"targetGatewayId": q.target, "sourceEpoch": q.epoch, "disposableLease": fields(lease, "leaseId", "generation")}
	err = tx.Journal.CreateOperation(ctx, map[string]any{"id": q.id, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "createdBy": placementPolicyActor,
		"createdAt": now, "startedAt": now, "completedAt": now, "input": input, "steps": []any{}, "gatewayId": q.target, "inputUid": q.uid})
	return result, err
}
