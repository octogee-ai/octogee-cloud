package adminapi

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
)

type missingSource struct {
	from, to, uid, slug, id string
	epoch, limit, age       int64
	observed                bool
	known                   bool
}

func handleMissingShared(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, e := decodeJSONObjectBody(r)
		q := missingSource{from: r.PathValue("id"), uid: r.PathValue("uid"), to: strings.TrimSpace(asString(b["toGatewayId"])), slug: strings.TrimSpace(asString(b["slug"])), epoch: rollbackNumber(b["expectedSourceEpoch"]), limit: rollbackNumber(b["expectedTargetUsersAtMost"])}
		age, present := b["sourceUnchangedForAtLeastMs"]
		if present {
			q.age = rollbackNumber(age)
		}
		if e != nil || q.uid == "" || q.slug == "" || !isValidGatewayID(q.from) || !isValidGatewayID(q.to) || q.from == q.to || q.epoch < 0 || q.epoch >= 2147483647 || q.limit < 0 || q.age < 0 {
			writeClientError(w, 400, errInvalidRequest, "expected source epoch, target and load bound")
			return
		}
		q.id = fmt.Sprintf("recover-shared-%s-%s-%d", q.uid, q.from, q.epoch)
		before := map[string]any{"expectedSourceEpoch": q.epoch, "toGatewayId": q.to, "expectedTargetUsersAtMost": q.limit, "sourceUnchangedForAtLeastMs": age}
		mutation := maps.Clone(before)
		mutation["kind"], mutation["operationId"], mutation["fromGatewayId"], mutation["uid"] = "recover-shared-user", q.id, q.from, q.uid
		audit := MutationInput{Req: r, What: "recover user from unavailable shared gateway", Why: "the shared gateway is unavailable", Target: map[string]any{"gatewayId": q.from, "uid": q.uid}, PreActionStatus: before, Mutation: mutation}
		if err := checkClientPlacement(r.Context(), deps.Store); err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeJSON(w, 500, map[string]any{"error": errInternalError})
			}
			return
		}
		if deps.ObserveGatewayPods != nil {
			d, err := deps.ObserveGatewayPods(r.Context(), q.from)
			q.known = err == nil && (d.Status == "missing" || d.Status == "ready" || d.Status == "not-ready")
			q.observed = q.known && d.Status == "missing" && d.TotalPods == 0 && d.ReadyPods == 0
		}
		runSharedAction(w, deps, audit, q.apply)
	}
}

func (q missingSource) stoppedBeforeTransfer(op platformstate.OperationRecord) bool {
	for i, raw := range op.AttemptHistory {
		a := rebuildMap(raw)
		steps, ok := a["steps"].([]any)
		if !ok {
			return false
		}
		if len(steps) == 1 {
			step := rebuildMap(steps[0])
			if step["name"] == "keys-sync-state" && step["status"] == "failed" && a["error"] == "expected exactly one ready pod for transport="+q.from+"; found 0" {
				continue
			}
		}
		if i == 0 || len(steps) != 0 {
			return false
		}
		if a["error"] == "gateway compatibility pending: status 503: expected exactly one running pod for transport="+q.from+"; found 0" {
			continue
		}
		if a["error"] != "/scheduler/"+q.to+" transport failed: fetch failed" || op.Input["toGatewayId"] != q.to || op.Input["recoverSourceOnly"] == true || op.Input["sourceTransferMode"] != nil {
			return false
		}
	}
	return len(op.AttemptHistory) > 0
}

func (q missingSource) checkDrainingMove(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord) error {
	h := op.SchedulerHandoff
	bad := sharedRefusal("source-not-proven-unavailable", "unresolved migration or scheduler custody")
	if op.Status != "pending" || op.StartedAt != nil || op.CompletedAt != nil || op.Input["uid"] != q.uid || op.Input["fromGatewayId"] != q.from || len(op.Steps) != 0 || op.SourceTransferExecution != nil || op.CutoverCommittedAt != nil || op.UserMigrationV2 != nil || op.RestoreAttempt != nil || op.SchedulerHandoffLost != nil || h["stageAfterCutover"] != nil || h["stagedAt"] != nil || h["forwardRecovery"] != nil || h["sourceRecovery"] != nil {
		return bad
	}
	if h == nil || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased {
		return nil
	}
	mid := asString(h["migrationId"])
	if h["uid"] != q.uid || h["slug"] != q.slug || h["fromGatewayId"] != q.from || h["toGatewayId"] != op.Input["toGatewayId"] || mid != "mig-"+op.ID || h["scheduleTransfer"] != true || !q.stoppedBeforeTransfer(op) {
		return bad
	}
	transfer, e := tx.ScheduleTransfers.Get(ctx, q.uid, mid)
	if e != nil {
		return e
	}
	if transfer != nil {
		return bad
	}
	return nil
}

func (q missingSource) apply(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	bad := sharedRefusal("source-not-proven-unavailable", "Shared source identity, workload or assignment changed")
	u, e := tx.Users.Get(ctx, q.uid)
	if e != nil {
		return nil, e
	}
	if u == nil || u.Gateway == nil || ptrStringValue(u.Slug) != q.slug || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil || u.Fences.RuntimeResetPending() || u.Fences.ComputerRecovery != nil {
		return nil, bad
	}
	rows, e := tx.Gateways.ListAssignmentsForUID(ctx, q.uid)
	if e != nil {
		return nil, e
	}
	if len(rows) != 1 || rows[0].Slug != q.slug || rows[0].State != "serving" || rows[0].SharedSurgeForwardRecovery != nil {
		return nil, bad
	}
	a := rows[0]
	input := map[string]any{"uid": q.uid, "slug": q.slug, "recoveryKind": "recover-shared-customer", "fromGatewayId": q.from, "toGatewayId": q.to, "sourceEpoch": q.epoch}
	prior, e := tx.Journal.GetOperation(ctx, q.id)
	if e != nil {
		return nil, e
	}
	if prior != nil {
		at := prior.CompletedAt
		if prior.Kind != "migrate-user" || prior.Status != "succeeded" || ptrStringValue(prior.Origin) != "automatic" || ptrStringValue(prior.CreatedBy) != placementActor || ptrStringValue(prior.GatewayID) != q.to || ptrStringValue(prior.InputUID) != q.uid || !sourcerecovery.Same(prior.Input, input) || at == nil || prior.StartedAt == nil || prior.CreatedAt != *at || *prior.StartedAt != *at || a.GatewayID != q.to || a.Source != "repair" || int64(a.Epoch) != q.epoch+1 || a.UpdatedAt != *at || ptrStringValue(a.UpdatedByOperationID) != q.id || u.Gateway.GatewayID != q.to || u.Gateway.GatewayAssignedAt == nil || *u.Gateway.GatewayAssignedAt != *at || u.Gateway.GatewayProfile != "standard" || u.Gateway.ControlUIEnabled == nil || *u.Gateway.ControlUIEnabled {
			return nil, bad
		}
		return map[string]any{"operationId": q.id, "outcome": "already-committed"}, nil
	}
	if !q.known {
		return nil, &HTTPRefusalError{Status: 409, Body: map[string]any{"code": "observation-unknown", "error": "source pod status unavailable"}}
	}
	if !q.observed || u.Gateway.GatewayID != q.from || a.GatewayID != q.from || int64(a.Epoch) != q.epoch {
		return nil, bad
	}
	src, e := tx.Gateways.GetRoot(ctx, q.from)
	if e != nil {
		return nil, e
	}
	dst, e := tx.Gateways.GetRoot(ctx, q.to)
	if e != nil {
		return nil, e
	}
	if !sharedMember(src) || src.DesiredStatus == "paused" || src.RetirementClaim != nil || src.RuntimeRestartFence != nil || src.LiveRelease == nil || src.DesiredRelease != *src.LiveRelease || src.UpdatedAt > now || now-src.UpdatedAt < q.age {
		return nil, bad
	}
	if !sharedMember(dst) || effectiveShard(src.AgentStoreShardID) != effectiveShard(dst.AgentStoreShardID) || effectiveShard(src.AgentStoreShardID) != effectiveShard(u.AgentStoreShardID) {
		return nil, sharedRefusal("target-not-shared", "target Shared pool or store cell changed")
	}
	rt, e := tx.FleetRegistry.Get(ctx, q.from)
	if e != nil {
		return nil, e
	}
	if rt == nil || ptrStringValue(rt.Runtime) != "cluster" || rt.Release != *src.LiveRelease {
		return nil, bad
	}
	hb := rollbackNumber(rt.Heartbeat["lastHeartbeatAt"])
	if hb <= 0 || now-hb <= 180000 {
		return nil, bad
	}
	if src.DesiredStatus == "draining" {
		k := rt.Kubernetes
		seen := rollbackNumber(k["observedAt"])
		if k["status"] != "missing" || rollbackNumber(k["totalPods"]) != 0 || rollbackNumber(k["readyPods"]) != 0 || seen > now || now-seen > 180000 {
			return nil, bad
		}
	}
	p := placementRequest{uid: q.uid, id: q.to, first: true, expected: q.limit}
	if e := p.checkLoadExcluding(ctx, tx, dst, now, q.uid); e != nil {
		return nil, e
	}
	active, e := tx.Journal.ListOperationsForUID(ctx, q.uid, "migrate-user", []string{"pending", "running"})
	if e != nil {
		return nil, e
	}
	for _, op := range active {
		if src.DesiredStatus != "draining" {
			return nil, bad
		}
		if e := q.checkDrainingMove(ctx, tx, op); e != nil {
			return nil, e
		}
	}
	out := map[string]any{"operationId": q.id, "outcome": "committed", "sourceKubernetesStatus": "missing"}
	if dry {
		return out, nil
	}
	for _, op := range active {
		patch := map[string]any{"status": "failed", "completedAt": now, "rolledBack": false, "nextAttemptAt": platformstate.Clear, "waitingOn": platformstate.Clear, "supersededBy": map[string]any{"kind": "missing-shared-source-recovery", "operationId": q.id}, "error": "superseded by confirmed missing Shared source recovery"}
		if e := tx.Journal.PatchOperation(ctx, op.ID, patch, &platformstate.OperationFence{Revision: op.Revision}); e != nil {
			return nil, e
		}
	}
	mounted, _ := rt.Heartbeat["mountedCustomers"].([]any)
	if slices.Contains(mounted, any(q.slug)) {
		h := maps.Clone(rt.Heartbeat)
		h["mountedCustomers"] = slices.DeleteFunc(slices.Clone(mounted), func(v any) bool { return v == q.slug })
		if e := tx.FleetRegistry.Patch(ctx, q.from, map[string]any{"heartbeat": h}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); e != nil {
			return nil, e
		}
	}
	mirror := map[string]any{"gatewayId": q.to, "gatewayAssignedAt": now, "gatewayProfile": "standard", "controlUiEnabled": false}
	if e := tx.Users.SetGatewayMirror(ctx, q.uid, mirror, &platformstate.UserFence{Revision: u.Revision, HasGatewayID: true, GatewayID: &q.from}); e != nil {
		return nil, e
	}
	if u.Fences.Migration != nil {
		if e := tx.Users.SetFence(ctx, q.uid, "migration", platformstate.Clear, u.Fences.Migration); e != nil {
			return nil, e
		}
	}
	next := platformstate.GatewayAssignment{GatewayID: q.to, UID: q.uid, Slug: q.slug, Epoch: a.Epoch + 1, Source: "repair", State: "serving", CreatedAt: now, UpdatedAt: now, UpdatedByOperationID: &q.id}
	if e := tx.Gateways.CreateAssignment(ctx, next); e != nil {
		return nil, e
	}
	if e := tx.Gateways.DeleteAssignment(ctx, q.from, q.uid, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch}); e != nil {
		return nil, e
	}
	return out, tx.Journal.CreateOperation(ctx, map[string]any{"id": q.id, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "createdBy": placementActor, "createdAt": now, "startedAt": now, "completedAt": now, "input": input, "steps": []any{}, "gatewayId": q.to, "inputUid": q.uid})
}
