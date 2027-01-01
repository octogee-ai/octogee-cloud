package adminapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type leaseCommand struct {
	uid, id, from, to, target, operation, message, sizing string
	generation                                            int
	parked                                                bool
}

func leaseConflict(msg string) error {
	return &HTTPRefusalError{Status: 409, Body: map[string]any{"code": "precondition-failed", "reasonCode": "isolated-fence", "reason": msg, "error": msg}}
}
func (q leaseCommand) canonical(kind string) string {
	return fmt.Sprintf("builder-%s-%s-g%d", kind, q.target, q.generation)
}
func (q leaseCommand) checkOperation(ctx context.Context, tx *platformstate.Store) error {
	if q.operation == "" || slices.Contains([]string{q.canonical("activate"), q.canonical("return"), q.canonical("recover"), "builder-authorization-ended-" + q.target, q.retirementID()}, q.operation) {
		return nil
	}
	op, err := tx.Journal.GetOperation(ctx, q.operation)
	if err != nil {
		return err
	}
	if op != nil && (ptrStringValue(op.InputUID) == q.uid || op.Input["uid"] == q.uid || op.Input["ownerUid"] == q.uid) && (ptrStringValue(op.GatewayID) == q.target || op.Input["gatewayId"] == q.target || op.Input["fromGatewayId"] == q.target || op.Input["toGatewayId"] == q.target) {
		return nil
	}
	return &HTTPRefusalError{Status: 400, Body: map[string]any{"error": "operationId is not an operation of this user and gateway"}}
}
func leaseSnapshot(u *platformstate.PlatformUserRecord) platformstate.UserActivationLease {
	next := maps.Clone(u.ActivationLease)
	metadata, _ := next["metadata"].(map[string]any)
	for key, v := range map[string]any{"builderSlug": ptrStringValue(u.Slug), "eventKey": metadata["eventKey"], "cause": metadata["cause"], "requestedBy": metadata["createdBy"], "requestedAt": metadata["observedAt"]} {
		if next[key] == nil && v != nil && v != "" {
			next[key] = v
		}
	}
	if next["cause"] == nil && next["reason"] != nil {
		next["cause"] = next["reason"]
	}
	return next
}
func (q leaseCommand) receipt(lease platformstate.UserActivationLease, shared string, now int64) map[string]any {
	receipt := fields(lease, "builderSlug", "leaseId", "generation", "cause", "sizingTier", "entitlementTier", "requestedAt")
	receipt["gatewayId"], receipt["at"], receipt["sharedGatewayId"], receipt["operatorTerminated"] = q.target, now, lease["sourceGatewayId"], false
	duration := func(k string) any {
		at, ok := parseJSONNumberInt64(lease[k])
		if !ok {
			return nil
		}
		return max(int64(0), now-at)
	}
	retire := q.retirementID()
	switch q.to {
	case "active":
		receipt["kind"], receipt["operationId"], receipt["wakeDurationMs"] = "activated", lease["activationOperationId"], duration("requestedAt")
	case "failed":
		receipt["kind"], receipt["operationId"], receipt["wakeDurationMs"], receipt["error"] = "activation-failed", q.operation, duration("requestedAt"), q.message
		receipt["retirementOperationId"] = retire
	case "parked":
		receipt["kind"], receipt["operationId"], receipt["activeDurationMs"], receipt["sharedGatewayId"] = "returned", lease["returnOperationId"], duration("activeAt"), shared
		receipt["operatorTerminated"] = lease["operatorTerminateRequestedAt"] != nil
		if !q.parked {
			receipt["retirementOperationId"] = retire
		}
	}
	return receipt
}
func (q leaseCommand) prepareReturn(ctx context.Context, tx *platformstate.Store, lease platformstate.UserActivationLease, now int64) error {
	if lease["returnRequestedAt"] != nil {
		return nil
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: q.uid})
	if err != nil {
		return err
	}
	for _, r := range roots {
		if r.GatewayID == q.target || r.DesiredStatus == "retired" || r.CreatedAt <= now-1800000 {
			continue
		}
		rt, err := tx.FleetRegistry.Get(ctx, r.GatewayID)
		if err != nil {
			return err
		}
		if rt == nil || rt.VMHome["durableRebuildCandidate"] == nil {
			continue
		}
		candidate, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
		if candidate == nil || candidate["phase"] == "preparing" {
			op, err := tx.Journal.GetOperation(ctx, q.operation)
			if err != nil {
				return err
			}
			if op == nil || op.Input["durableRecovery"] != true {
				return leaseConflict("Builder return is held while a durable rebuild destination is prepared")
			}
		}
	}
	return nil
}
func (q leaseCommand) completeReturn(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, next platformstate.UserActivationLease, now int64, key *string) (platformstate.UserActivationLease, error) {
	if u.Gateway == nil || u.Gateway.GatewayID == "" || u.Gateway.GatewayID == q.target {
		return nil, leaseConflict("User has not returned from the isolated gateway")
	}
	next["parkedAt"] = now
	if next["pendingDemand"] == nil {
		return next, nil
	}
	park := func(code, msg string) (platformstate.UserActivationLease, error) {
		next["lastError"] = map[string]any{"at": now, "code": "pending-demand-" + code, "message": msg}
		return next, nil
	}
	pending, _ := next["pendingDemand"].(map[string]any)
	observed, ok := parseJSONNumberInt64(pending["observedAt"])
	if !ok || asString(pending["eventKey"]) == "" || !slices.Contains([]string{"run-start", "chat", "scheduled", "manual"}, asString(pending["cause"])) || ptrStringValue(u.Slug) == "" {
		return park("invalid", "pending return demand was malformed")
	}
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return park("not-authorized", "pending demand was parked because interactive access ended")
	}
	if key == nil {
		return nil, leaseConflict("waiting for current sizing entitlement for pending demand")
	}
	if *key == "" {
		return park("not-entitled", "pending demand was parked because user entitlement ended")
	}
	profile, err := tx.Config.GetSizingProfile(ctx, *key)
	if err != nil {
		return nil, err
	}
	tier := asString(profile["sizingTier"])
	if profile["isolation"] != "isolated" || !slices.Contains([]string{"s", "m", "l"}, tier) {
		return park("manual-size-required", "pending demand requires an operator-selected instance size")
	}
	a, err := tx.Gateways.GetAssignment(ctx, u.Gateway.GatewayID, q.uid)
	if err != nil {
		return nil, err
	}
	if a == nil || a.State != "serving" || a.Slug != *u.Slug {
		return park("assignment-unavailable", "pending demand was parked because the shared assignment fence was unavailable")
	}
	return platformstate.UserActivationLease{"leaseId": newUUIDLike(), "generation": q.generation + 1, "status": "requested", "cause": pending["cause"], "eventKey": pending["eventKey"], "requestedAt": now, "lastActiveAt": observed, "requestedBy": "pending-return-demand", "builderSlug": *u.Slug, "sourceGatewayId": a.GatewayID, "sourceAssignmentEpoch": a.Epoch, "entitlementTier": *key, "sizingTier": tier}, nil
}

var errSizingChanged = errors.New("user changed during sizing lookup")

func (q leaseCommand) apply(ctx context.Context, deps *ServerDeps, dry bool) (map[string]any, error) {
	if q.to != "parked" && q.sizing == "" {
		return q.transition(ctx, deps, dry, "", nil)
	}
	for range 3 {
		u, err := deps.Store.Users.Get(ctx, q.uid)
		if err != nil {
			return nil, err
		}
		if u == nil || u.ActivationLease == nil {
			return nil, leaseConflict("activation lease is missing")
		}
		var key *string
		if q.sizing != "" || u.ActivationLease["pendingDemand"] != nil {
			key, err = deps.lookupSizing(ctx, q.uid)
			if err != nil {
				return nil, err
			}
		}
		out, err := q.transition(ctx, deps, dry, u.Revision, key)
		if !errors.Is(err, errSizingChanged) {
			return out, err
		}
	}
	return nil, leaseConflict(errSizingChanged.Error())
}

// Request a wake without advancing user activity. The caller must commit
// this transaction before returning the retryable hold to placement.
func requestReturnWake(ctx context.Context, tx *platformstate.Store, rt *platformstate.FleetRegistryRecord, now int64, dry bool) error {
	intent, ok := rt.VMHome["idleSleep"].(map[string]any)
	if !ok {
		return leaseConflict("invalid VM sleep receipt")
	}
	if dry || intent["returnRequestedAt"] != nil {
		return nil
	}
	if intent["wakeRequestedAt"] == nil {
		intent["wakeRequestedAt"] = now
	}
	intent["returnRequestedAt"] = now
	return tx.FleetRegistry.Patch(ctx, rt.GatewayID, map[string]any{"vmHome": rt.VMHome}, &platformstate.FleetRegistryFence{Revision: rt.Revision})
}

func (q leaseCommand) transition(ctx context.Context, deps *ServerDeps, dry bool, revision string, key *string) (map[string]any, error) {
	var response map[string]any
	var awaitingWake bool
	err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "disposable-gateway.lease-" + q.to, ReadOnly: dry}, func(tx *platformstate.Store) error {
		awaitingWake = false
		u, err := tx.Users.Get(ctx, q.uid)
		if err != nil {
			return err
		}
		if u == nil || u.ActivationLease == nil {
			return leaseConflict("activation lease is missing")
		}
		if revision != "" && u.Revision != revision {
			return errSizingChanged
		}
		lease := u.ActivationLease
		gen, ok := parseJSONNumberInt64(lease["generation"])
		if !ok || gen != int64(q.generation) || lease["leaseId"] != q.id || asString(lease["targetGatewayId"]) == "" || q.target != "" && lease["targetGatewayId"] != q.target {
			return leaseConflict("activation lease changed")
		}
		cmd := q
		cmd.target = asString(lease["targetGatewayId"])
		if cmd.operation == "" {
			switch cmd.to {
			case "activating", "failed":
				cmd.operation = cmd.canonical("activate")
			case "returning":
				cmd.operation = cmd.canonical("return")
			}
		}
		if err := cmd.checkOperation(ctx, tx); err != nil {
			return err
		}
		response = map[string]any{"uid": q.uid, "leaseId": q.id, "generation": q.generation, "status": q.to}
		if q.sizing != "" {
			if key == nil || *key != q.sizing || lease["status"] != "active" || u.Gateway == nil || u.Gateway.GatewayID != q.target || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
				return leaseConflict("User tier transition authority changed")
			}
			profile, err := tx.Config.GetSizingProfile(ctx, q.sizing)
			if err != nil || profile["isolation"] != "isolated" {
				return leaseConflict("User tier requires an operator-selected VM policy")
			}
			response = map[string]any{"uid": q.uid, "leaseId": q.id, "generation": q.generation, "returnRequested": true}
			if dry {
				return nil
			}
			now := deps.Now().UnixMilli()
			next := maps.Clone(lease)
			next["returnRequestedAt"], next["returnReason"] = now, "tier-change"
			next["pendingDemand"] = map[string]any{"cause": "manual", "observedAt": now, "eventKey": fmt.Sprintf("tier:%s:%d:%s", q.id, q.generation, q.sizing)}
			return tx.Users.SetActivationLease(ctx, q.uid, next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.id, HasGeneration: true, Generation: &q.generation, Statuses: []string{"active"}})
		}
		if q.to != "parked" && lease["status"] == q.to && (q.to != "activating" || lease["activationOperationId"] == cmd.operation) && (q.to != "returning" || lease["returnOperationId"] == cmd.operation) {
			return nil
		}
		from := asString(lease["status"])
		if q.to == "failed" && from != "provisioning" && from != "activating" || q.to != "failed" && from != q.from {
			return leaseConflict("activation lease changed")
		}
		now := deps.Now().UnixMilli()
		snapshot := leaseSnapshot(u)
		next := maps.Clone(snapshot)
		next["status"] = q.to
		var receipt, backup map[string]any
		var home map[string]any
		switch q.to {
		case "activating":
			next["activatingAt"], next["activationOperationId"] = now, cmd.operation
		case "returning":
			if err := cmd.prepareReturn(ctx, tx, lease, now); err != nil {
				return err
			}
			rt, e := tx.FleetRegistry.Get(ctx, cmd.target)
			if e != nil {
				return e
			}
			if rt != nil && rt.VMHome["idleSleep"] != nil {
				awaitingWake = true
				return requestReturnWake(ctx, tx, rt, now, dry)
			}
			next["returningAt"], next["returnOperationId"] = now, cmd.operation
		case "active":
			next["activeAt"] = now
			receipt = cmd.receipt(snapshot, "", now)
			home, backup, err = cmd.homeActivation(ctx, tx, u, now)
			if err != nil {
				return err
			}
		case "failed":
			activation, err := tx.Journal.GetOperation(ctx, cmd.canonical("activate"))
			if err != nil {
				return err
			}
			if activation != nil && (activation.Status == "pending" || activation.Status == "running" || activation.SchedulerHandoff != nil && (activation.SchedulerHandoffReleased == nil || !*activation.SchedulerHandoffReleased) || activation.SourceTransferExecution != nil || activation.SourceRuntimeRecovery != nil) {
				return ownedRefusal("source-recovery-pending", "source recovery is pending")
			}
			next["failedAt"], next["lastError"] = now, map[string]any{"at": now, "code": "activation-migration-failed", "message": q.message, "operationId": cmd.operation}
			receipt = cmd.receipt(snapshot, "", now)
		case "parked":
			next, err = cmd.completeReturn(ctx, tx, u, next, now, key)
			if err != nil {
				return err
			}
			receipt = cmd.receipt(snapshot, u.Gateway.GatewayID, now)
			response = map[string]any{"uid": q.uid, "lease": fields(next, "leaseId", "generation", "status")}
		}
		if dry {
			return nil
		}
		if q.to == "parked" {
			if _, err := MaybeArchiveReturnedHome(ctx, tx, deps, u, next, ""); err != nil {
				return err
			}
		}
		if receipt != nil {
			if err := tx.Users.CreatePlacementReceipt(ctx, q.uid, receipt); err != nil {
				return err
			}
		}
		if backup != nil {
			if err := tx.Journal.CreateOperation(ctx, backup); err != nil {
				return err
			}
		}
		if home != nil {
			if err := tx.Users.Patch(ctx, q.uid, map[string]any{"home": map[string]any{"homeStorage": home}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
				return err
			}
		}
		return tx.Users.SetActivationLease(ctx, q.uid, next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.id, HasGeneration: true, Generation: &q.generation, Statuses: []string{from}})
	})
	if err == nil && awaitingWake {
		return nil, leaseConflict("isolated gateway must wake before changing the return lease")
	}
	return response, err
}
func (q leaseCommand) homeActivation(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, now int64) (map[string]any, map[string]any, error) {
	var home map[string]any
	migration := u.Home.HomeMigration
	proof, _ := migration["proof"].(map[string]any)
	target, _ := migration["target"].(map[string]any)
	disk, _ := u.Home.HomeStorage["disk"].(map[string]any)
	if disk["id"] != nil && target["id"] == disk["id"] && migration["phase"] == "complete" && proof["status"] == "ready" && u.Home.HomeStorage["admittedAt"] == nil && u.Gateway != nil && u.Gateway.GatewayID == q.target {
		home = maps.Clone(u.Home.HomeStorage)
		home["admittedAt"] = now
	}
	archive := u.Home.HomeArchive
	gen, _ := parseJSONNumberInt64(archive["generation"])
	if archive["phase"] != "restored" || archive["targetGatewayId"] != q.target || archive["leaseId"] != q.id || gen != int64(q.generation) || u.ActivationLease["activationOperationId"] != q.canonical("activate") {
		return home, nil, nil
	}
	restored, _ := archive["restoredDisk"].(map[string]any)
	if restored["id"] == nil || restored["source"] == nil || restored["id"] != u.Home.HomeDisk["id"] || restored["source"] != u.Home.HomeDisk["source"] {
		return home, nil, nil
	}
	snapshot, _ := archive["snapshot"].(map[string]any)
	op := asString(archive["operationId"])
	if op == "" || asString(snapshot["id"]) == "" {
		return nil, nil, leaseConflict("invalid restored disk proof")
	}
	id := "release-home-backup-" + op
	prior, err := tx.Journal.GetOperation(ctx, id)
	if err != nil || prior != nil {
		return home, nil, err
	}
	return home, map[string]any{"id": id, "kind": "gateway-vm", "status": "pending", "origin": "automatic", "createdBy": "glm-controller-placement-policy", "createdAt": now, "steps": []any{}, "inputUid": q.uid, "gatewayId": q.target, "input": map[string]any{"action": "release-home-backup", "ownerUid": q.uid, "uid": q.uid, "gatewayId": q.target, "archiveOperationId": op, "snapshotId": snapshot["id"], "activationOperationId": q.canonical("activate")}}, nil
}

func handleLeaseCommand(deps *ServerDeps, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		bad := func(msg string) { writeJSON(w, 400, map[string]any{"error": msg}) }
		if err != nil {
			bad("invalid request")
			return
		}
		gen, ok := parseJSONNumberInt64(body["generation"])
		q := leaseCommand{uid: r.PathValue("uid"), id: asString(body["leaseId"]), generation: int(gen)}
		if strings.TrimSpace(q.id) == "" {
			bad("leaseId is required")
			return
		}
		if !ok || gen < 1 || gen > 9007199254740991 {
			bad("generation must be a positive integer")
			return
		}
		in := MutationInput{Req: r, What: action + " user activation lease", Target: map[string]any{"uid": q.uid}, PreActionStatus: map[string]any{"leaseId": q.id, "generation": q.generation}, Mutation: map[string]any{"kind": action + "-activation-lease"}}
		if action != "advance" {
			q.target = asString(body["targetGatewayId"])
			if q.target == "" {
				bad("targetGatewayId is required")
				return
			}
			in.Target["gatewayId"] = q.target
		}
		if raw, present := body["operationId"]; present && action != "complete" {
			q.operation = asString(raw)
			if strings.TrimSpace(q.operation) == "" {
				bad("operationId must be a non-empty string when given")
				return
			}
		}
		switch action {
		case "sizing-transition":
			q.sizing = strings.TrimSpace(asString(body["sizingKey"]))
			if q.sizing == "" {
				bad("sizingKey is required")
				return
			}
			q.from, q.to = "active", "active"
			in.Why = "the user's sizing profile changed while active"
			in.PreActionStatus["status"] = "active"
			in.Mutation = map[string]any{"kind": "request-sizing-transition", "sizingKey": q.sizing}
		case "advance":
			q.from, q.to = asString(body["fromStatus"]), asString(body["toStatus"])
			if !(q.from == "provisioning" && (q.to == "activating" || q.to == "active") || q.from == "activating" && q.to == "active" || q.from == "active" && q.to == "returning") {
				bad("invalid activation lease transition")
				return
			}
			in.Why = "placement automation advanced the lease"
			in.PreActionStatus["status"] = q.from
			in.Mutation["toStatus"], in.Mutation["operationId"] = q.to, body["operationId"]
		case "complete":
			q.from, q.to = "returning", "parked"
			if parked, ok := body["parked"]; ok {
				if parked != true {
					bad("parked must be true when given")
					return
				}
				q.parked = true
			}
			in.Why = "the user returned from the isolated gateway"
			in.PreActionStatus["status"] = q.from
			in.Mutation["parked"] = q.parked
		case "fail":
			q.to = "failed"
			q.message = asString(body["message"])
			if strings.TrimSpace(q.message) == "" {
				bad("message is required")
				return
			}
			if q.operation == "" {
				q.operation = q.canonical("activate")
			}
			in.Why = "the activation migration failed"
			in.Mutation["operationId"] = q.operation
		}
		respondMutationOutcome(w, r, deps.Auditor, in, 200, func() (bool, int, any, error) { _, err := q.apply(r.Context(), deps, true); return false, 0, nil, err }, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			result, err := q.apply(r.Context(), deps, false)
			return result, MutationClassification{}, err
		})
	}
}

func leaseOwned(user *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, assignment *platformstate.GatewayAssignment, leaseID string, generation int) bool {
	if user == nil || root == nil || assignment == nil || user.Gateway == nil || root.Allocation == nil {
		return false
	}
	lease := user.ActivationLease
	gen, ok := parseJSONNumberInt64(lease["generation"])
	alloc := root.Allocation
	return ok && int64(generation) == gen && lease["leaseId"] == leaseID && lease["status"] == "active" && lease["targetGatewayId"] == root.GatewayID &&
		user.Gateway.GatewayID == root.GatewayID && root.GatewayClass == "isolated" && ptrStringValue(root.OwnerUID) == user.UID && root.RetirementClaim == nil &&
		alloc.Kind == "disposable-builder" && alloc.ClaimedByUID == user.UID && alloc.Generation == generation && alloc.LeaseID == leaseID &&
		assignment.GatewayID == root.GatewayID && assignment.UID == user.UID && assignment.State == "serving"
}
