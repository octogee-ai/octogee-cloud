package adminapi

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func heldPod(rt *platformstate.FleetRegistryRecord, uid string, now int64) bool {
	if rt == nil || ptrStringValue(rt.Runtime) != "cluster" || uid == "" {
		return false
	}
	k := rt.Kubernetes
	pods, _ := k["pods"].([]any)
	at := rollbackNumber(k["observedAt"])
	return k["status"] == "ready" && len(pods) == 1 && rebuildMap(pods[0])["uid"] == uid && rollbackNumber(k["totalPods"]) == 1 && rollbackNumber(k["readyPods"]) == 1 && at > 0 && at <= now && now-at <= 180000
}
func heldDrain(a map[string]any, uid, id, target string) map[string]any {
	t := rebuildMap(a["target"])
	d := rebuildMap(t["drain"])
	if a["status"] != "in-progress" || rebuildMap(a["mutation"])["kind"] != exclusionKind || t["uid"] != uid || t["targetGatewayId"] != target || d["operationId"] != id {
		return nil
	}
	return d
}
func (s heldScope) reserve(ctx context.Context, tx *platformstate.Store, actor string, op *platformstate.OperationRecord, obs, audit map[string]any, dry bool, now int64) (map[string]any, error) {
	uid, slug := asString(op.Input["uid"]), asString(op.Input["userSlug"])
	key := exclusionKind + ":" + uid
	id := auditDocumentID(key)
	peer := asString(obs["replacementGatewayId"])
	invalid := rebuildConflict("Exact held return, Shared replacement and owner roster required")
	if peer == s.to || obs["oldPodUid"] == obs["replacementPodUid"] {
		return nil, invalid
	}
	reservation := maps.Clone(obs)
	reservation["selection"] = s.selection()
	out := map[string]any{"exclusionId": id, "operationId": s.id, "oldGatewayId": s.to, "replacementGatewayId": peer, "ownerCount": obs["ownerCount"]}
	if audit != nil {
		d := heldDrain(audit, uid, s.id, s.to)
		saved := rebuildMap(rebuildMap(audit["target"])["reservation"])
		reservation["targetRelease"] = saved["targetRelease"]
		owners, ok := d["owners"].([]any)
		waiting, has := d["dormantInboundOperationIds"].([]any)
		if audit["actor"] != actor || d["replacementGatewayId"] != peer || rebuildDigest(saved) != rebuildDigest(reservation) || !ok || !has || int64(len(owners)) != rollbackNumber(obs["ownerCount"]) {
			return nil, invalid
		}
		out["dormantInboundCount"] = len(waiting)
		return out, nil
	}
	f := rebuildMap(op.SchedulerHandoff["forwardRecovery"])
	if f["sourceReconcile"] != nil || f["sharedTargetImportHold"] != nil || f["offlineSourceRecovery"] != nil {
		return nil, invalid
	}
	old, err := s.custody(ctx, tx, op, false)
	if err != nil {
		return nil, err
	}
	reservation["targetRelease"] = *old.LiveRelease
	scaler, err := tx.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil {
		return nil, err
	}
	if scaler == nil || !slices.ContainsFunc(scaler.Replacements, func(pair map[string]any) bool {
		return pair["sourceGatewayId"] == s.to && pair["targetGatewayId"] == peer
	}) {
		return nil, invalid
	}
	root, err := tx.Gateways.GetRoot(ctx, peer)
	if err != nil {
		return nil, err
	}
	owners := []map[string]any{}
	for _, gateway := range []string{s.to, peer} {
		rt, err := tx.FleetRegistry.Get(ctx, gateway)
		if err != nil {
			return nil, err
		}
		rows, err := tx.Gateways.ListAssignments(ctx, gateway, 0)
		if err != nil {
			return nil, err
		}
		if rt == nil {
			return nil, invalid
		}
		members, ok := rt.Heartbeat["mountedCustomers"].([]any)
		inbound, _ := rt.Heartbeat["migratingIn"].([]any)
		if !ok || len(inbound) > 0 {
			return nil, invalid
		}
		if gateway == peer {
			if !heldPod(rt, asString(obs["replacementPodUid"]), now) || !ReadyForPlacement(root, rt, now) || len(rows) != 0 || len(members) != 0 || effectiveShard(root.AgentStoreShardID) != effectiveShard(old.AgentStoreShardID) {
				return nil, invalid
			}
			continue
		}
		if !heldPod(rt, asString(obs["oldPodUid"]), now) || int64(len(rows)) != rollbackNumber(obs["ownerCount"]) || len(members) != len(rows) {
			return nil, invalid
		}
		for _, a := range rows {
			if a.UID == uid || a.State != "serving" || !slices.Contains(members, any(a.Slug)) {
				return nil, invalid
			}
			owners = append(owners, map[string]any{"uid": a.UID, "slug": a.Slug, "epoch": a.Epoch})
		}
	}
	slices.SortFunc(owners, func(a, b map[string]any) int { return strings.Compare(asString(a["uid"]), asString(b["uid"])) })
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running"})
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if task.Slug == slug || task.TargetGatewayID == s.to {
			return nil, invalid
		}
	}
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return nil, err
	}
	waiting := []string{}
	for _, o := range ops {
		if o.ID == s.id || o.Input["toGatewayId"] != s.to {
			continue
		}
		if o.Kind != "migrate-user" || o.Status != "pending" || o.StartedAt != nil || o.Attempts != nil && *o.Attempts != 0 || len(o.Steps) > 0 || o.UserMigrationV2 != nil || o.SchedulerHandoff != nil || o.CutoverCommittedAt != nil || o.SourceTransferExecution != nil {
			return nil, invalid
		}
		waiting = append(waiting, o.ID)
	}
	slices.Sort(waiting)
	out["dormantInboundCount"] = len(waiting)
	if dry {
		return out, nil
	}
	drain := map[string]any{"operationId": s.id, "replacementGatewayId": peer, "oldPodUid": obs["oldPodUid"], "replacementPodUid": obs["replacementPodUid"], "owners": owners, "dormantInboundOperationIds": waiting}
	mutation := map[string]any{"kind": exclusionKind, "operationId": s.id}
	target := map[string]any{"uid": uid, "targetGatewayId": s.to, "drain": drain, "reservation": reservation}
	err = tx.Journal.CreateAudit(ctx, map[string]any{"id": id, "idempotencyKey": key, "recordType": "audit", "lifecycleStage": "action-started", "schemaVersion": 1, "actor": actor, "forced": false, "what": "Allow Shared owners to move past a held Native return", "why": "Drain the old Shared gateway before compensating the held return", "target": target, "preActionStatus": map[string]any{"placement": "quiescing"}, "mutation": mutation, "mutationFingerprint": rebuildDigest(mutation), "status": "in-progress", "aliasPlan": []any{}, "createdAt": now, "actionClaimId": id, "actionStartedAt": now, "actionRecoveryCount": 0})
	if err != nil {
		return nil, err
	}
	return out, tx.Gateways.PatchRoot(ctx, s.to, map[string]any{"desiredStatus": "draining", "updatedAt": now, "updatedBy": actor}, &platformstate.GatewayRootFence{Revision: old.Revision})
}

func checkHeldDrainMove(ctx context.Context, tx *platformstate.Store, m PlacementMove, a platformstate.GatewayAssignment, now int64) error {
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.Input["toGatewayId"] != m.From || rebuildMap(op.SchedulerHandoff["forwardRecovery"])["phase"] != "source-flushed" {
			continue
		}
		uid := asString(op.Input["uid"])
		audit, err := tx.Journal.GetAudit(ctx, auditDocumentID(exclusionKind+":"+uid))
		if err != nil {
			return err
		}
		d := heldDrain(audit, uid, op.ID, m.From)
		owners, _ := d["owners"].([]any)
		if d["replacementGatewayId"] != m.To || !slices.ContainsFunc(owners, func(w any) bool {
			owner := rebuildMap(w)
			return owner["slug"] == a.Slug && owner["uid"] == a.UID && rollbackNumber(owner["epoch"]) == int64(a.Epoch)
		}) {
			return rebuildConflict("Departure is outside the held return drain")
		}
		for gw, k := range map[string]string{m.From: "oldPodUid", m.To: "replacementPodUid"} {
			rt, err := tx.FleetRegistry.Get(ctx, gw)
			if err != nil {
				return err
			}
			if !heldPod(rt, asString(d[k]), now) {
				return rebuildConflict("Held return drain pod changed")
			}
		}
	}
	return nil
}
