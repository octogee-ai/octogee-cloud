package migration

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

const (
	retireNativeStep = "retire-source-scheduler"
	parkNativeStep   = "park-native-computer"
	retryNativeStep  = "retry-native-cleanup"
	stopNativeStep   = "stop-native-computer"
	cleanupGraceMs   = 5_000
)

var errAwaitingCheckpoint = errors.New("waiting for native writer checkpoint")

func requestCheckpoint(ctx context.Context, tx *platformstate.Store, in HandoffRequest, now int64, rt *platformstate.FleetRegistryRecord) error {
	if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.VM["instanceId"] != in.ReturnInstance || rt.VM["status"] != "RUNNING" || rt.VMHome["returnOperationId"] != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || vmhealth.BootRecoveryBlocked(rt) || rt.VMStopOnPark != nil {
		return errors.New("native checkpoint already held or guest changed")
	}
	home := map[string]any{}
	maps.Copy(home, rt.VMHome)
	home["returnOperationId"], home["checkpointRequestedAt"], home["parkRequestedAt"] = in.OperationID, now, now
	return tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": home}, &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &in.ReturnInstance})
}

func nativeSourceIdentity(rt *platformstate.FleetRegistryRecord, user *platformstate.PlatformUserRecord) map[string]any {
	return map[string]any{
		"instanceName": rt.VM["instanceName"], "zone": rt.VM["zone"],
		"homeDiskId": user.Home.HomeDisk["id"], "homeDiskSource": user.Home.HomeDisk["source"],
	}
}

func (m *moveSession) nativeTransition(ctx context.Context, tx *platformstate.Store, state MoveState, next string, fields map[string]any, now int64) error {
	if m.Operation.CutoverCommittedAt == nil {
		return nil
	}
	// readMove already bound the committed assignment, epoch, user
	// and VM instance. Use that transaction's revisions for both writes.
	in, rt := state.Request, state.sourceRuntime
	refuse := errors.New("native checkpoint authority changed")
	home := maps.Clone(rt.VMHome)
	last, _ := home["lastCheckpoint"].(map[string]any)
	completed, ok := last["completedAt"].(float64)
	requested := float64(*m.Operation.CutoverCommittedAt)
	missed := m.CanStopReturn() && vmhealth.ReturnCheckpointMissed(rt, &m.Operation)
	held := home["returnOperationId"] != nil || home["checkpointRequestedAt"] != nil || home["parkRequestedAt"] != nil
	// Pre-fix periodic home checkpoints wiped checkpointAcknowledgedAt to nil after
	// retire-source-scheduler deleted the request keys. Once retire has started,
	// that ACK was already proven against the same cutover and request; restore it
	// from the matching post-cutover checkpoint so park and wake gates can proceed.
	ackWiped := !missed && next != retireNativeStep && !held && home["checkpointAcknowledgedAt"] == nil && returnAckAlreadyReleased(m.Operation)
	if !missed && (!ok || completed < requested || last["instanceId"] != in.ReturnInstance ||
		!ackWiped && home["checkpointAcknowledgedAt"] != requested) {
		return errAwaitingCheckpoint
	}
	release := func() map[string]any {
		delete(home, "returnOperationId")
		delete(home, "checkpointRequestedAt")
		delete(home, "parkRequestedAt")
		return home
	}
	fence := &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &in.ReturnInstance}
	if next == retireNativeStep {
		if home["returnOperationId"] != in.OperationID || home["checkpointRequestedAt"] != requested || home["parkRequestedAt"] != requested || m.MoveState.Source.DesiredStatus != "running" {
			return refuse
		}
		return tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": release()}, fence)
	}
	// The only successor of a successful stop is restore.
	if held && !(missed && (next == stopNativeStep || m.phase == stopNativeStep)) {
		return refuse
	}
	if ackWiped {
		home["checkpointAcknowledgedAt"] = requested
	}
	if next == retryNativeStep {
		fields["nextAttemptAt"] = now + cleanupGraceMs
		out := maps.Clone(m.Operation.Output)
		out["nativeCleanupSource"] = nativeSourceIdentity(rt, &m.User)
		fields["output"] = out
	} else if m.phase == retryNativeStep {
		fields["nextAttemptAt"] = platformstate.Clear
		if next == stopNativeStep && (m.Operation.NextAttemptAt == nil || now < *m.Operation.NextAttemptAt) {
			return refuse
		}
	}
	if m.phase == parkNativeStep || m.phase == stopNativeStep {
		if state.Source.DesiredStatus != "running" {
			return refuse
		}
		instance := maps.Clone(rt.VMInstance)
		instance["replicas"] = 0
		vm := maps.Clone(rt.VM)
		vm["status"], vm["updatedAt"], vm["stopReason"] = "SUSPENDED", now, "idle"
		park := map[string]any{"parked": "suspended"}
		if m.phase == stopNativeStep {
			vm["status"] = "TERMINATED"
			if m.stopped == nil || !instanceNumber.MatchString(m.stopped.BootDiskID) || !instanceNumber.MatchString(m.stopped.BootImageID) {
				return refuse
			}
			park = nativeSourceIdentity(rt, &m.User)
			park["bootDiskId"], park["bootImageId"] = m.stopped.BootDiskID, m.stopped.BootImageID
			park["parked"], park["stopReason"] = "stopped", "live source cleanup failed after retry"
			if missed {
				park["stopReason"] = "guest stopped before its return checkpoint; the last home checkpoint predates this return"
			}
		}
		patch := map[string]any{"vm": vm, "vmInstance": instance}
		if held || ackWiped {
			patch["vmHome"] = release()
		}
		if err := tx.Gateways.PatchRoot(ctx, in.From, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": in.OperationID}, &platformstate.GatewayRootFence{Revision: state.Source.Revision}); err != nil {
			return err
		}
		out := maps.Clone(m.Operation.Output)
		delete(out, "nativeCleanupSource")
		out["nativeSourcePark"] = park
		fields["output"] = out
		// Both park paths persist the proof here. Cleanup verifies it on reread.
		return tx.FleetRegistry.Patch(ctx, in.From, patch, fence)
	}
	if ackWiped {
		if err := tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": home}, fence); err != nil {
			return err
		}
		rt.VMHome = home
	}
	if next == cleanupStep || next == "" {
		if !vmhealth.ReturnParkMatches(rt, &m.Operation, &m.User) {
			return refuse
		}
		// Keep the live operation fence until verification. On completion, hand
		// unresolved retirement to the next activation in the same transaction.
		if next == "" && rt.VM["status"] == "TERMINATED" {
			receipt := nativeSourceIdentity(rt, &m.User)
			receipt["uid"], receipt["slug"] = in.UID, in.Slug
			receipt["sourceGatewayId"], receipt["sharedGatewayId"] = in.From, in.To
			receipt["returnOperationId"], receipt["migrationId"] = in.OperationID, m.Operation.SchedulerHandoff["migrationId"]
			receipt["instanceId"] = in.ReturnInstance
			receipt["cutoverCommittedAt"], receipt["completedAt"] = *m.Operation.CutoverCommittedAt, now
			return tx.Users.SetFence(ctx, in.UID, "pendingNativeSchedulerRetirement", receipt, "absent")
		}
	}
	return nil
}

// Operator-managed computers have a different reuse contract. They cannot
// settle a deferred scheduler retirement through a Builder activation.
func (s MoveState) CanStopReturn() bool {
	return s.Operation.Input["source"] == "builder-activation-lease" &&
		s.User.OpenClaw.ManagedBy != "operator" && s.Request.ReturnLease != "" &&
		!strings.HasPrefix(s.Request.ReturnLease, "operator-") && s.User.ActivationLease["status"] == "returning" &&
		s.User.ActivationLease["returnOperationId"] == s.Operation.ID
}

func (m *moveSession) stageNative(ctx context.Context) error {
	client := m.Worker.Client
	if err := client.NativeDrain(ctx, m.src, m.scheduler); err != nil {
		return err
	}
	proof, err := client.NativeStage(ctx, m.src, m.dst, m.scheduler, m.check)
	if err == nil {
		m.snapshot = m.newSnapshot([]any{}, []any{}, proof)
	}
	return err
}

func (m *moveSession) flushNative(ctx context.Context) error {
	if err := m.Worker.Client.NativeFlush(ctx, m.src, m.check); err != nil {
		return err
	}
	return m.Preflight(ctx, m.Request, m.check)
}

// runStep refreshed the registry in m.check. The transition transaction
// revalidates the checkpoint and the park driver verifies the live VM.
func (m *moveSession) missedCheckpoint() bool {
	return m.CanStopReturn() && vmhealth.ReturnCheckpointMissed(m.sourceRuntime, &m.Operation)
}

func (m *moveSession) checkpoint(context.Context) error {
	if m.missedCheckpoint() {
		m.next = stopNativeStep
	}
	return nil
}

func (m *moveSession) retireNative(ctx context.Context) error {
	in, client, src, scheduler := m.Request, m.Worker.Client, m.src, m.scheduler
	_, err := client.CallSchedulerMigration(ctx, surge.SchedulerMigrationReq{GatewayID: in.From, Slug: in.Slug, Pod: src.Pod, OperationID: scheduler, Phase: "retire"})
	if err == nil {
		if err := m.check(ctx); err != nil {
			return err
		}
		err = client.Unmount(ctx, src.Pod, in.From, in.MigrationID, in.Slug)
	}
	if err == nil || !m.CanStopReturn() {
		return err
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	// A released guest may still be thawing. Persist the retry and
	// the subsequent stop intent independently of controller lifetime.
	m.next = stopNativeStep
	if m.phase == retireNativeStep {
		m.next = retryNativeStep
	}
	return nil
}

func (m *moveSession) parkNative(ctx context.Context) error {
	if m.phase == stopNativeStep {
		if !confirmedStop(m.Operation) && !m.missedCheckpoint() {
			return errors.New("missing repeated native cleanup failure")
		}
		m.stopped = &compute.GuestDisks{}
	}
	return m.Park(ctx, m.MoveState, m.stopped, m.check)
}

func (m *moveSession) activateNative(ctx context.Context) error {
	in, client, dst, scheduler := m.Request, m.Worker.Client, m.dst, m.scheduler
	parked := m.MoveState.Source.DesiredStatus == "paused"
	if !parked && !retiredBeforeRestore(m.Operation) {
		return errors.New("native writer not retired or parked")
	}
	err := client.ActivateScheduler(ctx, dst.Pod, in.To, in.Slug, scheduler)
	if err != nil && m.Operation.Output["replacedPodUid"] != nil && surge.IsSchedulerMissingOperation(err) {
		agentIDs, snap, recErr := m.nativeRestageSnapshot(scheduler)
		if recErr != nil {
			return errors.Join(err, recErr)
		}
		if checkErr := m.check(ctx); checkErr != nil {
			return checkErr
		}
		if stageErr := client.StageScheduler(ctx, dst.Pod, in.To, in.Slug, scheduler, agentIDs, snap); stageErr != nil {
			return stageErr
		}
		err = client.ActivateScheduler(ctx, dst.Pod, in.To, in.Slug, scheduler)
	}
	return err
}

// A VM observer can report the power change before nativeTransition records
// it. Retry only the corresponding park action, never scheduler activation.
func observedNativePark(rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	if !vmhealth.FrozenReturnParkObserved(rt, op) {
		return false
	}
	if rt.VM["status"] == "TERMINATED" {
		return op.Input["source"] == "builder-activation-lease" && confirmedStop(*op)
	}
	park, prev := currentStep(*op), stepFromEnd(op.Steps, 2)
	start := retirementTime(park, "startedAt")
	if rt.VM["status"] != "SUSPENDED" || park["name"] != parkNativeStep || park["status"] != "running" {
		return false
	}
	// Older returns parked immediately after retirement. New returns restore first.
	if prev["name"] == restoreStep {
		if prev["status"] != "done" || retirementTime(prev, "completedAt") != start || retirementTime(prev, "startedAt") > start {
			return false
		}
		start, prev = retirementTime(prev, "startedAt"), stepFromEnd(op.Steps, 3)
	}
	return retiredAt(prev, start, *op.CutoverCommittedAt)
}

func retiredAt(step map[string]any, at, cutover int64) bool {
	return (step["name"] == retireNativeStep || step["name"] == retryNativeStep) &&
		step["status"] == "done" && retirementTime(step, "completedAt") == at && at >= cutover
}

func retiredBeforeRestore(op platformstate.OperationRecord) bool {
	cur := currentStep(op)
	return op.CutoverCommittedAt != nil && cur["name"] == restoreStep && cur["status"] == "running" &&
		retiredAt(stepFromEnd(op.Steps, 2), retirementTime(cur, "startedAt"), *op.CutoverCommittedAt)
}

func returnAckAlreadyReleased(op platformstate.OperationRecord) bool {
	return slices.ContainsFunc(op.Steps, func(raw any) bool {
		step, _ := raw.(map[string]any)
		return step["name"] == retireNativeStep && retirementTime(step, "startedAt") >= *op.CutoverCommittedAt
	})
}

func confirmedStop(op platformstate.OperationRecord) bool {
	if op.CutoverCommittedAt == nil || op.Output["nativeCleanupSource"] == nil {
		return false
	}
	first := stepFromEnd(op.Steps, 3)
	retry := stepFromEnd(op.Steps, 2)
	stop := stepFromEnd(op.Steps, 1)
	failed := retirementTime(first, "completedAt")
	retried := retirementTime(retry, "completedAt")
	return first["name"] == retireNativeStep && first["status"] == "failed" && failed >= *op.CutoverCommittedAt &&
		retry["name"] == retryNativeStep && retry["status"] == "failed" && retirementTime(retry, "startedAt") == failed &&
		retried >= failed+cleanupGraceMs && stop["name"] == stopNativeStep && stop["status"] == "running" && retirementTime(stop, "startedAt") == retried
}

func (s MoveState) StoppedParkChosen() bool {
	last := currentStep(s.Operation)
	return last["name"] == stopNativeStep && last["status"] == "running"
}

// Native exports and schedule checkpoints are read back from JSONB before
// restaging. A missing list is legal only for optional retained job IDs.
func nativeIDs(v any) ([]string, bool) {
	raw, ok := v.([]any)
	ids := make([]string, len(raw))
	for i, item := range raw {
		ids[i], _ = item.(string)
		if ids[i] == "" {
			return nil, false
		}
	}
	return ids, ok || v == nil
}

func (m *moveSession) nativeRestageSnapshot(scheduler string) ([]string, map[string]any, error) {
	if m.Transfer == nil || m.Transfer.NativeExport["operationId"] != scheduler {
		return nil, nil, errors.New("native scheduler export missing")
	}
	export := m.Transfer.NativeExport
	agents, _ := nativeIDs(export["agentIds"])
	if len(agents) == 0 {
		return nil, nil, errors.New("native scheduler export scope missing")
	}

	// Older exports omitted the snapshot. Only the original source at its
	// exact epoch can supply one. Never use an empty post-cutover snapshot.
	legacy := export["snapshot"] == nil
	snap := retirementObject(export, "snapshot")
	if legacy {
		cp := m.User.ScheduleCheckpoint
		if cp["gatewayId"] != m.Request.From {
			return nil, nil, errors.New("native scheduler snapshot unavailable for replaced target")
		}
		if epoch, ok := jsonNonNegativeInt64(cp["assignmentEpoch"]); !ok || epoch != int64(m.Request.Epoch) {
			return nil, nil, errors.New("native scheduler checkpoint epoch mismatch")
		}
		snap = maps.Clone(retirementObject(cp, "snapshot"))
		if snap == nil {
			return nil, nil, errors.New("native scheduler checkpoint snapshot invalid")
		}
		if retirementText(snap, "operationId") == "" {
			return nil, nil, errors.New("native scheduler checkpoint operation missing")
		}
		snap["operationId"] = scheduler
	} else if snap == nil {
		return nil, nil, errors.New("native scheduler export snapshot invalid")
	}

	if snap["version"] != float64(1) || snap["operationId"] != scheduler {
		return nil, nil, errors.New("native scheduler snapshot header invalid")
	}
	scope, _ := nativeIDs(snap["agentIds"])
	if len(scope) == 0 {
		return nil, nil, errors.New("native scheduler snapshot scope invalid")
	}
	slices.Sort(scope)
	if !slices.Equal(scope, slices.Sorted(slices.Values(agents))) {
		return nil, nil, errors.New("native scheduler snapshot scope mismatch")
	}
	jobs, _ := snap["jobs"].([]any)
	scratch, _ := snap["scratch"].([]any)
	if jobs == nil || scratch == nil {
		return nil, nil, errors.New("native scheduler snapshot incomplete")
	}
	if legacy {
		retained := map[string]bool{}
		for _, src := range []any{export["retainedJobIds"], snap["retainedJobIds"]} {
			ids, ok := nativeIDs(src)
			if !ok {
				return nil, nil, errors.New("native scheduler retained job ids invalid")
			}
			for _, id := range ids {
				retained[id] = true
			}
		}
		if len(retained) > 0 {
			// Filtering must not mutate the checkpoint's original arrays.
			filter := func(rows []any, key string) []any {
				return slices.DeleteFunc(slices.Clone(rows), func(raw any) bool {
					row, _ := raw.(map[string]any)
					return retained[retirementText(row, key)]
				})
			}
			snap["jobs"], snap["scratch"] = filter(jobs, "id"), filter(scratch, "jobId")
		}
		delete(snap, "retainedJobIds")
	}
	return agents, snap, nil
}
