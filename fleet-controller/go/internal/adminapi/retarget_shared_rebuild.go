package adminapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type sharedRetarget struct {
	inventory                []platformstate.AgentStoreRecord
	resetInventory           bool
	cleanup                  *RetargetStores
	cleanupPlan              map[string]any
	fence                    map[string]any
	op                       *platformstate.OperationRecord
	uid, slug, from, old, to string
	epoch                    int
	prior                    platformstate.GatewayAssignment
	transfer                 *platformstate.ScheduleTransfer
	plan                     map[string]any
}

func sharedEmpty(rt *platformstate.FleetRegistryRecord, slug string) bool {
	if rt == nil {
		return false
	}
	for _, k := range []string{"mountedCustomers", "migratingIn"} {
		if k == "migratingIn" && rt.Heartbeat[k] == nil {
			continue
		}
		members, ok := rt.Heartbeat[k].([]any)
		if !ok || slices.Contains(members, any(slug)) {
			return false
		}
	}
	return true
}

// replacementSharedTarget names a Shared gateway that can take over a parked
// rebuild whose target bound the stores and no longer lists the tenant. A
// Shared target evicts an import when its pin expires and then refuses every
// repeat of the restore. It is empty when the move resumes where it is.
func replacementSharedTarget(ctx context.Context, deps *ServerDeps, op *platformstate.OperationRecord) (string, error) {
	s := &sharedRetarget{op: op}
	if deps.SharedTargetHolds == nil || s.validate() != nil || rollbackNumber(rebuildMap(op.RestoreAttempt["freshRuntimeStoreReceipt"])["boundAt"]) <= 0 {
		return "", nil
	}
	pod := asString(rebuildMap(op.Input["plannedSharedRestore"])["targetPodUid"])
	if holds, err := deps.SharedTargetHolds(ctx, s.old, pod, s.slug); err != nil || holds {
		return "", nil
	}
	var to string
	err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "select-shared-rebuild-replacement", ReadOnly: true}, func(tx *platformstate.Store) error {
		roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
		if err != nil {
			return err
		}
		now := deps.Now().UnixMilli()
		for _, root := range roots {
			if root.GatewayID == s.from || root.GatewayID == s.old {
				continue
			}
			if _, err := readSharedRetarget(ctx, tx, op.ID, root.GatewayID, now); err != nil {
				var refusal *HTTPRefusalError
				if !errors.As(err, &refusal) {
					return err
				}
				continue
			}
			if (placementRequest{id: root.GatewayID, expected: math.MaxInt64}).checkLoad(ctx, tx, &root, now) == nil {
				to = root.GatewayID
				return nil
			}
		}
		return nil
	})
	return to, err
}

func (s *sharedRetarget) validate() error {
	op := s.op
	i, a, rec := op.Input, op.RestoreAttempt, op.SourceRuntimeRecovery
	if op.Kind != "migrate-user" || op.Status != "pending" || op.StartedAt != nil || op.CompletedAt != nil || ptrStringValue(op.Origin) != "automatic" || i["durableRebuild"] != true || i["source"] != "continuous-placement-policy" || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.RolledBack != nil && *op.RolledBack || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased || op.SchedulerHandoffLost != nil || rollbackNumber(op.StallPark["parkedAt"]) <= 0 || op.StallPark["resumedAt"] != nil {
		return rebuildConflict("An uncommitted, parked automatic Shared rebuild is required")
	}
	s.uid, s.slug, s.from, s.old = asString(i["uid"]), asString(i["userSlug"]), asString(i["fromGatewayId"]), asString(i["toGatewayId"])
	s.epoch = int(rollbackNumber(i["expectedSourceEpoch"]))
	plan := rebuildMap(i["plannedSharedRestore"])
	if s.epoch < 0 || s.epoch >= 9007199254740991 || s.uid == "" || s.slug == "" || op.InputUID != nil && *op.InputUID != s.uid || op.GatewayID != nil && *op.GatewayID != s.old || !strings.HasPrefix(s.from, "shared-") || !strings.HasPrefix(s.old, "shared-") || s.from == s.old || s.from == s.to || s.old == s.to || asString(i["sourcePodUid"]) == "" || asString(i["sourcePodName"]) == "" || asString(plan["targetPodUid"]) == "" || asString(plan["targetPodName"]) == "" || plan["targetPodUid"] == i["sourcePodUid"] || i["targetInstanceId"] != nil || i["sourceInstanceId"] != nil {
		return rebuildConflict("Expected a distinct Shared gateway and exact writer selection")
	}
	if a["phase"] != "dispatched" || a["freshRuntimeStores"] != true || a["gatewayId"] != s.old || a["fromGatewayId"] != s.from || a["uid"] != s.uid || a["slug"] != s.slug || a["operationId"] != op.ID || rollbackNumber(a["assignmentEpoch"]) != int64(s.epoch+1) || !reflect.DeepEqual(a["targetRelease"], i["targetRelease"]) || !reflect.DeepEqual(a["plannedSharedRestore"], plan) || a["expectedSystemConfigCommit"] != rec["expectedSystemConfigCommit"] || !reflect.DeepEqual(a["workspaceCommits"], rec["workspaceCommits"]) {
		return rebuildConflict("Shared rebuild restore attempt no longer matches its current target")
	}
	ex := rebuildMap(rec["sharedSourceExclusionConfirmed"])
	if rec["kind"] != "durable-rebuild" || rec["sharedSourceRollback"] != nil || rollbackNumber(rec["sourceEpoch"]) != int64(s.epoch) || !configRevisionPattern.MatchString(asString(rec["expectedSystemConfigCommit"])) || !validWorkspace(rebuildMap(rec["workspaceCommits"])) || rollbackNumber(rec["savedAt"]) <= 0 || rollbackNumber(rec["flushStartedAt"]) <= 0 || ex["podUid"] != i["sourcePodUid"] || !reflect.DeepEqual(ex, rec["sharedSourceExclusionStarted"]) || !reflect.DeepEqual(ex, a["sharedSourceExclusion"]) {
		return rebuildConflict("Shared rebuild source exclusion is unconfirmed")
	}
	return nil
}
func (s *sharedRetarget) custody(ctx context.Context, tx *platformstate.Store) (*platformstate.PlatformUserRecord, error) {
	invalid := rebuildConflict("Shared rebuild owner or fences changed")
	op := s.op
	u, err := tx.Users.Get(ctx, s.uid)
	if err != nil {
		return nil, err
	}
	if u == nil || ptrStringValue(u.Slug) != s.slug || u.Gateway == nil || u.Gateway.GatewayID != s.from || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || !AccountAllowsInteractiveAccess(u) || u.Fences.Migration["operationId"] != op.ID || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
		return nil, invalid
	}
	retired, err := ConfirmedSchedulerRetirement(ctx, tx, *u)
	if err != nil {
		return nil, err
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, s.uid, "", []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	attempt := maps.Clone(op.RestoreAttempt)
	delete(attempt, "freshRuntimeStoreReceipt")
	if !retired || len(active) != 1 || active[0].ID != op.ID || !reflect.DeepEqual(attempt, u.Fences.RestoreFence) && !reflect.DeepEqual(op.RestoreAttempt, u.Fences.RestoreFence) || !reflect.DeepEqual(attempt["rebuildActivationScope"], RebuildActivationScope(u)) {
		return nil, invalid
	}
	stores, err := tx.AgentStores.List(ctx, s.uid)
	if err != nil {
		return nil, err
	}
	// Binding the target's stores removes the record of an excluded agent
	// that the target does not serve. The receipt still names its store.
	known := slices.Clone(stores)
	replaced, _ := rebuildMap(op.RestoreAttempt["freshRuntimeStoreReceipt"])["sourceAnchors"].([]any)
	for _, raw := range replaced {
		row := rebuildMap(raw)
		known = append(known, platformstate.AgentStoreRecord{Kind: asString(row["kind"]), AgentID: asString(row["agentId"])})
	}
	agents, err := SharedRebuildRoster(u, known)
	if err != nil || rebuildDigest(agents) != rebuildDigest(rebuildMap(attempt["sharedSourceExclusion"])["excludedAgentIds"]) {
		return nil, rebuildConflict("Shared rebuild agent roster changed")
	}
	s.fence = u.Fences.RestoreFence
	if err = s.readInventory(effectiveShard(u.AgentStoreShardID), stores, agents); err != nil {
		return nil, err
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, s.uid)
	if err != nil {
		return nil, err
	}
	if len(rows) != 2 {
		return nil, invalid
	}
	for _, row := range rows {
		if row.Slug != s.slug || ptrStringValue(row.UpdatedByOperationID) != op.ID || row.SharedSurgeForwardRecovery != nil {
			return nil, invalid
		}
		switch {
		case row.GatewayID == s.from && row.Epoch == s.epoch && row.State == "quiescing":
		case row.GatewayID == s.old && row.Epoch == s.epoch+1 && row.State == "migrating":
			s.prior = row
		default:
			return nil, invalid
		}
	}
	s.transfer, err = tx.ScheduleTransfers.Get(ctx, s.uid, "mig-"+op.ID)
	if err != nil {
		return nil, err
	}
	t := s.transfer
	if t == nil || t.SourceGatewayID != s.from || t.TargetGatewayID != s.old || t.Slug != s.slug || t.SnapshotAt != rollbackNumber(op.SourceRuntimeRecovery["savedAt"]) || t.RestoredAt != 0 || t.RestoredTo != "" || rebuildMap(t.NativeExport["snapshot"])["operationId"] != t.MigrationID {
		return nil, rebuildConflict("Schedule transfer missing, changed, or already restored")
	}
	rt, err := tx.FleetRegistry.Get(ctx, s.old)
	if err != nil {
		return nil, err
	}
	if !sharedEmpty(rt, s.slug) {
		return nil, rebuildConflict("Current target may still mount the tenant")
	}
	return u, nil
}
func readSharedRetarget(ctx context.Context, tx *platformstate.Store, id, to string, now int64) (*sharedRetarget, error) {
	op, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, rebuildRefusal(404, "Operation not found")
	}
	s := &sharedRetarget{op: op, to: to}
	if err = s.validate(); err != nil {
		return nil, err
	}
	u, err := s.custody(ctx, tx)
	if err != nil {
		return nil, err
	}
	for _, gw := range []string{s.from, s.old, to} {
		root, err := tx.Gateways.GetRoot(ctx, gw)
		if err != nil {
			return nil, err
		}
		if root == nil || root.GatewayClass != "shared" || effectiveShard(root.AgentStoreShardID) != effectiveShard(u.AgentStoreShardID) {
			return nil, rebuildConflict("Retarget must remain in the same agent-store cell")
		}
	}
	rt, err := tx.FleetRegistry.Get(ctx, to)
	if err != nil {
		return nil, err
	}
	invalid := rebuildConflict("Expected a fresh, ready single-writer Shared target with a verified release distinct from the source")
	if !sharedEmpty(rt, s.slug) || rt.Release <= 0 {
		return nil, invalid
	}
	pods, _ := rt.Kubernetes["pods"].([]any)
	if len(pods) != 1 {
		return nil, invalid
	}
	pod := rebuildMap(pods[0])
	if pod["uid"] == op.Input["sourcePodUid"] || pod["uid"] == rebuildMap(op.Input["plannedSharedRestore"])["targetPodUid"] {
		return nil, invalid
	}
	rel, err := tx.Gateways.GetRelease(ctx, to, rt.Release)
	if err != nil {
		return nil, err
	}
	if rel == nil || !sourceSHAPattern.MatchString(asString(rel.Payload["openclawSourceSha"])) || rel.PayloadHash == rebuildMap(op.Input["sourceRelease"])["payloadHash"] {
		return nil, invalid
	}
	if _, err := RecoveryImages(rel.Payload); err != nil {
		return nil, invalid
	}
	pin := map[string]any{"release": int64(rt.Release), "payloadHash": rel.PayloadHash, "openclawSourceSha": rel.Payload["openclawSourceSha"]}
	root, runtime, _, err := ReadSharedWriter(ctx, tx, to, asString(pod["uid"]), asString(pod["name"]), pin, false, now)
	if err != nil {
		return nil, err
	}
	if !ReadyForPlacement(root, runtime, now) {
		return nil, invalid
	}
	s.plan = map[string]any{"operationId": id, "uid": s.uid, "slug": s.slug, "fromGatewayId": s.from, "oldTargetGatewayId": s.old, "toGatewayId": s.to, "sourceAssignmentEpoch": s.epoch, "targetAssignmentEpoch": s.epoch + 1, "parkedAt": op.StallPark["parkedAt"], "oldTargetRelease": op.Input["targetRelease"], "targetRelease": pin, "plannedSharedRestore": map[string]any{"targetPodUid": pod["uid"], "targetPodName": pod["name"]}}
	if s.cleanup != nil {
		s.plan["uncommittedFreshStoreCleanup"] = s.cleanupPlan
	}
	return s, nil
}

func (s *sharedRetarget) apply(ctx context.Context, tx *platformstate.Store, actor, reason, audit string, now int64, cleaned map[string]any) (map[string]any, error) {
	op, t, b := s.op, s.transfer, s.prior
	if s.cleanup != nil && cleaned == nil || audit == "" || actor == "" || reason == "" {
		return nil, rebuildConflict("Retarget requires an audited request")
	}
	if err := tx.Gateways.DeleteAssignment(ctx, s.old, s.uid, &platformstate.GatewayAssignmentFence{Revision: b.Revision, Epoch: &b.Epoch, States: []string{"migrating"}}); err != nil {
		return nil, err
	}
	if err := s.restoreInventory(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.Users.SetFence(ctx, s.uid, "restoreFence", platformstate.Clear, s.fence); err != nil {
		return nil, err
	}
	if err := tx.ScheduleTransfers.Patch(ctx, s.uid, t.MigrationID, map[string]any{"targetGatewayId": s.to}, t.Revision); err != nil {
		return nil, err
	}
	saved := maps.Clone(op.SourceRuntimeRecovery)
	delete(saved, "targetPreflight")
	delete(saved, "targetSchedulerMigrationId")
	i := maps.Clone(op.Input)
	i["retargetedFrom"] = map[string]any{"toGatewayId": s.old, "targetRelease": i["targetRelease"], "plannedSharedRestore": i["plannedSharedRestore"], "auditId": audit, "at": now}
	if cleaned != nil {
		rebuildMap(i["retargetedFrom"])["uncommittedFreshStoreCleanup"] = cleaned
	}
	i["toGatewayId"], i["targetRelease"], i["plannedSharedRestore"] = s.to, s.plan["targetRelease"], s.plan["plannedSharedRestore"]
	park := maps.Clone(op.StallPark)
	park["resumedAt"], park["resumedBy"], park["resumeReason"], park["resumeAuditId"] = now, actor, reason, audit
	patch := map[string]any{"gatewayId": s.to, "input": i, "restoreAttempt": platformstate.Clear, "schedulerHandoff": platformstate.Clear, "schedulerHandoffReleased": platformstate.Clear, "sourceRuntimeRecovery": saved, "output": map[string]any{"sharedRebuildVersion": "1", "phase": "saved"}, "lastProgressAt": now, "stallPark": park, "waitingOn": platformstate.Clear, "nextAttemptAt": now}
	if err := tx.Journal.PatchOperation(ctx, op.ID, patch, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"pending"}, HasStartedAt: true}); err != nil {
		return nil, err
	}
	out := maps.Clone(s.plan)
	out["auditId"], out["park"] = audit, park
	if cleaned != nil {
		out["uncommittedFreshStoreCleanupResult"] = cleaned
	}
	return out, nil
}

func handleRetargetSharedRebuild(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeClientError(w, 403, "forbidden", "Operator identity required")
			return
		}
		body, err := decodeJSONObjectBody(r)
		to, reason := asString(body["toGatewayId"]), strings.TrimSpace(asString(body["reason"]))
		if err != nil || len(body) != 2 || !strings.HasPrefix(to, "shared-") || !isValidGatewayID(to) || !boundedAutomationText(reason, 500) {
			writeClientError(w, 400, errInvalidRequest, "A valid shared-* toGatewayId and reason (1-500 chars) are required with no extra fields")
			return
		}
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "Store unavailable")
			return
		}
		retargetSharedRebuild(w, r, deps, actor.UID, r.PathValue("id"), to, reason, "")
	}
}

// retargetSharedRebuild serves the retarget route. The resume route calls it
// with via set, which the audit record keeps.
func retargetSharedRebuild(w http.ResponseWriter, r *http.Request, deps *ServerDeps, actor, id, to, reason, via string) {
	ctx := r.Context()
	var s *sharedRetarget
	err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "preview-shared-rebuild-retarget", ReadOnly: true}, func(tx *platformstate.Store) error {
		var e error
		s, e = readSharedRetarget(ctx, tx, id, to, deps.Now().UnixMilli())
		return e
	})
	if err != nil {
		if !RespondAuditOrRefusalError(w, err) {
			writeClientError(w, 500, errInternalError, "Shared rebuild preview unavailable")
		}
		return
	}
	plan := s.plan
	target := map[string]any{"operationId": id, "uid": s.uid, "fromGatewayId": s.from, "oldTargetGatewayId": s.old, "toGatewayId": to}
	if s.cleanup != nil {
		target["uncommittedFreshStoreCleanup"] = s.cleanupPlan
	}
	mutation := maps.Clone(plan)
	mutation["kind"] = "retarget-shared-rebuild"
	before := map[string]any{"parkedAt": plan["parkedAt"], "toGatewayId": s.old, "targetRelease": plan["oldTargetRelease"]}
	if via != "" {
		before["requestedAs"], before["targetListsTenant"] = via, false
	}
	input := MutationInput{Req: r, What: "retarget a parked automatic Shared rebuild", Why: reason, Target: target, PreActionStatus: before, Mutation: mutation, IdempotencyScope: fmt.Sprintf("retarget-shared-rebuild:%s:%d:%s", id, rollbackNumber(plan["parkedAt"]), to)}
	respondMutationOutcome(w, r, deps.Auditor, input, 202, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
		cleaned, err := s.clean(ctx, deps)
		if err != nil {
			return nil, MutationClassification{}, err
		}
		var out map[string]any
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin-retarget-shared-rebuild"}, func(tx *platformstate.Store) error {
			now := deps.Now().UnixMilli()
			current, err := readSharedRetarget(ctx, tx, id, to, now)
			if err != nil {
				return err
			}
			if err = s.verifyScope(current); err != nil {
				return err
			}
			out, err = current.apply(ctx, tx, actor, reason, claim.AuditID, now, cleaned)
			return err
		})
		return out, MutationClassification{}, err
	})
}

func SharedRebuildRoster(u *platformstate.PlatformUserRecord, rows []platformstate.AgentStoreRecord) ([]string, error) {
	slug := ptrStringValue(u.Slug)
	agents := append([]string{"octogee-" + slug + "-coach"}, u.Agents.AgentIDs...)
	if id := u.OpenClaw.AgentID; id != "" {
		agents = append(agents, id)
	}

	for _, row := range rows {
		if row.Kind == "agent" && row.AgentID != "octogee-unmatched-route" {
			agents = append(agents, row.AgentID)
		}
	}
	slices.Sort(agents)
	agents = slices.Compact(agents)
	if len(agents) > 512 {
		return nil, rebuildConflict("Invalid Shared agent roster")
	}
	for _, id := range agents {
		if !migration.AgentForSlug(id, slug) {
			return nil, rebuildConflict("Invalid Shared agent roster")
		}
	}
	return agents, nil
}
func RebuildActivationScope(u *platformstate.PlatformUserRecord) any {
	l := u.ActivationLease
	if len(l) == 0 {
		return nil
	}
	return map[string]any{"leaseId": l["leaseId"], "generation": l["generation"], "status": l["status"], "targetGatewayId": l["targetGatewayId"]}
}
