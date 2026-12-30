package adminapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type ownedRetirement struct {
	isolatedRepair
	reason, authorityStatus, recovery, telemetryStatus string
	expectedStatus, key, revision                      string
	updated                                            int64
}

func ownedRefusal(code, msg string) error {
	return &HTTPRefusalError{Status: 409, Body: map[string]any{"code": "precondition-failed", "reasonCode": code, "error": msg, "reason": msg}}
}
func handleRetireOwned(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := decodeJSONObjectBody(r)
		text := func(key string) string { return strings.TrimSpace(asString(b[key])) }
		bad := func(msg string) { writeClientError(w, 400, errInvalidRequest, msg) }
		q := ownedRetirement{reason: text("reason"), authorityStatus: text("authoritativeLeaseStatus"), recovery: text("zeroWorkloadRecoveryOperationId"), telemetryStatus: text("telemetryFenceStatus")}
		q.target, q.uid, q.id, q.generation = r.PathValue("id"), text("ownerUid"), text("leaseId"), int(rollbackNumber(b["generation"]))
		q.authority, q.operation = text("authoritativeGatewayId"), text("telemetryFenceOperationId")
		if err != nil || !isValidAddressableID(q.uid) || !isValidGatewayID(q.target) || q.generation < 1 {
			bad("ownerUid and positive generation required")
			return
		}
		for _, k := range []string{"leaseId", "authoritativeGatewayId", "telemetryFenceOperationId", "zeroWorkloadRecoveryOperationId", "authoritativeLeaseStatus", "telemetryFenceStatus"} {
			if _, ok := b[k]; ok && text(k) == "" {
				bad(k + " must be non-empty")
				return
			}
		}
		switch q.reason {
		case "provisioning-timeout", "provisioning-target-paused", "builder-authorization-ended", "activation-failed", "builder-returned", "operator-terminated", "parked-computer-replaced":
		case "owned-gateway-not-kept":
			q.expectedStatus, q.updated = text("expectedDesiredStatus"), rollbackNumber(b["expectedUpdatedAt"])
			if !slices.Contains([]string{"running", "paused", "draining"}, q.expectedStatus) || q.updated < 0 {
				bad("expectedDesiredStatus and expectedUpdatedAt required")
				return
			}
		default:
			bad("invalid placement retirement reason")
			return
		}
		if q.authorityStatus != "" && (q.authority == "" || !slices.Contains([]string{"provisioning", "activating", "returning"}, q.authorityStatus)) || q.telemetryStatus != "" && (q.operation == "" || !slices.Contains([]string{"succeeded", "terminal-failure"}, q.telemetryStatus)) {
			bad("invalid authority or telemetry fence")
			return
		}
		if q.authorityStatus == "" {
			q.authorityStatus = "returning"
		}
		ctx := r.Context()
		fail := func(err error) {
			if !RespondAuditOrRefusalError(w, err) {
				writeJSON(w, 500, map[string]any{"error": errInternalError})
			}
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, q.target)
		if err != nil {
			fail(err)
			return
		}
		if root == nil || ptrStringValue(root.OwnerUID) != q.uid || ptrStringValue(root.BuilderSlug) == "" {
			fail(ownedRefusal("gateway-not-owned", fmt.Sprintf("gateway %s is not owned by %s", q.target, q.uid)))
			return
		}
		q.slug = *root.BuilderSlug
		status := map[string]any{"generation": q.generation, "desiredStatus": root.DesiredStatus}
		if q.expectedStatus != "" {
			status["desiredStatus"], status["updatedAt"] = q.expectedStatus, q.updated
			u, e := deps.Store.Users.Get(ctx, q.uid)
			if e != nil {
				fail(e)
				return
			}
			if u == nil {
				fail(ownedRefusal("retirement-blocked", "owner unavailable"))
				return
			}
			q.revision = u.Revision
			key, e := deps.lookupSizing(ctx, q.uid)
			if e != nil {
				fail(e)
				return
			}
			if key == nil || *key == "" {
				fail(ownedRefusal("retirement-blocked", "sizing unavailable"))
				return
			}
			q.key = *key
		}
		input := MutationInput{Req: r, What: "retire owned isolated gateway", Why: "placement automation requested " + q.reason, Target: map[string]any{"gatewayId": q.target, "uid": q.uid}, PreActionStatus: status, Mutation: map[string]any{"kind": "retire-owned-isolated-gateway", "reason": q.reason, "leaseId": b["leaseId"]}}
		runSharedAction(w, deps, input, q.apply)
	}
}

func (q ownedRetirement) apply(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	block := func(msg string) (map[string]any, error) { return nil, ownedRefusal("retirement-blocked", msg) }
	root, e := tx.Gateways.GetRoot(ctx, q.target)
	if e != nil {
		return nil, e
	}
	if root == nil || ptrStringValue(root.OwnerUID) != q.uid || ptrStringValue(root.BuilderSlug) != q.slug || root.GatewayClass != "isolated" || root.Allocation == nil || root.Allocation.Kind != "disposable-builder" || root.Allocation.ClaimedByUID != q.uid || root.Allocation.Generation != q.generation || q.id != "" && root.Allocation.LeaseID != q.id {
		return block(fmt.Sprintf("gateway %s no longer matches isolated allocation for %s", q.target, q.uid))
	}
	id := q.retirementID()
	result := map[string]any{"gatewayId": q.target, "operationId": id, "retired": true}
	prior, e := tx.Journal.GetOperation(ctx, id)
	if e != nil {
		return nil, e
	}
	if prior != nil {
		if root.DesiredStatus == "retired" && root.RetirementClaim["operationId"] == id && rollbackNumber(root.RetirementClaim["version"]) == rollbackNumber(prior.Input["retirementClaimVersion"]) && rollbackNumber(root.RetirementClaim["version"]) > 0 && prior.Kind == "retire-gateway" && prior.Input["gatewayId"] == q.target && prior.Input["uid"] == q.uid && prior.Input["userSlug"] == q.slug && prior.Input["reason"] == q.reason && slices.Contains([]string{"pending", "running", "succeeded"}, prior.Status) {
			return result, nil
		}
		return block("retirement claim unavailable")
	}
	u, e := tx.Users.Get(ctx, q.uid)
	if e != nil {
		return nil, e
	}
	if u == nil || ptrStringValue(u.Slug) != q.slug || u.Gateway != nil && u.Gateway.GatewayID == q.target || u.Fences.ComputerRecovery != nil || u.Fences.RestoreFence != nil || u.Fences.RuntimeResetPending() || u.Fences.Migration != nil {
		return block("owner or recovery state changed")
	}
	if q.expectedStatus != "" {
		if u.Revision != q.revision || root.DesiredStatus != q.expectedStatus || root.UpdatedAt != q.updated {
			return block("idle retirement gateway observation changed")
		}
		keep, err := q.retainsCohort(ctx, tx, u, root)
		if err != nil {
			return nil, err
		}
		if keep {
			return block("the owner remains entitled to the returned computer")
		}
	}
	activation, e := tx.Journal.GetOperation(ctx, q.canonical("activate"))
	if e != nil {
		return nil, e
	}
	if activation != nil && (activationRecoveryPending(activation) || q.reason == "activation-failed" && activation.Status == "failed" && activation.SchedulerHandoffReleased != nil && !*activation.SchedulerHandoffReleased) {
		return nil, ownedRefusal("source-recovery-pending", "activation source recovery is pending")
	}
	// An activation-failed request can be in flight when the empty guest
	// parks. Bind the check to the allocation, even if a new demand replaced
	// the user lease or a prewarm changed UpdatedBy. Legacy post-quiescence
	// failures follow their separate, proven unmount and resume protocol.
	if q.reason == "activation-failed" && root.Allocation.EphemeralHomeGiB == nil {
		canonical := q.canonical("activate")
		if root.DesiredStatus == "paused" && root.UpdatedBy == canonical {
			return block("activation rollback owns the parked computer")
		}
		receipt, err := tx.Users.GetPlacementReceipt(ctx, q.uid, root.Allocation.LeaseID, q.generation, "activation-failed")
		if err != nil {
			return nil, err
		}
		if receipt["gatewayId"] == q.target && receipt["operationId"] == canonical && receipt["retirementOperationId"] == nil && rollbackUnmount(activation) == 0 {
			return block("activation rollback retained the parked computer")
		}
	}
	epoch := 0
	if q.authority != "" {
		a, err := tx.Gateways.GetAssignment(ctx, q.authority, q.uid)
		if err != nil {
			return nil, err
		}
		l := u.ActivationLease
		if u.Gateway == nil || u.Gateway.GatewayID != q.authority || q.id == "" || l["leaseId"] != q.id || rollbackNumber(l["generation"]) != int64(q.generation) || l["targetGatewayId"] != q.target || l["status"] != q.authorityStatus || a == nil || a.State != "serving" || a.Slug != q.slug {
			return block("authoritative assignment or lease changed")
		}
		epoch = a.Epoch
	}
	if root.Allocation.EphemeralHomeGiB != nil && (q.reason == "builder-returned" || q.reason == "operator-terminated") {
		op, err := tx.Journal.GetOperation(ctx, q.canonical("return"))
		if err != nil {
			return nil, err
		}
		if q.authority == "" || op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || op.Input["uid"] != q.uid || op.Input["fromGatewayId"] != q.target || op.Input["toGatewayId"] != q.authority || !verifiedEphemeralReturn(*op, epoch) {
			return block("ephemeral home requires a verified Shared return")
		}
	}
	if q.recovery != "" {
		recovered := q.id != "" && q.recovery == q.canonical("recover")
		if recovered {
			var err error
			if recovered, err = RecoveredWithoutWorkload(ctx, tx, root); err != nil {
				return nil, err
			}
		}
		if !recovered {
			return block("zero-workload recovery receipt unavailable")
		}
	}
	if q.operation != "" {
		if err := q.checkOperation(ctx, tx); err != nil {
			return nil, err
		}
		op, err := tx.Journal.GetOperation(ctx, q.operation)
		if err != nil {
			return nil, err
		}
		if op == nil || op.CompletedAt == nil || q.telemetryStatus == "terminal-failure" && !slices.Contains([]string{"failed", "rolled-back"}, op.Status) || q.telemetryStatus != "terminal-failure" && op.Status != "succeeded" {
			return block("return operation incomplete")
		}
		if root.DesiredStatus != "paused" {
			rt, err := tx.FleetRegistry.Get(ctx, q.target)
			if err != nil {
				return nil, err
			}
			if rt == nil || rollbackNumber(rt.Heartbeat["lastHeartbeatAt"]) <= *op.CompletedAt {
				return block("gateway telemetry predates return")
			}
		}
	}
	options := map[string]any{"uid": q.uid, "userSlug": q.slug, "reason": q.reason}
	if err := claimRetirement(ctx, tx, root, id, placementActor, now, options, dry, ""); err != nil {
		if _, ok := err.(retirementRefusal); ok {
			return block(err.Error())
		}
		return nil, err
	}
	return result, nil
}

// RecoveredWithoutWorkload reports that the recovery of an unreachable gateway
// completed for its current allocation, with no pod left.
func RecoveredWithoutWorkload(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot) (bool, error) {
	a := root.Allocation
	if a == nil || a.Generation < 1 || a.LeaseID == "" || a.ClaimedByUID == "" || a.ClaimedByUID != ptrStringValue(root.OwnerUID) {
		return false, nil
	}
	rec, err := tx.Journal.GetRecoveryReceipt(ctx, leaseCommand{target: root.GatewayID, generation: a.Generation}.canonical("recover"))
	if err != nil {
		return false, err
	}
	in, _ := rec["input"].(map[string]any)
	proof, _ := rec["recovery_receipt"].(map[string]any)
	return rec["kind"] == "recover-unreachable-disposable" && rec["status"] == "succeeded" && in["uid"] == a.ClaimedByUID && in["gatewayId"] == root.GatewayID && in["leaseId"] == a.LeaseID &&
		rollbackNumber(in["generation"]) == int64(a.Generation) && rollbackNumber(proof["schemaVersion"]) == 1 && rollbackNumber(proof["pods"]) == 0, nil
}

func verifiedEphemeralReturn(op platformstate.OperationRecord, epoch int) bool {
	done := map[string]bool{}
	collect := func(steps []any) {
		for _, raw := range steps {
			step, _ := raw.(map[string]any)
			if step["status"] == "done" {
				done[asString(step["name"])] = true
			}
		}
	}
	collect(op.Steps)
	if op.Input["durableRecovery"] == true {
		for _, raw := range op.AttemptHistory {
			a, _ := raw.(map[string]any)
			steps, _ := a["steps"].([]any)
			collect(steps)
		}
		return done["exclude-old-writer"] && done["restore-target"] && done["stage-durable-scheduler"] && done["verify-target"] && done["activate-scheduler"] && done["cutover-firestore"]
	}
	if !done["final-sync-state"] || !done["verify-target"] || !done["cutover-firestore"] {
		return false
	}
	if done["flush-source"] {
		return true
	}
	h := op.SchedulerHandoff
	f, _ := h["forwardRecovery"].(map[string]any)
	if epoch <= 0 || op.CutoverCommittedAt == nil || op.RolledBack != nil && *op.RolledBack || op.Attempts == nil || op.FirstStartedAt == nil || op.StartedAt == nil || h["uid"] != op.Input["uid"] || h["slug"] != op.Input["userSlug"] || h["fromGatewayId"] != op.Input["fromGatewayId"] || h["toGatewayId"] != op.Input["toGatewayId"] || f["phase"] != "source-flushed" || rollbackNumber(f["schemaVersion"]) != 1 || rollbackNumber(f["sourceEpoch"]) != int64(epoch-1) {
		return false
	}
	prefix := "mig-" + op.ID + ":scheduler:"
	rest, ok := strings.CutPrefix(asString(h["migrationId"]), prefix)
	var attempt int
	var start int64
	n, err := fmt.Sscanf(rest, "%d:claim:%d", &attempt, &start)
	return ok && n == 2 && err == nil && attempt > 0 && attempt <= *op.Attempts && start >= *op.FirstStartedAt && start < *op.StartedAt && rest == fmt.Sprintf("%d:claim:%d", attempt, start)
}

func (q ownedRetirement) retainsCohort(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot) (bool, error) {
	l := u.ActivationLease
	if u.Gateway == nil || u.Gateway.GatewayID == "" || l["builderSlug"] != q.slug || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return false, nil
	}
	profile, err := tx.Config.GetSizingProfile(ctx, q.key)
	if err != nil {
		return false, err
	}
	computer, _ := profile["computer"].(map[string]any)
	tier := ptrStringValue(root.SizingTier)
	if profile["isolation"] != "isolated" || computer["runtime"] != "gce-vm" || tier == "" || profile["sizingTier"] != tier || l["sizingTier"] != tier || ptrStringValue(root.SizingProfile) != q.key || l["entitlementTier"] != q.key {
		return false, nil
	}
	return q.hasParkedLease(ctx, tx, l, root.Allocation.LeaseID, u.Gateway.GatewayID, nil)
}
