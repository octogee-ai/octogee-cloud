package adminapi

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type computerRequest struct {
	gateway, owner, actor string
	force, archive        bool
}

func handleComputer(deps *ServerDeps, archive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, _ := ActorFromRequest(r)
		q := computerRequest{gateway: r.PathValue("id"), owner: r.PathValue("uid"), actor: a.UID, archive: archive}
		b, e := decodeJSONObjectBody(r)
		q.force = q.owner != "" && !archive && len(b) == 2 && b["force"] == true && b["acceptBootDataLoss"] == true
		if e != nil || len(b) > 0 && !q.force || q.gateway != "" && !isValidGatewayID(q.gateway) || q.gateway == "" && (!isValidAddressableID(q.owner) || len(q.owner) > 256) {
			writeJSON(w, 400, map[string]any{"error": "invalid VM request or missing boot data loss confirmation"})
			return
		}
		target := map[string]any{"ownerUid": q.owner}
		binding, kind, what, why := "parked-owner", "replace-computer", "replace VM", "admin fleet request"
		if archive {
			kind, what, why = "archive-computer-home", "archive parked VM home", "operator archive request"
		} else if q.gateway != "" {
			target = map[string]any{"gatewayId": q.gateway}
			binding = "gateway"
		} else if q.force {
			target["force"] = true
			why = "operator accepted possible boot data loss for force recovery"
		}
		change := maps.Clone(target)
		change["kind"] = kind
		m := MutationInput{Req: r, What: what, Why: why, Target: target, PreActionStatus: map[string]any{"binding": binding}, Mutation: change, Forced: q.force}
		run := func(dry bool) (map[string]any, error) {
			var id string
			ctx := r.Context()
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.computer.admit", ReadOnly: dry}, func(tx *platformstate.Store) error {
				var err error
				id, err = q.admit(ctx, tx, deps, dry)
				return err
			})
			out := maps.Clone(target)
			out["operationId"] = id
			return out, err
		}
		respondMutationOutcome(w, r, deps.Auditor, m, 202, func() (bool, int, any, error) { _, err := run(true); return false, 0, nil, err }, func(AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := run(false)
			return out, MutationClassification{}, err
		})
	}
}

func computerConflict(msg string) error {
	return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": msg}}
}

func sharedComputerOwner(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) (*platformstate.GatewayAssignment, error) {
	if u.Gateway == nil || !isValidGatewayID(u.Gateway.GatewayID) {
		return nil, computerConflict("User has no valid serving assignment")
	}
	id := u.Gateway.GatewayID
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "shared" {
		return nil, computerConflict("VM recovery requires a Shared assignment")
	}
	a, err := tx.Gateways.GetAssignment(ctx, id, u.UID)
	if err != nil {
		return nil, err
	}
	if a == nil || a.State != "serving" || a.Epoch < 0 || a.UID != u.UID || a.GatewayID != id {
		return nil, computerConflict("VM recovery requires a serving Shared assignment")
	}
	return a, nil
}

func (q computerRequest) admit(ctx context.Context, tx *platformstate.Store, deps *ServerDeps, dry bool) (string, error) {
	opID := newUUIDLike()
	input := map[string]any{"action": "replace"}
	var instance string
	var fence map[string]any
	var prior *platformstate.OperationRecord
	var archive map[string]any
	if q.gateway != "" {
		root, err := tx.Gateways.GetRoot(ctx, q.gateway)
		if err != nil {
			return "", err
		}
		if root == nil {
			return "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "gateway not found"}}
		}
		q.owner = ptrStringValue(root.OwnerUID)
		if root.GatewayClass != "isolated" || q.owner == "" || ptrStringValue(root.BuilderSlug) == "" || root.DesiredStatus == "retired" || root.RetirementClaim != nil {
			return "", computerConflict("replacement requires an owned, non-retiring isolated gateway")
		}
		rt, err := tx.FleetRegistry.Get(ctx, q.gateway)
		if err != nil {
			return "", err
		}
		if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || asString(rt.VM["instanceName"]) == "" {
			return "", computerConflict("gateway has no bound VM")
		}
		input["gatewayId"] = q.gateway
	}
	u, err := tx.Users.Get(ctx, q.owner)
	if err != nil {
		return "", err
	}
	if u == nil {
		return "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "owner not found"}}
	}
	input["uid"] = q.owner
	old := u.Fences.ComputerRecovery
	if q.gateway != "" {
		if u.Gateway == nil || u.Gateway.GatewayID != q.gateway {
			return "", computerConflict("gateway is no longer the owner's current assignment")
		}
	} else {
		input["ownerUid"] = q.owner
		if q.archive {
			input["action"] = "archive"
		}
		if q.force {
			input["force"] = true
		}
		if old != nil {
			if !q.force && !q.archive {
				return "", computerConflict("VM recovery already in progress")
			}
			opID, q.gateway, instance = asString(old["operationId"]), asString(old["gatewayId"]), asString(old["instanceId"])
			if opID == "" || strings.Contains(opID, "/") || !isValidGatewayID(q.gateway) || instance == "" {
				return "", computerConflict("VM recovery fence is malformed")
			}
			prior, err = tx.Journal.GetOperation(ctx, opID)
			if err != nil {
				return "", err
			}
		} else if q.archive {
			q.gateway = asString(u.ActivationLease["targetGatewayId"])
		} else {
			c := u.Home.Computer
			q.gateway, instance = asString(c["gatewayId"]), asString(c["instanceId"])
			p, _ := c["checkpoint"].(map[string]any)
			if !isValidGatewayID(q.gateway) || asString(c["instanceName"]) == "" || asString(c["zone"]) == "" || rollbackNumber(c["parkedAt"]) < 0 || p["outcome"] != "fresh" && p["outcome"] != "stale" {
				return "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "owner has no parked VM"}}
			}
			if !q.force && p["outcome"] != "fresh" {
				return "", computerConflict("park checkpoint is stale; activate the user and replace through its gateway")
			}
			rt, e := tx.FleetRegistry.Get(ctx, q.gateway)
			if e != nil {
				return "", e
			}
			if rt != nil && rt.VM["instanceName"] == c["instanceName"] {
				return "", computerConflict("VM is still bound to a gateway; replace through that gateway")
			}
		}
		if q.force || q.archive {
			if l := u.ActivationLease; l != nil && l["status"] != "parked" && l["status"] != "failed" {
				return "", computerConflict("User activation is in progress")
			}
			root, e := tx.Gateways.GetRoot(ctx, q.gateway)
			if e != nil {
				return "", e
			}
			if root != nil && (ptrStringValue(root.OwnerUID) != q.owner || root.GatewayClass != "isolated" || root.DesiredStatus != "paused" && root.DesiredStatus != "retired") {
				return "", computerConflict("recovery requires an absent or stopped, owned isolated gateway")
			}
			a, e := sharedComputerOwner(ctx, tx, u)
			if e != nil {
				return "", e
			}
			if q.archive {
				archive, e = archivePlan(ctx, tx, deps, u, root, a, opID)
				if e != nil {
					return "", e
				}
				instance = asString(archive["instanceId"])
			}
			if instance == "" || old != nil && instance != old["instanceId"] {
				return "", computerConflict("VM recovery requires the parked VM identity")
			}
			input["expectedGatewayId"], input["expectedInstanceId"] = q.gateway, instance
			if prior != nil && (prior.Status != "failed" || prior.Kind != "gateway-vm" || ptrStringValue(prior.Origin) != "operator" || !reflect.DeepEqual(prior.Input, input)) {
				return "", computerConflict("VM recovery is already in progress or cannot be retried")
			}
			fence = map[string]any{"operationId": opID, "gatewayId": q.gateway, "instanceId": instance, "sharedGatewayId": a.GatewayID, "assignmentEpoch": a.Epoch}
		}
	}
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return "", err
	}
	for _, op := range active {
		i := op.Input
		if old != nil && q.force && op.Status == "pending" && (i["uid"] == q.owner || i["uid"] == nil && i["ownerUid"] == q.owner) {
			continue
		}
		if ptrStringValue(op.GatewayID) == q.gateway || i["gatewayId"] == q.gateway || i["fromGatewayId"] == q.gateway || i["toGatewayId"] == q.gateway || ptrStringValue(op.InputUID) == q.owner || i["uid"] == q.owner || i["ownerUid"] == q.owner {
			return "", computerConflict("VM operation already in flight: " + op.ID)
		}
	}
	if dry {
		return opID, nil
	}
	if archive != nil && old == nil {
		if err = tx.Users.Patch(ctx, u.UID, map[string]any{"home": map[string]any{"homeArchive": archive}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			return "", err
		}
	}
	if fence != nil {
		var expected any = "absent"
		if old != nil {
			expected = old
		}
		if err = tx.Users.SetFence(ctx, u.UID, "computerRecovery", fence, expected); err != nil {
			return "", err
		}
	}
	if prior != nil {
		return opID, tx.Journal.PatchOperation(ctx, opID, map[string]any{"status": "pending", "startedAt": nil, "completedAt": nil, "steps": []any{}, "error": platformstate.Clear, "expireAt": platformstate.Clear, "nextAttemptAt": platformstate.Clear}, &platformstate.OperationFence{Revision: prior.Revision, Statuses: []string{"failed"}})
	}
	return opID, tx.Journal.CreateOperation(ctx, map[string]any{"id": opID, "kind": "gateway-vm", "status": "pending", "createdBy": q.actor, "origin": "operator", "createdAt": deps.Now().UnixMilli(), "startedAt": nil, "completedAt": nil, "steps": []any{}, "gatewayId": q.gateway, "inputUid": q.owner, "input": input})
}
