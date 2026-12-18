package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type RollbackGuest struct {
	Root       *platformstate.GatewayRoot
	Runtime    *platformstate.FleetRegistryRecord
	Release    *platformstate.GatewayRelease
	Assignment *platformstate.GatewayAssignment
}
type RollbackScope struct {
	Op                   *platformstate.OperationRecord
	User                 *platformstate.PlatformUserRecord
	Source, Target       RollbackGuest
	Plan, Receipt, Disks map[string]any
	Phase                string
	inventory            string
}

func (s *RollbackScope) RestartFence(id string) map[string]any {
	if s.Receipt == nil {
		return nil
	}
	return map[string]any{"gatewayId": id, "kind": "parked-durable-rebuild-rollback", "attemptId": s.Op.ID, "auditId": s.Receipt["auditId"], "startedAt": s.Receipt["startedAt"], "phase": "owned"}
}
func (s *RollbackScope) Recreated() map[string]any {
	c := rebuildMap(s.Receipt["sourceRecreation"])
	if c["phase"] != "created" {
		return nil
	}
	return c
}
func (s *RollbackScope) BootDiskID(role string) any {
	if c := s.Recreated(); role == "source" && c != nil {
		return c["bootDiskId"]
	}
	return s.Disks[role+"BootDiskId"]
}
func rollbackNumber(v any) int64 {
	n, ok := parseJSONNumberInt64(v)
	if !ok || n < 0 || n > 9007199254740991 {
		return -1
	}
	return n
}
func rollbackGuestRecoveryBlocked(role string, rt *platformstate.FleetRegistryRecord) bool {
	if role == "target" {
		return vmhealth.HeldCandidateBootRecoveryBlocked(rt)
	}
	return vmhealth.BootRecoveryBlocked(rt)
}

func (s *RollbackScope) guest(ctx context.Context, tx *platformstate.Store, role, id string, paused bool) (RollbackGuest, error) {
	var out RollbackGuest
	invalid := rebuildConflict("Original Builder or candidate custody changed")
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return out, err
	}
	u := s.User
	if root == nil || root.GatewayClass != "isolated" || root.Allocation == nil || root.Allocation.EphemeralHomeGiB != nil || root.Allocation.ClaimedByUID != u.UID || ptrStringValue(root.OwnerUID) != u.UID || ptrStringValue(root.BuilderSlug) != *u.Slug || root.RetirementClaim != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || !reflect.DeepEqual(root.RuntimeRestartFence, s.RestartFence(id)) {
		return out, invalid
	}
	if paused && (root.DesiredStatus != "paused" || root.UpdatedBy != s.Op.ID) || !paused && root.DesiredStatus != "running" {
		return out, invalid
	}
	if l := u.ActivationLease; l != nil && (root.Allocation.LeaseID != l["leaseId"] || int64(root.Allocation.Generation) != rollbackNumber(l["generation"])) {
		return out, invalid
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return out, err
	}
	saved := rebuildMap(s.Op.SourceRuntimeRecovery[role])
	guest := map[string]any{"instanceId": saved["instanceId"], "instanceName": saved["name"], "zone": saved["zone"]}
	if c := s.Recreated(); role == "source" && c != nil {
		guest = map[string]any{"instanceId": c["instanceId"], "instanceName": c["instanceName"], "zone": c["zone"]}
	}
	if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.Release != root.DesiredRelease || rollbackGuestRecoveryBlocked(role, rt) || rt.VMStopOnPark != nil || rt.VMInstance["ownerUid"] != u.UID || rt.VMInstance["builderSlug"] != *u.Slug || !numericDiskID.MatchString(asString(rt.VM["instanceId"])) || saved["instanceId"] != s.Op.Input[role+"InstanceId"] || rt.VM["instanceId"] != guest["instanceId"] || rt.VM["instanceName"] != guest["instanceName"] || rt.VM["zone"] != guest["zone"] {
		return out, invalid
	}
	rel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return out, err
	}
	if rel == nil || !sourceSHAPattern.MatchString(asString(rel.Payload["openclawSourceSha"])) || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return out, invalid
	}
	a, err := tx.Gateways.GetAssignment(ctx, id, u.UID)
	if err != nil {
		return out, err
	}
	if a != nil && (ptrStringValue(a.UpdatedByOperationID) != s.Op.ID || a.Slug != *u.Slug || a.SharedSurgeForwardRecovery != nil) {
		return out, invalid
	}
	return RollbackGuest{Root: root, Runtime: rt, Release: rel, Assignment: a}, nil
}
func (s *RollbackScope) validateSource(ctx context.Context, tx *platformstate.Store) error {
	op, u := s.Op, s.User
	invalid := rebuildConflict("Original Builder storage, scheduler or VM operation changed")
	schedule, err := tx.ScheduleTransfers.Get(ctx, u.UID, "mig-"+op.ID)
	if err != nil {
		return err
	}
	if schedule == nil || schedule.Slug != *u.Slug || schedule.SourceGatewayID != s.Source.Root.GatewayID || schedule.TargetGatewayID != s.Target.Root.GatewayID || schedule.RestoredTo != "" || schedule.RestoredAt != 0 || rebuildMap(schedule.NativeExport["snapshot"])["operationId"] != schedule.MigrationID {
		return invalid
	}
	stores, err := tx.AgentStores.List(ctx, u.UID)
	if err != nil {
		return err
	}
	var inventory []string
	agents := 0
	for _, store := range stores {
		if ptrStringValue(store.GatewayID) != s.Source.Root.GatewayID || store.AssignmentEpoch != nil && *store.AssignmentEpoch != s.Source.Assignment.Epoch {
			return invalid
		}
		var name any
		switch store.Kind {
		case "agent":
			name = store.AgentID
			agents++
		case "auxiliary":
			name = store.Family
		case "gateway-state":
		default:
			return invalid
		}
		raw, err := json.Marshal([]any{store.Kind, name, store.Schema, store.StoreID})
		if err != nil {
			return err
		}
		inventory = append(inventory, string(raw))
	}
	if agents == 0 {
		return invalid
	}
	slices.Sort(inventory)
	s.inventory = rebuildDigest(inventory)
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"running"})
	if err != nil {
		return err
	}
	for _, other := range active {
		if other.Kind != "gateway-vm" {
			continue
		}
		for _, gateway := range []string{ptrStringValue(other.GatewayID), asString(other.Input["gatewayId"]), asString(other.Input["expectedGatewayId"])} {
			if gateway == s.Source.Root.GatewayID || gateway == s.Target.Root.GatewayID || other.Input["ownerUid"] == u.UID {
				return invalid
			}
		}
	}
	return nil
}
func ReadRollback(ctx context.Context, tx *platformstate.Store, id string, active bool) (*RollbackScope, error) {
	invalid := rebuildConflict("A parked, uncommitted isolated rebuild with the original stores is required")
	op, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	if op == nil || !previewIDPattern.MatchString(id) || op.Kind != "migrate-user" || ptrStringValue(op.Origin) != "operator" || op.Input["durableRebuild"] != true || op.Input["source"] != rebuildSource || op.Input["sourcePodUid"] != nil || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil || op.SourceRuntimeRecovery["kind"] != "durable-rebuild" || op.RestoreAttempt["phase"] != "dispatched" || op.RestoreAttempt["freshRuntimeStoreReceipt"] != nil || op.RestoreAttempt["freshRuntimeStores"] != true || op.RestoreAttempt["operationId"] != id {
		return nil, invalid
	}
	i, dispatch := op.Input, op.RestoreAttempt
	uid, from, to := asString(i["uid"]), asString(i["fromGatewayId"]), asString(i["toGatewayId"])
	epoch, at := rollbackNumber(i["expectedSourceEpoch"]), rollbackNumber(op.StallPark["parkedAt"])
	if epoch < 0 || epoch >= 9007199254740991 || at < 0 || from == to || !isValidGatewayID(from) || !isValidGatewayID(to) || uid == "" || ptrStringValue(op.InputUID) != uid || dispatch["uid"] != uid || dispatch["slug"] != i["userSlug"] || dispatch["gatewayId"] != to || dispatch["fromGatewayId"] != from || rollbackNumber(dispatch["assignmentEpoch"]) != epoch+1 || !reflect.DeepEqual(dispatch["targetRelease"], i["targetRelease"]) {
		return nil, invalid
	}
	s := &RollbackScope{Op: op, Receipt: rebuildMap(op.SourceRuntimeRecovery["parkedRollback"]), Disks: rebuildMap(op.SourceRuntimeRecovery["disks"]), Plan: map[string]any{"operationId": id, "uid": uid, "sourceGatewayId": from, "targetGatewayId": to, "sourceAssignmentEpoch": epoch, "targetAssignmentEpoch": epoch + 1, "parkedAt": at}}
	s.Phase = asString(s.Receipt["phase"])
	if active {
		if op.Status != "running" && op.Status != "pending" || (op.Status == "running") != (op.StartedAt != nil) || !slices.Contains([]string{"armed", "target-excluded", "scheduler-resumed", "ingress-resumed"}, s.Phase) || op.StallPark["resumedAt"] == nil || asString(s.Receipt["auditId"]) == "" || s.Receipt["auditId"] != op.StallPark["resumeAuditId"] || rebuildDigest(s.Receipt["plan"]) != rebuildDigest(s.Plan) {
			return nil, invalid
		}
	} else if s.Receipt != nil || op.Status != "pending" || op.StartedAt != nil || op.StallPark["resumedAt"] != nil {
		return nil, invalid
	}
	u, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if u == nil || u.Gateway == nil || u.Gateway.GatewayID != from || u.Slug == nil || *u.Slug != i["userSlug"] || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || !AccountAllowsInteractiveAccess(u) {
		return nil, invalid
	}
	f := u.Fences
	if f.Migration["operationId"] != id || f.ComputerRecovery["operationId"] != id || f.ComputerRecovery["gatewayId"] != from || f.ComputerRecovery["instanceId"] != i["sourceInstanceId"] || rollbackNumber(f.ComputerRecovery["assignmentEpoch"]) != epoch || f.RuntimeResetPending() || f.PendingNativeSchedulerRetirement != nil || active && f.RestoreFence != nil || !active && !reflect.DeepEqual(f.RestoreFence, dispatch) {
		return nil, invalid
	}
	if l := u.ActivationLease; l != nil {
		if l["status"] != "active" || l["targetGatewayId"] != from || l["returnRequestedAt"] != nil || l["returnOperationId"] != nil || !reflect.DeepEqual(dispatch["rebuildActivationScope"], map[string]any{"leaseId": l["leaseId"], "generation": l["generation"], "status": "active", "targetGatewayId": from}) {
			return nil, invalid
		}
	} else if dispatch["rebuildActivationScope"] != nil {
		return nil, invalid
	}
	s.User = u
	before := !active || s.Phase == "armed"
	s.Source, err = s.guest(ctx, tx, "source", from, before)
	if err != nil {
		return nil, err
	}
	s.Target, err = s.guest(ctx, tx, "target", to, active)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	a, b := s.Source.Assignment, s.Target.Assignment
	if a == nil || int64(a.Epoch) != epoch || before && (len(rows) != 2 || a.State != "quiescing" || b == nil || b.State != "migrating" || int64(b.Epoch) != epoch+1) || !before && (len(rows) != 1 || a.State != "serving" || b != nil) {
		return nil, invalid
	}
	if err = s.validateSource(ctx, tx); err != nil {
		return nil, err
	}
	if err = s.validateDisks(before); err != nil {
		return nil, err
	}
	return s, nil
}
func (s *RollbackScope) validateDisks(before bool) error {
	invalid := rebuildConflict("Builder rollback disk, release or store receipt changed")
	op, source, target := s.Op, s.Source.Release, s.Target.Release
	marker := rebuildMap(s.Target.Runtime.VMHome["durableRebuildCandidate"])
	p := rebuildMap(op.RestoreAttempt["durableRebuildHomePromotion"])
	pin := rebuildMap(op.Input["targetRelease"])
	if marker["phase"] != "preparing" || marker["uid"] != s.User.UID || marker["sourceGatewayId"] != source.GatewayID || marker["sourceAssignmentEpoch"] != op.Input["expectedSourceEpoch"] || marker["instanceId"] != op.Input["targetInstanceId"] || !reflect.DeepEqual(marker["targetRelease"], pin) || pin["payloadHash"] != target.PayloadHash || pin["openclawSourceSha"] != target.Payload["openclawSourceSha"] || rollbackNumber(pin["release"]) != int64(target.Release) {
		return invalid
	}
	if !ValidRebuildDisk(s.User.Home.HomeDisk) || !ValidRebuildDisk(rebuildMap(marker["home"])) || !reflect.DeepEqual(p["sourceHome"], s.User.Home.HomeDisk) || !reflect.DeepEqual(p["targetHome"], marker["home"]) || p["sourceInstanceId"] != op.Input["sourceInstanceId"] || p["targetInstanceId"] != op.Input["targetInstanceId"] || p["sourceInstanceId"] == p["targetInstanceId"] || s.Disks["sourceHomeDiskId"] != s.User.Home.HomeDisk["id"] || s.Disks["targetHomeDiskId"] != rebuildMap(marker["home"])["id"] {
		return invalid
	}
	ids := map[string]bool{}
	for _, key := range []string{"sourceHomeDiskId", "sourceBootDiskId", "targetHomeDiskId", "targetBootDiskId"} {
		v := asString(s.Disks[key])
		if !numericDiskID.MatchString(v) || ids[v] {
			return invalid
		}
		ids[v] = true
	}
	if r := s.Receipt; r != nil {
		if r["sourceStoreInventoryHash"] != s.inventory || r["sourcePayloadHash"] != source.PayloadHash || r["sourceOpenClawBuild"] != source.Payload["openclawSourceSha"] || rollbackNumber(r["sourceRelease"]) != int64(source.Release) {
			return invalid
		}
		if c := rebuildMap(r["sourceRecreation"]); c != nil && (before || c["homeDiskId"] != s.Disks["sourceHomeDiskId"] || c["phase"] == "created" && (!numericDiskID.MatchString(asString(c["instanceId"])) || c["instanceId"] == p["sourceInstanceId"] || !numericDiskID.MatchString(asString(c["bootDiskId"])) || ids[asString(c["bootDiskId"])])) {
			return invalid
		}
		x := rebuildMap(r["targetExclusion"])
		if before && x != nil || !before && (x["status"] != "TERMINATED" || x["instanceId"] != p["targetInstanceId"] || x["homeDiskId"] != s.Disks["targetHomeDiskId"] || x["bootDiskId"] != s.Disks["targetBootDiskId"] || rollbackNumber(x["observedAt"]) < rollbackNumber(r["startedAt"])) {
			return invalid
		}
	}
	return nil
}
func (s *RollbackScope) arm(ctx context.Context, tx *platformstate.Store, actor, reason, audit string, now int64) error {
	op := s.Op
	if actor == "" || audit == "" || now < rollbackNumber(s.Plan["parkedAt"]) {
		return rebuildConflict("Missing rollback approval")
	}
	s.Receipt = map[string]any{"phase": "armed", "plan": s.Plan, "sourceRelease": s.Source.Release.Release, "sourcePayloadHash": s.Source.Release.PayloadHash, "sourceOpenClawBuild": s.Source.Release.Payload["openclawSourceSha"], "sourceStoreInventoryHash": s.inventory, "startedAt": now, "auditId": audit}
	for _, g := range []RollbackGuest{s.Source, s.Target} {
		if err := tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, g.Root.GatewayID, nil, s.RestartFence(g.Root.GatewayID)); err != nil {
			return err
		}
	}
	if err := tx.Gateways.PatchRoot(ctx, s.Target.Root.GatewayID, map[string]any{"desiredStatus": "paused", "updatedBy": op.ID, "updatedAt": now}, nil); err != nil {
		return err
	}
	if err := tx.Users.SetFence(ctx, s.User.UID, "restoreFence", platformstate.Clear, s.User.Fences.RestoreFence); err != nil {
		return err
	}
	recovery := maps.Clone(op.SourceRuntimeRecovery)
	recovery["parkedRollback"] = s.Receipt
	park := maps.Clone(op.StallPark)
	park["resumedAt"], park["resumeReason"], park["resumedBy"], park["resumeAuditId"] = now, reason, actor, audit
	return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"sourceRuntimeRecovery": recovery, "stallPark": park, "waitingOn": platformstate.Clear, "nextAttemptAt": now, "lastProgressAt": now}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"pending"}, HasStartedAt: true})
}
func handleRollbackRebuild(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeClientError(w, 403, "forbidden", "Operator identity required")
			return
		}
		id := r.PathValue("id")
		if !previewIDPattern.MatchString(id) {
			writeClientError(w, 400, errInvalidRequest, "An exact durable rebuild operation ID is required")
			return
		}
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		ctx := r.Context()
		if r.Method == "GET" {
			var scope *RollbackScope
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "preview-durable-rebuild-rollback", ReadOnly: true}, func(tx *platformstate.Store) error {
				var err error
				scope, err = ReadRollback(ctx, tx, id, false)
				return err
			})
			if err != nil {
				if !RespondAuditOrRefusalError(w, err) {
					writeClientError(w, 500, errInternalError, "Rollback placement unavailable")
				}
				return
			}
			writeJSON(w, 200, scope.Plan)
			return
		}
		body, err := decodeJSONObjectBody(r)
		plan, reason := rebuildMap(body["plan"]), strings.TrimSpace(asString(body["reason"]))
		uid := asString(plan["uid"])
		if err != nil || len(body) != 2 || reason == "" || jstext.Length(reason) > 500 || len(plan) != 7 || plan["operationId"] != id || uid == "" || len(uid) > 128 || strings.Contains(uid, "/") || !isValidGatewayID(asString(plan["sourceGatewayId"])) || !isValidGatewayID(asString(plan["targetGatewayId"])) || plan["sourceGatewayId"] == plan["targetGatewayId"] || rollbackNumber(plan["sourceAssignmentEpoch"]) < 0 || rollbackNumber(plan["targetAssignmentEpoch"]) < 0 || rollbackNumber(plan["parkedAt"]) < 0 {
			writeClientError(w, 400, errInvalidRequest, "An exact rollback plan and reason are required")
			return
		}
		mutation := maps.Clone(plan)
		mutation["kind"] = "rollback-durable-rebuild"
		input := MutationInput{Req: r, What: "roll back a parked durable rebuild", Why: reason, Target: plan, PreActionStatus: map[string]any{"parkedAt": plan["parkedAt"]}, Mutation: mutation, IdempotencyScope: fmt.Sprintf("rollback-durable-rebuild:%s:%d", id, rollbackNumber(plan["parkedAt"]))}
		respondMutationOutcome(w, r, deps.Auditor, input, 202, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "request-durable-rebuild-rollback"}, func(tx *platformstate.Store) error {
				scope, err := ReadRollback(ctx, tx, id, false)
				if err != nil {
					return err
				}
				if rebuildDigest(plan) != rebuildDigest(scope.Plan) {
					return rebuildConflict("Rollback approval is stale or belongs to another scope")
				}
				return scope.arm(ctx, tx, actor.UID, reason, claim.AuditID, deps.Now().UnixMilli())
			})
			return plan, MutationClassification{}, err
		})
	}
}
