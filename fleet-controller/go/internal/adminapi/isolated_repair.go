package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const placementPolicyActor = "glm-controller-placement-policy"

type isolatedRepair struct {
	leaseCommand
	slug, authority   string
	sourceUnavailable bool
}

func handleIsolatedRepair(deps *ServerDeps, mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := decodeJSONObjectBody(r)
		bad := func(msg string) { writeJSON(w, 400, map[string]any{"error": msg}) }
		fail := func(err error) {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, err.Error())
			}
		}
		generation := rollbackNumber(body["generation"])
		if err != nil || generation < 1 {
			bad("generation must be a positive integer")
			return
		}
		text := func(k string) string { return strings.TrimSpace(asString(body[k])) }
		q := isolatedRepair{leaseCommand: leaseCommand{uid: r.PathValue("uid"), generation: int(generation), id: text("leaseId")}}
		status := map[string]any{"generation": q.generation}
		change := map[string]any{}
		in := MutationInput{Req: r, PreActionStatus: status, Mutation: change}
		switch mode {
		case "rollback":
			q.target, q.message, q.to = text("targetGatewayId"), text("message"), "failed"
			q.operation = q.canonical("activate")
			if _, ok := body["operationId"]; ok {
				q.operation = text("operationId")
				if !isValidAddressableID(q.operation) {
					bad("invalid operationId")
					return
				}
			}
			if q.message == "" {
				bad("message is required")
				return
			}
			status["leaseId"] = q.id
			change["kind"], change["operationId"] = "fail-activation-lease-and-park", q.operation
			in.What, in.Why = "park isolated computer after activation rollback", "the Shared source recovered from a failed activation before cutover"
		case "repark":
			q.target, q.slug = text("gatewayId"), text("builderSlug")
			if q.slug == "" {
				bad("builderSlug is required")
				return
			}
			change["kind"] = "repark-owned-isolated-gateway"
			in.What, in.Why = "repark returned isolated gateway", "the returned owner computer resumed without an activation"
		case "recover":
			q.uid, q.target, q.authority = text("ownerUid"), r.PathValue("id"), text("authoritativeGatewayId")
			if !isValidGatewayID(q.authority) {
				bad("authoritativeGatewayId is required")
				return
			}
			if v, ok := body["sourceUnavailable"]; ok && v != true {
				bad("sourceUnavailable must be true when given")
				return
			}
			q.sourceUnavailable = body["sourceUnavailable"] == true
			q.operation = q.canonical("recover")
			change["kind"], change["authoritativeGatewayId"] = "recover-unreachable-isolated-gateway", q.authority
			in.What, in.Why = "recover unreachable isolated gateway", "placement automation found the isolated gateway unreachable"
		default:
			bad("invalid repair")
			return
		}
		if !isValidAddressableID(q.uid) || !isValidGatewayID(q.target) || mode != "repark" && q.id == "" {
			bad("missing or invalid owner, gateway or lease")
			return
		}
		if err := checkClientPlacement(ctx, deps.Store); err != nil {
			fail(err)
			return
		}
		if mode == "recover" {
			root, err := deps.Store.Gateways.GetRoot(ctx, q.target)
			if err != nil {
				fail(err)
				return
			}
			if root == nil || ptrStringValue(root.OwnerUID) != q.uid || ptrStringValue(root.BuilderSlug) == "" {
				fail(leaseConflict("gateway not owned by this user"))
				return
			}
			q.slug = *root.BuilderSlug
			status["desiredStatus"] = root.DesiredStatus
		}
		in.Target = map[string]any{"uid": q.uid, "gatewayId": q.target}
		respondMutationOutcome(w, r, deps.Auditor, in, 200, func() (bool, int, any, error) {
			if mode == "recover" {
				return false, 0, nil, q.recoveryFence(ctx, deps, true, false)
			}
			parked, err := q.park(ctx, deps, true)
			return !parked, 200, map[string]any{"parked": false}, err
		}, func(AuditClaim) (map[string]any, MutationClassification, error) {
			if mode == "recover" {
				return q.recover(ctx, deps)
			}
			parked, err := q.park(ctx, deps, false)
			var class MutationClassification
			if !parked && mode == "rollback" {
				class = MutationClassification{Outcome: "failed", Error: "isolated target does not have completed rollback custody"}
			}
			return map[string]any{"parked": parked}, class, err
		})
	}
}

func (q isolatedRepair) park(ctx context.Context, deps *ServerDeps, dry bool) (bool, error) {
	for range 3 {
		var key *string
		var revision string
		if q.to != "failed" {
			u, err := deps.Store.Users.Get(ctx, q.uid)
			if err != nil || u == nil {
				return false, err
			}
			revision = u.Revision
			key, err = deps.lookupSizing(ctx, q.uid)
			if err != nil || key == nil || *key == "" {
				return false, err
			}
		}
		parked := false
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.park", ReadOnly: dry}, func(tx *platformstate.Store) error {
			if err := checkPlacementOwner(ctx, tx, q.controller); err != nil {
				return err
			}
			owner, err := tx.Users.Get(ctx, q.uid)
			if err != nil || owner == nil || owner.ActivationLease == nil {
				return err
			}
			if key != nil && owner.Revision != revision {
				return errSizingChanged
			}
			root, err := tx.Gateways.GetRoot(ctx, q.target)
			if err != nil || root == nil || root.Allocation == nil || root.Allocation.Generation != q.generation ||
				ptrStringValue(root.OwnerUID) != q.uid {
				return err
			}
			now := deps.Now().UnixMilli()
			if key == nil {
				op, readErr := tx.Journal.GetOperation(ctx, q.operation)
				if readErr != nil {
					return readErr
				}
				if q.controller || op != nil && op.Output["sharedMoveVersion"] == "1" {
					parked, err = q.requestRollbackPark(ctx, tx, owner, root, now, dry)
					return err
				}
				parked, err = q.rollback(ctx, tx, owner, root, now, dry)
			} else {
				parked, err = q.repark(ctx, tx, owner, root, *key, now)
			}
			if err != nil || !parked || dry || root.DesiredStatus == "paused" {
				return err
			}
			actor := placementPolicyActor
			if q.to == "failed" {
				actor = "glm-controller-disposable-gateway"
			}
			return tx.Gateways.PatchRoot(ctx, q.target, map[string]any{"desiredStatus": "paused", "updatedBy": actor, "updatedAt": now}, &platformstate.GatewayRootFence{Revision: root.Revision})
		})
		if !errors.Is(err, errSizingChanged) {
			return parked, err
		}
	}
	return false, leaseConflict("sizing changed during repark")
}

// Reserve and complete are separate transactions. Re-read ownership, assignment,
// recovery custody and allocation after the external pod observation.
func (q isolatedRepair) recoveryFence(ctx context.Context, deps *ServerDeps, dry, complete bool) error {
	return deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "placement-policy.recovery", ReadOnly: dry}, func(tx *platformstate.Store) error {
		if err := checkPlacementOwner(ctx, tx, q.controller); err != nil {
			return err
		}
		root, err := tx.Gateways.GetRoot(ctx, q.target)
		if err != nil {
			return err
		}
		if root == nil || root.GatewayClass == "shared" || root.DesiredStatus == "retired" || ptrStringValue(root.OwnerUID) != q.uid ||
			ptrStringValue(root.BuilderSlug) != q.slug || !q.matchAllocation(root) {
			return leaseConflict("gateway no longer matches unreachable recovery demand")
		}
		owner, err := tx.Users.Get(ctx, q.uid)
		if err != nil {
			return err
		}
		assignment, err := tx.Gateways.GetAssignment(ctx, q.authority, q.uid)
		if err != nil {
			return err
		}
		if owner == nil || owner.Gateway == nil || owner.Gateway.GatewayID != q.authority || assignment == nil || assignment.State != "serving" {
			return leaseConflict("authoritative gateway changed")
		}
		now := deps.Now().UnixMilli()
		if q.sourceUnavailable {
			l := owner.ActivationLease
			if l["leaseId"] != q.id || rollbackNumber(l["generation"]) != int64(q.generation) || l["status"] != "returning" ||
				l["returnReason"] != "source-unavailable" {
				return leaseConflict("source-unavailable lease changed")
			}
		} else if root.DesiredStatus == "running" && root.LiveRelease != nil {
			rt, err := tx.FleetRegistry.Get(ctx, q.target)
			if err != nil {
				return err
			}
			if rt != nil && rt.Release == *root.LiveRelease && rt.Lifecycle == "serving" && rt.Heartbeat["status"] == "ready" {
				if t := rollbackNumber(rt.Heartbeat["lastHeartbeatAt"]); t >= 0 && now-t <= 180000 {
					return leaseConflict("gateway became ready before recovery")
				}
			}
		}
		activation, err := tx.Journal.GetOperation(ctx, q.canonical("activate"))
		if err != nil {
			return err
		}
		if activation != nil && (activation.Status == "failed" ||
			activation.Input["recoverSourceOnly"] == true) && activationRecoveryPending(activation) {
			return leaseConflict("source recovery is pending")
		}
		receipt, err := tx.Journal.GetRecoveryReceipt(ctx, q.operation)
		if err != nil {
			return err
		}
		const kind = "recover-unreachable-disposable"
		if receipt != nil {
			input, _ := receipt["input"].(map[string]any)
			if receipt["kind"] != kind || input["uid"] != q.uid || input["gatewayId"] != q.target || input["leaseId"] != q.id ||
				rollbackNumber(input["generation"]) != int64(q.generation) {
				return leaseConflict("recovery receipt identity changed")
			}
			if receipt["status"] == "succeeded" {
				return nil
			}
			if receipt["status"] != "pending" {
				return leaseConflict("recovery receipt is no longer pending")
			}
		}
		if dry {
			return nil
		}
		if complete {
			if receipt == nil || root.DesiredStatus != "paused" {
				return leaseConflict("recovery reservation was lost")
			}
			return tx.Journal.PatchRecoveryReceipt(ctx, q.operation, map[string]any{"status": "succeeded", "completedAt": now, "recoveryReceipt": map[string]any{"schemaVersion": 1, "observedAt": now, "pods": 0}}, fmt.Sprint(receipt["revision"]))
		}
		if receipt == nil {
			input := map[string]any{"uid": q.uid, "userSlug": q.slug, "gatewayId": q.target, "leaseId": q.id, "generation": q.generation, "authoritativeGatewayId": q.authority}
			err = tx.Journal.CreateRecoveryReceipt(ctx, map[string]any{"id": q.operation, "kind": kind, "status": "pending", "origin": "automatic", "createdBy": placementPolicyActor, "createdAt": now, "startedAt": now, "firstStartedAt": now, "completedAt": nil, "input": input, "steps": []any{}, "gatewayId": q.target, "inputUid": q.uid})
			if err != nil {
				return err
			}
		}
		return tx.Gateways.PatchRoot(ctx, q.target, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": placementPolicyActor + ":" + q.operation}, &platformstate.GatewayRootFence{Revision: root.Revision})
	})
}

func (q isolatedRepair) matchAllocation(root *platformstate.GatewayRoot) bool {
	a := root.Allocation
	return a != nil && a.Kind == "disposable-builder" && a.ClaimedByUID == q.uid && a.LeaseID == q.id && a.Generation == q.generation
}

func (q isolatedRepair) recover(ctx context.Context, deps *ServerDeps) (map[string]any, MutationClassification, error) {
	var class MutationClassification
	if err := q.recoveryFence(ctx, deps, false, false); err != nil {
		return nil, class, err
	}
	result := map[string]any{"gatewayId": q.target, "operationId": q.operation}
	reason := "observation-unknown"
	if deps.ObserveGatewayPods != nil {
		if d, err := deps.ObserveGatewayPods(ctx, q.target); err == nil && d.Status != "" && d.Status != "unknown" && d.Error == "" {
			if d.Status == "missing" && d.TotalPods == 0 {
				result["state"] = "recovered"
				return result, class, q.recoveryFence(ctx, deps, false, true)
			}
			reason = "pods-present"
		}
	}
	result["state"], result["reason"] = "waiting", reason
	class = MutationClassification{Outcome: "partial", Partial: map[string]any{"summary": "waiting: " + reason, "details": fields(result, "state", "reason", "operationId")}}
	return result, class, nil
}
