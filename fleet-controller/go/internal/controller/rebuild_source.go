package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errRebuildAck = errors.New("durable rebuild acknowledgement incomplete")

func rebuildAck(check string) error { return fmt.Errorf("%w (%s)", errRebuildAck, check) }

func (r *rebuildRun) call(ctx context.Context, src bool, action string, body map[string]any) (map[string]any, error) {
	if err := r.tx(ctx, nil); err != nil {
		return nil, err
	}
	if src && r.sourcePodUID != "" {
		if err := r.observeSource(ctx); err != nil {
			return nil, err
		}
	}
	if r.automatic && !src {
		if err := r.automaticTarget(ctx); err != nil {
			return nil, err
		}
	}
	at := r.endpoint(src)
	if action == "scheduler" && body["target"] == true {
		at.MigrationID += "-declarations"
		delete(body, "target")
	}
	out, err := r.d.surge.RebuildRequest(ctx, at, action, body, 330*time.Second)
	if err != nil {
		return nil, err
	}
	if action == "scheduler" {
		if out["operationId"] != at.MigrationID || out["phase"] != body["phase"] || out["drained"] != true {
			return nil, rebuildAck(fmt.Sprintf("scheduler %v reply", body["phase"]))
		}
		return out, nil
	}
	if out["migrationId"] != r.mig || out["slug"] != r.slug {
		return nil, rebuildAck(action + " reply belongs to another operation")
	}
	return out, nil
}
func (r *rebuildRun) resume(ctx context.Context, phase string) error {
	out, err := r.call(ctx, false, "resume-fresh-target", map[string]any{"phase": phase, "assignmentEpoch": r.epoch + 1})
	if err != nil {
		return err
	}
	field := "resumed"
	if phase == "check-support" {
		field = "supported"
	}
	if out["phase"] != phase || number(out["assignmentEpoch"]) != int64(r.epoch+1) || out[field] != true {
		return rebuildAck("target " + phase + " reply")
	}
	return nil
}
func (r *rebuildRun) begin(ctx context.Context) error {
	if err := r.resume(ctx, "check-support"); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		now := r.d.now().UnixMilli()
		if _, err := r.plan(ctx, tx, nil); err != nil {
			if !errors.Is(err, errRebuildApproval) {
				return err
			}
			return r.patch(ctx, tx, "failed", map[string]any{"status": "failed", "completedAt": now, "error": err.Error()})
		}
		if err := tx.Users.SetFence(ctx, r.uid, "migration", map[string]any{"operationId": r.id, "state": "preparing", "startedAt": now}, "absent"); err != nil {
			return err
		}
		return r.patch(ctx, tx, "reserving", map[string]any{"status": "running", "startedAt": now, "firstStartedAt": now})
	})
}
func (r *rebuildRun) reservation(ctx context.Context, release bool) error {
	pod := compute.GatewayVMPodName(r.to, textField(r.dr.VM, "instanceId"))
	operation, role := "hold", "target"
	body := map[string]any{"targetPodUid": pod, "receivingPodUid": pod}
	if release {
		operation, role = "unreserve", "normal"
	} else {
		body["reserveTarget"] = true
	}
	ack, err := r.call(ctx, false, operation+"-surge-openclaw", body)
	if err != nil {
		return err
	}
	if ack["targetPodUid"] != pod || ack["operation"] != operation || ack["role"] != role || ack["mode"] != "held" || ack["phase"] != "held" || ack["completionStarted"] != nil && ack["completionStarted"] != false {
		return rebuildAck("target " + operation + " reply")
	}
	return nil
}
func (r *rebuildRun) markMoving(ctx context.Context, tx *platformstate.Store) error {
	current := r.u.Fences.Migration
	if current["state"] == "moving" {
		return nil
	}
	if current["operationId"] != r.id || current["state"] != "preparing" {
		return errRebuildOwner
	}
	marker := maps.Clone(current)
	marker["state"], marker["phase"] = "moving", "transferring"
	return tx.Users.SetFence(ctx, r.uid, "migration", marker, current)
}

func (r *rebuildRun) reserve(ctx context.Context) error {
	if err := r.reservation(ctx, false); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if _, err := r.plan(ctx, tx, nil); err != nil {
			if !errors.Is(err, errRebuildApproval) {
				return err
			}
			return r.patch(ctx, tx, "releasing", nil)
		}
		now := r.d.now().UnixMilli()
		// Session state drives the composer's queue. Publish the change
		// atomically with the assignment, only after target reservation.
		if err := r.markMoving(ctx, tx); err != nil {
			return err
		}
		if err := tx.Gateways.PatchAssignment(ctx, r.from, r.uid, map[string]any{"state": "quiescing", "updatedAt": now, "updatedByOperationId": r.id}, &platformstate.GatewayAssignmentFence{Revision: r.prior.Revision, Epoch: &r.epoch, States: []string{"serving"}}); err != nil {
			return err
		}
		return r.patch(ctx, tx, "quiescing", nil)
	})
}
func (r *rebuildRun) checkpoint(ctx context.Context, disks map[string]any) error {
	out, err := r.call(ctx, true, "quiesce", map[string]any{"timeoutMs": 60000, "stopMattermost": true, "schedulerHandoff": true, "schedulerMigrationId": r.mig, "retainNonportable": true})
	if err != nil {
		return err
	}
	if out["drained"] != true || out["runningCount"] != float64(0) {
		if r.automatic {
			return errRebuildDrain
		}
		return rebuildAck("source runs did not drain")
	}
	exported, err := r.call(ctx, true, "scheduler", map[string]any{"phase": "export", "retainNonportable": true})
	if err != nil {
		return err
	}
	snap := nestedMap(exported, "snapshot")
	if snap == nil || !reflect.DeepEqual(snap["agentIds"], exported["agentIds"]) {
		return rebuildAck("schedule export has no matching snapshot")
	}
	if r.automatic {
		if ids, ok := savedAgentIDs(snap["agentIds"], r.slug); ok {
			if err := r.checkProjectOwners(ctx, ids, false); err != nil {
				return err
			}
		}
	}
	started := r.d.now().UnixMilli()
	reason := "builder-durable-rebuild"
	if r.sourcePodUID != "" {
		reason = "shared-durable-rebuild"
	}
	var initialized string
	if r.automatic {
		initialized, err = r.initializeShared(ctx)
		if err != nil {
			return err
		}
	}
	ack, err := r.call(ctx, true, "flush", map[string]any{"reason": reason})
	if !r.automatic && r.sourcePodUID == "" && errors.Is(err, surge.ErrFlushRejected) {
		return r.rejectSourceFlush(ctx)
	}
	if err != nil {
		return err
	}
	if initialized != "" && initialized != ack["systemConfigCommit"] {
		return rebuildAck("source flush kept another system config")
	}
	if ack["ok"] != true || r.sourcePodUID == "" && ack["workspaceCheckpoint"] != true {
		return rebuildAck("source flush")
	}
	proof, err := r.proof(ctx, false)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(proof, disks) {
		return errRebuildOwner
	}
	err = r.tx(ctx, func(tx *platformstate.Store) error {
		at := r.d.now().UnixMilli()
		snap := snap
		var departed, forgotten []string
		if r.automatic {
			var err error
			departed, forgotten, err = r.autoSourceReceipts(ctx, tx, snap, started, at)
			if err != nil {
				return err
			}
			if len(departed) > 0 {
				snap = withoutAgents(snap, departed)
			}
			r.approval["configRevision"] = ack["systemConfigCommit"]
		} else if ack["systemConfigCommit"] != r.approval["configRevision"] {
			return errRebuildApproval
		}
		observed := number(r.u.WorkspaceCheckpoint["observedAt"])
		if observed < started || observed > at+5000 {
			return rebuildAck("workspace checkpoint is not from this flush")
		}
		plan, err := r.plan(ctx, tx, snap)
		if errors.Is(err, errRebuildApproval) && !r.automatic && r.sourcePodUID == "" {
			plan, departed, err = r.isolatedDeparturePlan(ctx, tx, snap)
		}
		if err != nil {
			return err
		}
		snap = plan.Snapshot
		saved := map[string]any{"kind": "durable-rebuild", "expectedSystemConfigCommit": plan.Revision, "workspaceCommits": plan.Commits, "savedAt": at, "source": r.sourceWriter(), "target": rebuildWriter(r.dr), "disks": disks}
		if r.automatic {
			saved = map[string]any{"kind": "durable-rebuild", "sourceEpoch": r.epoch, "expectedSystemConfigCommit": plan.Revision, "workspaceCommits": plan.Commits, "flushStartedAt": started, "savedAt": at}
		}
		if len(departed) > 0 {
			saved["departedAgentIds"] = departed
		}
		for _, id := range forgotten {
			if err := tx.AgentStores.Delete(ctx, r.uid, id); err != nil {
				return err
			}
		}
		export := map[string]any{"agentIds": snap["agentIds"], "snapshot": snap}
		if len(departed) > 0 {
			// Bind the exact source-only list to this transfer without adding
			// those agents to the schedule snapshot restored on the target.
			export["departedAgentIdsHash"] = helm.CanonicalFingerprint(departed)
		}
		if err := tx.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: r.uid, MigrationID: r.mig, Slug: r.slug, SourceGatewayID: r.from, TargetGatewayID: r.to, SnapshotAt: at, NativeExport: export, Records: []any{}, Skipped: []any{}}); err != nil {
			return err
		}
		if r.sourcePodUID == "" {
			if err := tx.Users.SetFence(ctx, r.uid, "computerRecovery", map[string]any{"operationId": r.id, "gatewayId": r.from, "instanceId": r.sr.VM["instanceId"], "assignmentEpoch": r.epoch}, "absent"); err != nil {
				return err
			}
			if err := tx.Gateways.PatchRoot(ctx, r.from, map[string]any{"desiredStatus": "paused", "updatedBy": r.id, "updatedAt": at}, &platformstate.GatewayRootFence{Revision: r.src.Revision}); err != nil {
				return err
			}
		}
		return r.patch(ctx, tx, "saved", map[string]any{"sourceRuntimeRecovery": saved})
	})
	if !r.automatic && errors.Is(err, errRebuildApproval) {
		return r.tx(ctx, func(tx *platformstate.Store) error { return r.patch(ctx, tx, "declined", nil) })
	}
	return err
}

// Only an explicit refusal bound to this migration counts. A lost response
// can leave a flush in flight, so it must never trigger source resumption.
const maxSourceFlushRefusals = 3

// Older workers can finish a generic decline without recording that the
// reserved destination is safe to retire. They must leave this phase alone.
const resumeAfterFlushRefusal = "resume-after-flush-refusal"

func (r *rebuildRun) rejectSourceFlush(ctx context.Context) error {
	revision := r.op.Revision
	count := number(r.op.Output["sourceFlushRefusals"]) + 1
	err := r.tx(ctx, func(tx *platformstate.Store) error {
		if count < 1 || count > maxSourceFlushRefusals || r.op.Revision != revision || r.phase != "quiescing" || r.op.SourceRuntimeRecovery != nil || r.op.RestoreAttempt != nil || r.op.CutoverCommittedAt != nil {
			return errRebuildOwner
		}
		out := maps.Clone(r.op.Output)
		out["sourceFlushRefusals"] = count
		if count == maxSourceFlushRefusals {
			return r.patch(ctx, tx, resumeAfterFlushRefusal, map[string]any{"output": out})
		}
		return tx.Journal.PatchOperation(ctx, r.id, map[string]any{"output": out}, opFence(*r.op))
	})
	if err == nil && count < maxSourceFlushRefusals {
		return surge.ErrFlushRejected
	}
	return err
}

func withoutAgents(snap map[string]any, departed []string) map[string]any {
	kept := maps.Clone(snap)
	listed, _ := snap["agentIds"].([]any)
	kept["agentIds"] = slices.DeleteFunc(slices.Clone(listed), func(v any) bool {
		id, _ := v.(string)
		return slices.Contains(departed, id)
	})
	return kept
}

func (r *rebuildRun) decline(ctx context.Context) error {
	if r.op.SourceRuntimeRecovery != nil || r.op.RestoreAttempt != nil {
		return errRebuildOwner
	}
	if err := r.reservation(ctx, true); err != nil {
		return err
	}
	resumeSource := r.phase == "declined" || r.phase == resumeAfterFlushRefusal
	if resumeSource {
		if _, err := r.call(ctx, true, "scheduler", map[string]any{"phase": "resume"}); err != nil {
			return err
		}
		ack, err := r.call(ctx, true, "resume", map[string]any{})
		if err != nil {
			return err
		}
		if ack["resumed"] != true {
			return rebuildAck("source resume")
		}
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if r.op.SourceRuntimeRecovery != nil || r.op.RestoreAttempt != nil {
			return errRebuildOwner
		}
		now := r.d.now().UnixMilli()
		if resumeSource {
			if err := tx.Gateways.PatchAssignment(ctx, r.from, r.uid, map[string]any{"state": "serving", "updatedAt": now, "updatedByOperationId": r.id}, &platformstate.GatewayAssignmentFence{Revision: r.prior.Revision, Epoch: &r.epoch, States: []string{"quiescing"}}); err != nil {
				return err
			}
		}
		if err := tx.Users.SetFence(ctx, r.uid, "migration", platformstate.Clear, r.u.Fences.Migration); err != nil {
			return err
		}
		failure := map[string]any{"status": "failed", "completedAt": now, "error": errRebuildApproval.Error()}
		if r.phase == resumeAfterFlushRefusal {
			failure["error"] = "source flush failed repeatedly before checkpoint, original Builder resumed"
			failure["rolledBack"] = true
			failure["output"] = map[string]any{"durableRebuildFlushDeclineCompleted": true}
		}
		return r.patch(ctx, tx, "failed", failure)
	})
}
func activationScope(u *platformstate.PlatformUserRecord) any {
	return adminapi.RebuildActivationScope(u)
}
func (r *rebuildRun) exclude(ctx context.Context) error {
	var excluded []string
	if r.automatic {
		if r.phase != "excluded" {
			return errRebuildOwner
		}
	} else if r.sourcePodUID != "" {
		var err error
		excluded, err = r.excludeShared(ctx, nil)
		if err != nil {
			return err
		}
	} else {
		vm, err := operateVM(ctx, r.d.vm, *r.src, *r.sr, "stop", func(ctx context.Context) error { return r.tx(ctx, nil) })
		if err != nil {
			return err
		}
		if vm.Status != "TERMINATED" {
			return errRebuildOwner
		}
	}
	if _, err := r.proof(ctx, false); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		saved := maps.Clone(r.op.SourceRuntimeRecovery)
		plan, err := r.plan(ctx, tx, nestedMap(r.transfer.NativeExport, "snapshot"))
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(saved["workspaceCommits"], plan.Commits) {
			return errRebuildApproval
		}
		saved["targetSchedulerMigrationId"] = r.mig + "-declarations"
		at := r.d.now().UnixMilli()
		dispatch := map[string]any{"uid": r.uid, "slug": r.slug, "gatewayId": r.to, "fromGatewayId": r.from, "assignmentEpoch": r.epoch + 1, "operationId": r.id, "claimStartedAt": r.claim, "attemptId": fmt.Sprintf("%s-%d", r.id, r.claim), "dispatchClaimStartedAt": r.claim, "phase": "dispatched", "dispatchedAt": at, "targetRelease": r.op.Input["targetRelease"], "expectedSystemConfigCommit": plan.Revision, "workspaceCommits": plan.Commits, "freshRuntimeStores": true, "rebuildActivationScope": activationScope(r.u)}
		handoff := map[string]any{"uid": r.uid, "slug": r.slug, "migrationId": r.mig, "fromGatewayId": r.from, "toGatewayId": r.to, "stageAfterCutover": true}
		if r.automatic {
			dispatch["plannedSharedRestore"] = r.op.Input["plannedSharedRestore"]
			dispatch["sharedSourceExclusion"] = saved["sharedSourceExclusionConfirmed"]
		} else if r.sourcePodUID != "" {
			agents, err := r.sharedAgents(ctx, tx)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(agents, excluded) {
				return errRebuildOwner
			}
			dispatch["sharedSourceExclusion"] = map[string]any{"podUid": r.sourcePodUID, "excludedAgentIds": excluded}
			dispatch["durableRebuildHomePromotion"] = map[string]any{"sourceHome": nil, "targetHome": r.targetHome, "sourcePodUid": r.sourcePodUID, "targetInstanceId": r.dr.VM["instanceId"]}
		} else {
			dispatch["durableRebuildHomePromotion"] = map[string]any{"sourceHome": r.sourceHome, "targetHome": r.targetHome, "sourceInstanceId": r.sr.VM["instanceId"], "targetInstanceId": r.dr.VM["instanceId"]}
			state := maps.Clone(r.sr.VM)
			instance := maps.Clone(r.sr.VMInstance)
			state["status"], state["stopReason"], state["updatedAt"], instance["replicas"] = "TERMINATED", "operator", at, 0
			if err := tx.FleetRegistry.Patch(ctx, r.from, map[string]any{"vm": state, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: r.sr.Revision}); err != nil {
				return err
			}
		}
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: r.to, UID: r.uid, Slug: r.slug, State: "migrating", Source: "migrate-user", Epoch: r.epoch + 1, CreatedAt: at, UpdatedAt: at, UpdatedByOperationID: &r.id}); err != nil {
			return err
		}
		if err := tx.Users.SetFence(ctx, r.uid, "restoreFence", dispatch, "absent"); err != nil {
			return err
		}
		return r.patch(ctx, tx, "holding", map[string]any{"sourceRuntimeRecovery": saved, "schedulerHandoff": handoff, "schedulerHandoffReleased": false, "restoreAttempt": dispatch})
	})
}
