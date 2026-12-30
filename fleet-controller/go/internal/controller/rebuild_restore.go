package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

var errRebuildStores = errors.New("missing or changed fresh store evidence")

func (r *rebuildRun) freshStores(ctx context.Context, tx *platformstate.Store) error {
	var generation *int
	pod := r.dr.VM["instanceId"]
	if r.automatic {
		pod = nestedMap(r.op.Input, "plannedSharedRestore")["targetPodUid"]
	} else {
		generation = &r.dst.Allocation.Generation
	}
	return checkFreshStores(ctx, tx, r.op, r.uid, r.slug, r.to, r.epoch+1, pod, generation)
}

func checkFreshStores(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, uid, slug, to string, epoch int, pod any, generation *int) error {
	receipt := nestedMap(op.RestoreAttempt, "freshRuntimeStoreReceipt")
	roster, ok := receipt["roster"].([]any)
	anchors, anchored := receipt["anchors"].([]any)
	aux, hasAux := receipt["auxiliary"].([]any)
	archived, hasSource := receipt["sourceAnchors"].([]any)
	if !ok || !anchored || !hasAux || !hasSource || receipt["podUid"] != pod || len(anchors) != len(roster) || !slices.Contains(roster, any("octogee-"+slug+"-coach")) || number(receipt["reservedAt"]) < number(op.RestoreAttempt["dispatchedAt"]) || number(receipt["boundAt"]) < number(receipt["reservedAt"]) {
		return errRebuildStores
	}
	rows, err := tx.AgentStores.List(ctx, uid)
	if err != nil {
		return err
	}
	byID := map[string]platformstate.AgentStoreRecord{}
	used := map[string]bool{}
	for _, v := range archived {
		a, _ := v.(map[string]any)
		used[textField(a, "storeId")] = true
		used[textField(a, "schema")] = true
	}
	// Once the isolated target owns the assignment, ordinary allocated
	// reports carry generation instead of epoch. load checked the serving
	// assignment's epoch and operation in this transaction. Still require
	// the acknowledged restore for that epoch and exactly the bound stores.
	attempt := op.RestoreAttempt
	allocatedReport := generation != nil && *generation > 0 && op.CutoverCommittedAt != nil &&
		attempt["phase"] == "acknowledged" && attempt["operationId"] == op.ID &&
		attempt["gatewayId"] == to && attempt["uid"] == uid && number(attempt["assignmentEpoch"]) == int64(epoch)
	for _, a := range rows {
		validEpoch := a.AssignmentEpoch != nil && *a.AssignmentEpoch == epoch
		if a.AssignmentEpoch == nil {
			validEpoch = allocatedReport && a.RecordedAt >= number(receipt["boundAt"])
		}
		if value(a.GatewayID) != to || !reflect.DeepEqual(a.Generation, generation) || !validEpoch || a.StoreID == "" || a.Schema == "" || used[a.StoreID] || used[a.Schema] {
			return errRebuildStores
		}
		used[a.StoreID], used[a.Schema] = true, true
		// An ordinary allocated report can add the gateway's own fallback
		// agent after cutover. It must pass custody and collision checks,
		// but cannot satisfy any store in the customer's restore receipt.
		if allocatedReport && a.AssignmentEpoch == nil && a.RecordedAt >= *op.CutoverCommittedAt && migration.ValidFallbackStore(a) {
			continue
		}
		byID[a.StoreID] = a
	}
	verify := func(raw any, kind string) bool {
		a, _ := raw.(map[string]any)
		row, ok := byID[textField(a, "storeId")]
		if !ok || row.Kind != kind || a["schema"] != row.Schema || row.AgentID != textField(a, "agentId") || row.Family != textField(a, "family") {
			return false
		}
		delete(byID, row.StoreID)
		return true
	}
	for i, v := range anchors {
		a, _ := v.(map[string]any)
		if a["agentId"] != roster[i] || !migration.AgentForSlug(textField(a, "agentId"), slug) || !verify(a, "agent") {
			return errRebuildStores
		}
	}
	for _, v := range aux {
		if !verify(v, "auxiliary") {
			return errRebuildStores
		}
	}
	if (generation != nil || receipt["state"] != nil) && !verify(receipt["state"], "gateway-state") || len(byID) != 0 {
		return errRebuildStores
	}
	return nil
}
func (r *rebuildRun) verify(ctx context.Context, active bool) error {
	v, err := r.call(ctx, false, "verify", map[string]any{})
	if err != nil {
		return err
	}
	if r.automatic {
		if v["ready"] != true {
			return rebuildAck("target is not ready")
		}
		return nil
	}
	if v["ready"] == true && v["prelaunchState"] == nil && v["configTransferMode"] == "configured-builder-system-config" {
		checks := nestedMap(v, "checks")
		for _, k := range []string{"customerDir", "configuredBuilderOverlay", "mountMarked", "workspaceGit", "gitRemote"} {
			if checks[k] != true {
				return rebuildAck("target check " + k)
			}
		}
		hb := r.dr.Heartbeat
		process := nestedMap(hb, "openclawProcess")
		mounted, ok := hb["mountedCustomers"].([]any)
		if !ok || process["state"] != "serving" || !adminapi.RebuiltGuestInstalled(*r.dst, r.dr, r.payload, r.d.now().UnixMilli()) {
			return rebuildAck("target guest is not serving the approved release")
		}
		if active {
			if len(mounted) != 1 || mounted[0] != r.slug {
				return rebuildAck("target does not hold only this tenant")
			}
		} else if len(mounted) != 0 || process["migrationId"] != r.mig || nestedMap(hb, "configStatus")["runtimeReady"] != true {
			return rebuildAck("target left its held state early")
		}
		return nil
	}
	if v["ready"] != true || v["prelaunchState"] != "serving" || v["phase"] != "running" || v["handoffReleased"] != active {
		return rebuildAck("target handoff state")
	}
	if active {
		if v["role"] != "normal" || nestedMap(v, "terminalTarget")["migrationId"] != r.mig {
			return rebuildAck("target is still bound to a move")
		}
	} else if v["mode"] != "permitted" || v["role"] != "target" {
		return rebuildAck("target is not permitted for this move")
	}
	return nil
}
func (r *rebuildRun) restore(ctx context.Context) error {
	var plan *adminapi.RebuildPlan
	var snapshot map[string]any
	check := func(tx *platformstate.Store) error {
		if r.transfer == nil || r.op.RestoreAttempt == nil || r.op.SourceRuntimeRecovery["targetSchedulerMigrationId"] != r.mig+"-declarations" {
			return errRebuildOwner
		}
		user := *r.u
		user.WorkspaceCheckpoint = map[string]any{"gatewayId": r.from, "assignmentEpoch": r.epoch, "commits": r.op.SourceRuntimeRecovery["workspaceCommits"]}
		r.u = &user
		var err error
		plan, err = r.plan(ctx, tx, nestedMap(r.transfer.NativeExport, "snapshot"))
		if err != nil {
			return err
		}
		if r.phase == "holding" {
			snapshot, err = usersnapshot.Load(ctx, tx, r.uid, r.to)
			if err != nil {
				return err
			}
			if snapshot["uid"] != r.uid || snapshot["slug"] != r.slug || snapshot["gatewayId"] != r.from || snapshot["status"] != "complete" || snapshot["runtimeMutationFenced"] != true || snapshot["inactive"] == true || textField(snapshot, "contextTemplateKey") == "" || nestedMap(snapshot, "planInputs") == nil {
				return errRebuildOwner
			}
		}
		if r.phase != "dispatched" && r.phase != "holding" {
			return r.freshStores(ctx, tx)
		}
		return nil
	}
	if err := r.tx(ctx, check); err != nil {
		return err
	}
	if r.phase == "dispatched" {
		if err := r.reservation(ctx, false); err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error { return r.patch(ctx, tx, "holding", nil) })
	}
	if r.phase == "holding" {
		authority := map[string]any{"migrationId": r.mig}
		for _, k := range []string{"uid", "slug", "operationId", "attemptId", "gatewayId", "fromGatewayId", "phase", "freshRuntimeStores", "expectedSystemConfigCommit", "claimStartedAt", "assignmentEpoch", "dispatchedAt", "dispatchClaimStartedAt"} {
			authority[k] = r.op.RestoreAttempt[k]
		}
		snapshot["gatewayId"], snapshot["restoreAuthority"] = r.to, authority
		ack, err := r.restoreWithHistory(ctx, map[string]any{"uid": r.uid, "snapshot": snapshot, "workspaceCommits": plan.Commits, "expectedSystemConfigCommit": plan.Revision, "freshRuntimeStores": true})
		if err != nil {
			return err
		}
		if ack["configOmissions"] == nil {
			ack["configOmissions"] = []any{}
		}
		omissions, ok := adminapi.RebuildOmissions(ack["configOmissions"])
		expected, valid := adminapi.RebuildOmissions(r.approval["configOmissions"])
		if ack["restored"] != true || !ok || !valid || !reflect.DeepEqual(omissions, expected) {
			return errRebuildApproval
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			if err := r.freshStores(ctx, tx); err != nil {
				return err
			}
			return r.patch(ctx, tx, "restored", nil)
		})
	}
	ids := plan.Snapshot["agentIds"]
	schedule := func(phase string, data map[string]any) error {
		data["phase"] = phase
		ack, err := r.call(ctx, false, "scheduler", data)
		if err != nil {
			return err
		}
		if !sameAgentSet(ids, ack["agentIds"]) {
			return rebuildAck("target scheduler " + phase + " covers other agents")
		}
		return nil
	}
	switch r.phase {
	case "restored":
		if err := schedule("abort", map[string]any{"agentIds": ids}); err != nil {
			return err
		}
		jobs := make([]map[string]any, 0, len(plan.Declarations))
		for _, decl := range plan.Declarations {
			row := maps.Clone(nestedMap(decl, "job"))
			row["id"], row["enabled"], row["state"], row["createdAtMs"], row["updatedAtMs"] = decl["sourceJobId"], false, map[string]any{}, 0, 0
			jobs = append(jobs, row)
		}
		if plan.Scratch == nil {
			plan.Scratch = []map[string]any{}
		}
		snap := map[string]any{"operationId": r.mig + "-declarations", "version": 1, "agentIds": ids, "jobs": jobs, "scratch": plan.Scratch}
		if err := schedule("stage", map[string]any{"agentIds": ids, "snapshot": snap, "retainNonportable": true, "target": true}); err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error { return r.patch(ctx, tx, "staged", nil) })
	case "staged":
		if err := r.verify(ctx, false); err != nil {
			return err
		}
		if _, err := r.proof(ctx, false); err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			if err := check(tx); err != nil {
				return err
			}
			return r.promote(ctx, tx)
		})
	case "acknowledged":
		if r.automatic {
			ack, err := r.call(ctx, false, "resume", map[string]any{"role": "target"})
			if err != nil {
				return err
			}
			if ack["resumed"] != true {
				return rebuildAck("target resume")
			}
			return r.milestone(ctx, "activated", "targetServingAt")
		}
		if err := r.resume(ctx, "ensure-process"); err != nil {
			return err
		}
		if err := schedule("activate", map[string]any{"target": true}); err != nil {
			return err
		}
		return r.milestone(ctx, "activated", "targetSchedulerActivatedAt")
	case "activated":
		if r.automatic {
			if err := schedule("activate", map[string]any{"target": true}); err != nil {
				return err
			}
			return r.milestone(ctx, "serving", "targetSchedulerActivatedAt")
		}
		if err := r.resume(ctx, "activate"); err != nil {
			return err
		}
		if err := r.verify(ctx, true); err != nil {
			return err
		}
		return r.milestone(ctx, "serving", "targetServingAt")
	case "serving":
		if len(plan.Declarations) > 0 {
			ack, err := r.call(ctx, false, "schedules", map[string]any{"op": "restore", "records": plan.Declarations, "reconcileDeclarations": true})
			if err != nil {
				return err
			}
			failed, ok := ack["failed"].([]any)
			if !ok || ack["op"] != "restore" || len(failed) != 0 || number(ack["created"])+number(ack["existing"]) != int64(len(plan.Declarations)) {
				return rebuildAck("target schedule restore")
			}
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			if err := check(tx); err != nil {
				return err
			}
			at := r.d.now().UnixMilli()
			if plan.Retained == nil {
				plan.Retained = []map[string]any{}
			}
			if err := tx.ScheduleTransfers.Patch(ctx, r.uid, r.mig, map[string]any{"restoreAttemptedTo": r.to, "restoreAttemptedAt": at, "restoredTo": r.to, "restoredAt": at, "restoreFailures": plan.Retained}, r.transfer.Revision); err != nil {
				return err
			}
			return r.patch(ctx, tx, "complete", map[string]any{"status": "succeeded", "completedAt": at, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": at})
		})
	}
	return errRebuildOwner
}
func sameAgentSet(a, b any) bool {
	left, l := a.([]any)
	right, ok := b.([]any)
	if !l || !ok || len(left) != len(right) || len(left) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range left {
		s, ok := id.(string)
		if !ok || seen[s] {
			return false
		}
		seen[s] = true
	}
	for _, id := range right {
		s, ok := id.(string)
		if !ok || !seen[s] {
			return false
		}
		delete(seen, s)
	}
	return len(seen) == 0
}
func agentSubset(part, whole []any) bool {
	seen := map[string]bool{}
	for _, raw := range part {
		id, ok := raw.(string)
		if !ok || seen[id] || !slices.Contains(whole, raw) {
			return false
		}
		seen[id] = true
	}
	return len(part) > 0
}
func (r *rebuildRun) milestone(ctx context.Context, phase, key string) error {
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if err := r.freshStores(ctx, tx); err != nil {
			return err
		}
		next := maps.Clone(r.op.SourceRuntimeRecovery)
		next[key] = r.d.now().UnixMilli()
		return r.patch(ctx, tx, phase, map[string]any{"sourceRuntimeRecovery": next})
	})
}
func (r *rebuildRun) promote(ctx context.Context, tx *platformstate.Store) error {
	at := r.d.now().UnixMilli()
	attempt := maps.Clone(r.op.RestoreAttempt)
	if r.automatic {
		mirror := map[string]any{"gatewayId": r.to, "gatewayAssignedAt": at, "gatewayProfile": "standard", "controlUiEnabled": false}
		if err := tx.Users.Patch(ctx, r.uid, map[string]any{"gateway": mirror}, &platformstate.UserFence{Revision: r.u.Revision, HasGatewayID: true, GatewayID: &r.from}); err != nil {
			return err
		}
	} else {
		promotion := nestedMap(attempt, "durableRebuildHomePromotion")
		if !reflect.DeepEqual(attempt["rebuildActivationScope"], activationScope(r.u)) || !reflect.DeepEqual(promotion["targetHome"], r.targetHome) || promotion["targetInstanceId"] != r.dr.VM["instanceId"] || r.dr.OpenClawHealthyBuild == nil || r.dr.OpenClawHealthyBuild != r.payload["openclawSourceSha"] || !adminapi.RebuiltGuestInstalled(*r.dst, r.dr, r.payload, at) {
			return errRebuildOwner
		}
		if r.sourcePodUID != "" {
			if promotion["sourcePodUid"] != r.sourcePodUID || promotion["sourceHome"] != nil || promotion["sourceInstanceId"] != nil {
				return errRebuildOwner
			}
		} else {
			if !reflect.DeepEqual(promotion["sourceHome"], r.sourceHome) || promotion["sourceInstanceId"] != r.sr.VM["instanceId"] || r.sr.VM["status"] != "TERMINATED" || promotion["sourcePodUid"] != nil {
				return errRebuildOwner
			}
			retired := map[string]any{}
			maps.Copy(retired, r.sr.VMHome)
			retired["durableRebuildRetiredHome"] = map[string]any{"uid": r.uid, "operationId": r.id, "home": r.sourceHome, "instanceId": r.sr.VM["instanceId"]}
			if err := tx.FleetRegistry.Patch(ctx, r.from, map[string]any{"vmHome": retired}, &platformstate.FleetRegistryFence{Revision: r.sr.Revision}); err != nil {
				return err
			}
		}
		target := maps.Clone(r.dr.VMHome)
		candidate := maps.Clone(nestedMap(target, "durableRebuildCandidate"))
		candidate["phase"] = "promoted"
		target["durableRebuildCandidate"] = candidate
		if err := tx.FleetRegistry.Patch(ctx, r.to, map[string]any{"vmHome": target, "lifecycle": "serving"}, &platformstate.FleetRegistryFence{Revision: r.dr.Revision}); err != nil {
			return err
		}
		mirror := map[string]any{"gatewayId": r.to, "gatewayAssignedAt": at, "gatewayProfile": "isolated", "controlUiEnabled": r.dst.BuilderAccess["controlUiEnabled"] == true}
		home := map[string]any{"homeDisk": r.targetHome, "computer": platformstate.Clear, "homeCheckpoint": platformstate.Clear, "homeMigration": platformstate.Clear}
		if err := tx.Users.Patch(ctx, r.uid, map[string]any{"gateway": mirror, "home": home}, &platformstate.UserFence{Revision: r.u.Revision, HasGatewayID: true, GatewayID: &r.from}); err != nil {
			return err
		}
	}
	if err := tx.Gateways.DeleteAssignment(ctx, r.from, r.uid, &platformstate.GatewayAssignmentFence{Revision: r.prior.Revision, Epoch: &r.epoch, States: []string{"quiescing"}}); err != nil {
		return err
	}
	if err := tx.Gateways.PatchAssignment(ctx, r.to, r.uid, map[string]any{"state": "serving", "updatedAt": at}, &platformstate.GatewayAssignmentFence{Revision: r.next.Revision, Epoch: &r.next.Epoch, States: []string{"migrating"}}); err != nil {
		return err
	}
	for name, old := range map[string]map[string]any{"migration": r.u.Fences.Migration, "computerRecovery": r.u.Fences.ComputerRecovery, "restoreFence": r.u.Fences.RestoreFence} {
		if old == nil {
			continue
		}
		if err := tx.Users.SetFence(ctx, r.uid, name, platformstate.Clear, old); err != nil {
			return err
		}
	}
	if r.automatic {
		if nextLease, leaseFence, ok := migration.ReboundRequestedLease(*r.u, r.from, r.to, r.epoch, r.next.Epoch); ok {
			if err := tx.Users.SetActivationLease(ctx, r.uid, nextLease, leaseFence); err != nil {
				return err
			}
		}
	} else if lease := maps.Clone(r.u.ActivationLease); len(lease) != 0 {
		a := r.dst.Allocation
		status := textField(lease, "status")
		lease["targetGatewayId"] = r.to
		if r.sourcePodUID != "" {
			lease["status"] = "active"
			if lease["activeAt"] == nil {
				lease["activeAt"] = at
			}
		}
		if lease["status"] == "active" {
			lease["recoveryReadyAt"] = at
		}
		if err := tx.Users.SetActivationLease(ctx, r.uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &a.LeaseID, HasGeneration: true, Generation: &a.Generation, Statuses: []string{status}}); err != nil {
			return err
		}
	}
	roster, _ := nestedMap(attempt, "freshRuntimeStoreReceipt")["roster"].([]any)
	var dropped, restored []string
	for _, id := range r.u.Agents.AgentIDs {
		if !slices.Contains(roster, any(id)) {
			dropped = append(dropped, id)
		}
	}
	for _, raw := range roster {
		if id, ok := raw.(string); ok && migration.AgentForSlug(id, r.slug) && !slices.Contains(r.u.Agents.AgentIDs, id) {
			restored = append(restored, id)
		}
	}
	if err := tx.Users.RemoveAgents(ctx, r.uid, dropped); err != nil {
		return err
	}
	if err := tx.Users.AddAgents(ctx, r.uid, restored); err != nil {
		return err
	}
	attempt["phase"], attempt["acknowledgedAt"] = "acknowledged", at
	return r.patch(ctx, tx, "acknowledged", map[string]any{"restoreAttempt": attempt, "cutoverCommittedAt": at})
}
