package adminapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func (q leaseCommand) retirementID() string {
	return fmt.Sprintf("placement-retire-%s-%s-g%d", q.uid, q.target, q.generation)
}

func (q leaseCommand) releasePending(ops map[string]platformstate.OperationRecord) any {
	for _, id := range []string{q.canonical("activate"), q.canonical("return")} {
		if op, ok := ops[id]; ok && activationRecoveryPending(&op) {
			return id
		}
	}
	return nil
}
func (q leaseCommand) retryRetirement(op platformstate.OperationRecord) bool {
	message := ptrStringValue(op.Error)
	return op.Status == "failed" && (loops.IsReapedOperationError(message) || convergence.IsRetirementDrain(message, q.target))
}

func handleListRetiredIsolatedGateways(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		rows := []map[string]any{}
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.placement.retired-isolated", ReadOnly: true}, func(tx *platformstate.Store) error {
			roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated"})
			if err != nil {
				return err
			}
			var targets []leaseCommand
			var ids []string
			for _, root := range roots {
				a := root.Allocation
				if root.DesiredStatus != "retired" || a == nil || a.Kind != "disposable-builder" || a.Generation < 1 || ptrStringValue(root.OwnerUID) == "" {
					continue
				}
				q := leaseCommand{uid: *root.OwnerUID, target: root.GatewayID, generation: a.Generation, operation: asString(root.RetirementClaim["operationId"])}
				targets = append(targets, q)
				ids = append(ids, q.operation, q.canonical("activate"), q.canonical("return"))
			}
			if len(targets) == 0 {
				return nil
			}
			ops, err := tx.Journal.GetOperations(ctx, ids)
			if err != nil {
				return err
			}
			users, err := tx.Users.ListAll(ctx)
			if err != nil {
				return err
			}
			owners := map[string]any{}
			leases := map[string][]map[string]any{}
			for _, u := range users {
				if u.Gateway != nil {
					owners[u.UID] = u.Gateway.GatewayID
				}
				if id := asString(u.ActivationLease["targetGatewayId"]); id != "" {
					leases[id] = append(leases[id], map[string]any{"uid": u.UID, "status": u.ActivationLease["status"]})
				}
			}
			for _, q := range targets {
				var operation any
				if op, ok := ops[q.operation]; ok {
					operation = map[string]any{"id": op.ID, "kind": op.Kind, "status": op.Status, "placementRetirement": op.ID == q.retirementID(), "failedRetryably": q.retryRetirement(op)}
				}
				l := leases[q.target]
				if l == nil {
					l = []map[string]any{}
				}
				rows = append(rows, map[string]any{"gatewayId": q.target, "ownerUid": q.uid, "allocationGeneration": q.generation, "ownerGatewayId": owners[q.uid], "activationLeases": l, "retirementOperation": operation, "unreleasedHandoffOperationId": q.releasePending(ops)})
			}
			return nil
		})
		if err != nil {
			writeJSON(w, 500, map[string]any{"error": errInternalError})
			return
		}
		writeJSON(w, 200, map[string]any{"gateways": rows})
	}
}

func handleIsolatedRetirementAction(deps *ServerDeps, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := decodeJSONObjectBody(r)
		q := leaseCommand{uid: strings.TrimSpace(asString(b["ownerUid"])), target: r.PathValue("id"), generation: int(rollbackNumber(b["allocationGeneration"]))}
		if err != nil || !isValidAddressableID(q.uid) || !isValidGatewayID(q.target) || q.generation < 1 {
			writeClientError(w, 400, errInvalidRequest, "ownerUid and positive allocationGeneration required")
			return
		}
		rearm := action == "rearm-gateway-retirement"
		before := map[string]any{"allocationGeneration": q.generation, "desiredStatus": "retired"}
		if rearm {
			before["status"] = "failed"
		}
		in := MutationInput{Req: r, What: action, Why: adminFleetRequestReason, Target: map[string]any{"gatewayId": q.target, "uid": q.uid}, PreActionStatus: before, Mutation: map[string]any{"kind": action, "gatewayId": q.target, "allocationGeneration": q.generation}}
		ctx := r.Context()
		var observed string
		run := func(dry bool) (out map[string]any, err error) {
			err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.placement." + action, ReadOnly: dry}, func(tx *platformstate.Store) error {
				var e error
				out, e = q.finishRetirement(ctx, tx, rearm, dry, &observed)
				return e
			})
			return
		}
		respondMutationOutcome(w, r, deps.Auditor, in, 200, func() (bool, int, any, error) {
			_, e := run(true)
			return false, 0, nil, e
		}, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			if !rearm {
				if _, e := run(true); e != nil {
					return nil, MutationClassification{}, e
				}
				if deps.GatewayGitKeys != nil {
					proof, kept, e := deps.GatewayGitKeys.ReleaseGatewayGitKeys(ctx, q.target)
					if e != nil || kept != "" || proof["gatewayId"] != q.target {
						return nil, MutationClassification{}, &HTTPRefusalError{Status: 412, Body: map[string]any{"code": "precondition-failed", "error": "gateway Git keys not released"}}
					}
				}
			}
			result, e := run(false)
			return result, MutationClassification{}, e
		})
	}
}

func (q leaseCommand) finishRetirement(ctx context.Context, tx *platformstate.Store, rearm, dry bool, observed *string) (map[string]any, error) {
	block := func(msg string) (map[string]any, error) { return nil, ownedRefusal("retirement-blocked", msg) }
	root, e := tx.Gateways.GetRoot(ctx, q.target)
	if e != nil {
		return nil, e
	}
	id := q.retirementID()
	if root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "retired" || ptrStringValue(root.OwnerUID) != q.uid || root.Allocation == nil || root.Allocation.Kind != "disposable-builder" || root.Allocation.ClaimedByUID != q.uid || root.Allocation.Generation != q.generation || root.RetirementClaim["operationId"] != id || root.RetirementVersion == nil || *root.RetirementVersion < 1 || rollbackNumber(root.RetirementClaim["version"]) != int64(*root.RetirementVersion) || root.RuntimeRestartFence != nil || *observed != "" && *observed != root.Revision {
		return block("retired allocation or claim changed")
	}
	*observed = root.Revision
	ops, e := tx.Journal.GetOperations(ctx, []string{id, q.canonical("activate"), q.canonical("return"), q.canonical("recover")})
	if e != nil {
		return nil, e
	}
	op := ops[id]
	if op.Kind != "retire-gateway" || op.Input["gatewayId"] != q.target || rollbackNumber(op.Input["retirementClaimVersion"]) != int64(*root.RetirementVersion) {
		return block("retirement operation missing or changed")
	}
	holders, e := tx.Users.ListGatewayFenceHolders(ctx, q.target)
	if e != nil {
		return nil, e
	}
	if len(holders.Assigned)+len(holders.ComputerRecovery) > 0 {
		return block("gateway still assigned or fenced")
	}
	if rearm {
		if !q.retryRetirement(op) {
			return block("retirement has not failed retryably")
		}
		if !dry {
			e = tx.Journal.PatchOperation(ctx, id, convergence.RearmRetirementPatch(), &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"failed"}})
		}
		return map[string]any{"gatewayId": q.target, "operationId": id}, e
	}
	if op.Status != "succeeded" || q.releasePending(ops) != nil {
		return block("retirement or scheduler handoff incomplete")
	}
	if e := RetirementUnoccupied(ctx, tx, q.target, id); e != nil {
		return block("gateway work is still active")
	}
	rt, e := tx.FleetRegistry.Get(ctx, q.target)
	if e != nil {
		return nil, e
	}
	if rt != nil {
		return block("gateway runtime still present")
	}
	users, e := tx.Users.ListAll(ctx)
	if e != nil {
		return nil, e
	}
	var clear *platformstate.PlatformUserRecord
	for i := range users {
		u := &users[i]
		if u.ActivationLease["targetGatewayId"] == q.target && slices.Contains([]string{"requested", "provisioning", "activating", "active", "returning"}, asString(u.ActivationLease["status"])) {
			return block("active lease still targets this gateway")
		}
		if u.UID == q.uid && u.Fences.Migration["operationId"] == q.canonical("activate") {
			if !q.exactPreparation(ctx, tx, u, root, ops[q.canonical("activate")]) {
				return block("retired activation preparation changed")
			}
			clear = u
		}
	}
	recoverID := q.canonical("recover")
	if rescue, ok := ops[recoverID]; ok && (rescue.Kind != "recover-unreachable-disposable" || rescue.Input["gatewayId"] != q.target || rescue.Input["uid"] != q.uid || rollbackNumber(rescue.Input["generation"]) != int64(q.generation)) {
		return block("recovery identity changed")
	}
	receipt, e := tx.Journal.GetRecoveryReceipt(ctx, recoverID)
	if e != nil {
		return nil, e
	}
	if receipt != nil {
		input, _ := receipt["input"].(map[string]any)
		if receipt["kind"] != "recover-unreachable-disposable" || input["uid"] != q.uid || input["gatewayId"] != q.target || rollbackNumber(input["generation"]) != int64(q.generation) {
			return block("recovery receipt identity changed")
		}
	}
	out := map[string]any{"gatewayId": q.target, "deleted": true, "preparationCleared": clear != nil}
	if dry {
		return out, nil
	}
	if clear != nil {
		if err := tx.Users.SetFence(ctx, q.uid, "migration", platformstate.Clear, clear.Fences.Migration); err != nil {
			return nil, err
		}
	}
	if e := tx.Journal.DeleteOperation(ctx, recoverID); e != nil {
		return nil, e
	}
	if e := tx.Journal.DeleteRecoveryReceipt(ctx, recoverID); e != nil {
		return nil, e
	}
	if e := tx.Gateways.DeleteRootChildren(ctx, q.target); e != nil {
		return nil, e
	}
	if tx.SleepState != nil {
		if e := tx.SleepState.DeleteRow(ctx, q.target); e != nil {
			return nil, e
		}
	}
	e = tx.Gateways.DeleteRoot(ctx, q.target, &platformstate.GatewayRootFence{Revision: root.Revision, HasRetirementVersion: true, RetirementVersion: root.RetirementVersion, DesiredStatuses: []string{"retired"}, HasAllocGeneration: true, AllocationGeneration: &q.generation})
	return out, e
}

func (q leaseCommand) exactPreparation(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, op platformstate.OperationRecord) bool {
	m, l, h := u.Fences.Migration, u.ActivationLease, op.SchedulerHandoff
	source := asString(op.Input["fromGatewayId"])
	if m["state"] != "preparing" || m["phase"] != "preparing" || u.Fences.RestoreFence != nil || op.Kind != "migrate-user" || op.Status != "failed" || op.UserMigrationV2 != nil || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.CutoverCommittedAt != nil || source == "" || op.Input["uid"] != q.uid || op.Input["toGatewayId"] != q.target || u.Gateway == nil || u.Gateway.GatewayID != source || h["uid"] != q.uid || h["fromGatewayId"] != source || h["toGatewayId"] != q.target || l["targetGatewayId"] != q.target || l["leaseId"] != root.Allocation.LeaseID || rollbackNumber(l["generation"]) != int64(q.generation) {
		return false
	}
	want := map[string]string{"keys-sync-state": "done", "pre-sync-state": "failed", "rollback:unmount-target": "failed"}
	for _, raw := range op.Steps {
		step, _ := raw.(map[string]any)
		name := asString(step["name"])
		if want[name] == "" || want[name] != step["status"] {
			return false
		}
		delete(want, name)
	}
	if len(want) != 0 {
		return false
	}
	src, e := tx.Gateways.GetRoot(ctx, source)
	if e != nil || src == nil || src.GatewayClass != "shared" {
		return false
	}
	a, e := tx.Gateways.GetAssignment(ctx, source, q.uid)
	return e == nil && a != nil && a.State == "serving" && int64(a.Epoch) == rollbackNumber(l["sourceAssignmentEpoch"])
}
