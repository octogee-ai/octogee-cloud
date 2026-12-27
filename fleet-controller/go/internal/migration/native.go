package migration

import (
	"context"
	"encoding/json"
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

func requestCheckpoint(ctx context.Context, tx *platformstate.Store, in HandoffRequest, now int64) error {
	rt, err := tx.FleetRegistry.Get(ctx, in.From)
	if err != nil {
		return err
	}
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

func (m *moveSession) nativeTransition(ctx context.Context, tx *platformstate.Store, next string, fields map[string]any, now int64) error {
	if m.Operation.CutoverCommittedAt == nil {
		return nil
	}
	in := m.Request
	rt, err := tx.FleetRegistry.Get(ctx, in.From)
	if err != nil {
		return err
	}
	refuse := errors.New("native checkpoint authority changed")
	if rt == nil || rt.VM["instanceId"] != in.ReturnInstance || m.Assignment.GatewayID != in.To || m.Assignment.State != "serving" || m.Assignment.Epoch != in.Epoch+1 || m.User.Gateway.GatewayID != in.To {
		return refuse
	}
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
	ackWiped := !missed && next != retireNativeStep && !held && ok && completed >= requested && last["instanceId"] == in.ReturnInstance && home["checkpointAcknowledgedAt"] == nil && returnAckAlreadyReleased(m.Operation)
	if !missed && !ackWiped && (!ok || completed < requested || last["instanceId"] != in.ReturnInstance || home["checkpointAcknowledgedAt"] != requested) {
		return errAwaitingCheckpoint
	}
	fence := &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &in.ReturnInstance}
	if next == retireNativeStep {
		if home["returnOperationId"] != in.OperationID || home["checkpointRequestedAt"] != requested || home["parkRequestedAt"] != requested || m.MoveState.Source.DesiredStatus != "running" {
			return refuse
		}
		for _, key := range []string{"returnOperationId", "checkpointRequestedAt", "parkRequestedAt"} {
			delete(home, key)
		}
		return tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": home}, fence)
	}
	if held && !(missed && (next == stopNativeStep || m.phase == stopNativeStep && next == restoreStep)) {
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
		if m.MoveState.Source.DesiredStatus != "running" || rt.VMInstance == nil {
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
			for _, key := range []string{"returnOperationId", "checkpointRequestedAt", "parkRequestedAt"} {
				delete(home, key)
			}
			patch["vmHome"] = home
		}
		root, err := tx.Gateways.GetRoot(ctx, in.From)
		if err != nil {
			return err
		}
		if root == nil || !SameGateway(*root, m.MoveState.Source) {
			return refuse
		}
		if err := tx.Gateways.PatchRoot(ctx, in.From, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": in.OperationID}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
			return err
		}
		if err := tx.FleetRegistry.Patch(ctx, in.From, patch, fence); err != nil {
			return err
		}
		rt.VMHome = home
		out := maps.Clone(m.Operation.Output)
		delete(out, "nativeCleanupSource")
		out["nativeSourcePark"] = park
		fields["output"] = out
	} else if ackWiped {
		if err := tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": home}, fence); err != nil {
			return err
		}
		rt.VMHome = home
	}
	if (next == cleanupStep && m.phase != parkNativeStep) || next == "" {
		if m.MoveState.Source.DesiredStatus != "paused" || m.MoveState.Source.UpdatedBy != in.OperationID || !vmhealth.ReturnParkMatches(rt, &m.Operation, &m.User) {
			return refuse
		}
		// Keep the live operation fence until verification. On completion, hand
		// unresolved retirement to the next activation in the same transaction.
		if next == "" && rt.VM["status"] == "TERMINATED" {
			disk := m.User.Home.HomeDisk
			receipt := map[string]any{
				"uid": in.UID, "slug": in.Slug, "sourceGatewayId": in.From, "sharedGatewayId": in.To,
				"returnOperationId": in.OperationID, "migrationId": m.Operation.SchedulerHandoff["migrationId"],
				"instanceId": in.ReturnInstance, "instanceName": rt.VM["instanceName"], "zone": rt.VM["zone"],
				"homeDiskId": disk["id"], "homeDiskSource": disk["source"],
				"cutoverCommittedAt": *m.Operation.CutoverCommittedAt, "completedAt": now,
			}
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

func (m *moveSession) native(ctx context.Context, src, dst surge.MoveEndpoint) error {
	in, client := m.Request, m.Worker.Client
	scheduler, _ := m.Operation.SchedulerHandoff["migrationId"].(string)
	if m.Park == nil || m.phase != "" && scheduler == "" {
		return errors.New("native return dependencies missing")
	}
	next := ""
	var snapshot *platformstate.ScheduleTransfer
	var err error
	switch m.phase {
	case "":
		// The source can still reconcile while serving. Check before claiming
		// the handoff and again in NativeFlush after quiescence.
		err = client.NativeSourceReady(ctx, src)
		next = keysStep
	case keysStep:
		err = m.transfer(ctx, "keys")
		next = drainStep
	case stopStep:
		if err := client.NativeDrain(ctx, src, scheduler); err != nil {
			return err
		}
		proof, e := client.NativeStage(ctx, src, dst, scheduler, m.check)
		if e != nil {
			return e
		}
		snapshot = &platformstate.ScheduleTransfer{MigrationID: in.MigrationID, UID: in.UID, Slug: in.Slug, SourceGatewayID: in.From, TargetGatewayID: in.To, SnapshotAt: m.Worker.Now().UnixMilli(), Records: []any{}, Skipped: []any{}, NativeExport: proof}
		next = flushStep
	case flushStep:
		if err := client.NativeFlush(ctx, src, m.check); err != nil {
			return err
		}
		err = m.Preflight(ctx, in, m.check)
		next = finalStep
	case finalStep:
		if m.Operation.CutoverCommittedAt == nil {
			if err := m.transfer(ctx, "final"); err != nil {
				return err
			}
			if err := m.check(ctx); err != nil {
				return err
			}
			return commitSharedCutover(ctx, m.Worker.DB, in, m.Worker.Now().UnixMilli(), m.Operation.Revision)
		}
		next = retireNativeStep
		missed, err := m.returnCheckpointMissed(ctx)
		if err != nil {
			return err
		}
		if missed {
			next = stopNativeStep
		}
	case retireNativeStep, retryNativeStep:
		if m.Operation.CutoverCommittedAt == nil {
			return errors.New("writer retirement before cutover")
		}
		_, err = client.CallSchedulerMigration(ctx, surge.SchedulerMigrationReq{GatewayID: in.From, Slug: in.Slug, Pod: src.Pod, OperationID: scheduler, Phase: "retire"})
		if err == nil {
			if err := m.check(ctx); err != nil {
				return err
			}
			err = client.Unmount(ctx, src.Pod, in.From, in.MigrationID, in.Slug)
		}
		next = restoreStep
		if err != nil {
			if !m.CanStopReturn() {
				return err
			}
			if err := m.check(ctx); err != nil {
				return err
			}
			// A released guest may still be thawing. Persist the retry and
			// the subsequent stop intent independently of controller lifetime.
			if m.phase == retireNativeStep {
				return m.advance(ctx, retryNativeStep, nil)
			}
			return m.advance(ctx, stopNativeStep, nil)
		}
	case parkNativeStep, stopNativeStep:
		if m.phase == stopNativeStep && !confirmedStop(m.Operation) {
			missed, err := m.returnCheckpointMissed(ctx)
			if err != nil {
				return err
			}
			if !missed {
				return errors.New("missing repeated native cleanup failure")
			}
		} else if m.phase == stopNativeStep && !m.CanStopReturn() {
			return errors.New("missing repeated native cleanup failure")
		}
		if m.phase == stopNativeStep {
			m.stopped = &compute.GuestDisks{}
		}
		err = m.Park(ctx, m.MoveState, m.stopped, m.check)
		if m.phase == parkNativeStep && m.Transfer != nil && m.Transfer.RestoredTo == in.To {
			next = cleanupStep
		} else {
			next = restoreStep
		}
	case restoreStep:
		if m.Operation.CutoverCommittedAt == nil {
			return errors.New("native scheduler restore before cutover")
		}
		parked := m.MoveState.Source.DesiredStatus == "paused"
		if !parked && !retiredBeforeRestore(m.Operation) {
			return errors.New("native writer not retired or parked")
		}
		err = client.ActivateScheduler(ctx, dst.Pod, in.To, in.Slug, scheduler)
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
		if parked {
			next = cleanupStep
		} else {
			next = parkNativeStep
		}
	case cleanupStep:
		if m.Transfer == nil || m.Transfer.RestoredTo != in.To {
			return errors.New("portable scheduler not activated")
		}
		err = client.VerifyTarget(ctx, surge.SurgeUserTransferReq{GatewayID: in.To, MigrationID: in.MigrationID, Slug: in.Slug, TargetPod: dst.Pod, SourcePod: src.Pod})
	default:
		return errors.New("unrecognized native return checkpoint")
	}
	if err != nil {
		return err
	}
	return m.advance(ctx, next, snapshot)
}

// A VM observer can report the power change before nativeTransition records
// it. Retry only the corresponding park action, never scheduler activation.
func observedNativePark(rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	if !vmhealth.FrozenReturnParkObserved(rt, op) || len(op.Steps) < 2 {
		return false
	}
	if rt.VM["status"] == "TERMINATED" {
		return op.Input["source"] == "builder-activation-lease" && confirmedStop(*op)
	}
	n := len(op.Steps)
	prev, _ := op.Steps[n-2].(map[string]any)
	park, _ := op.Steps[n-1].(map[string]any)
	completed := retirementTime(prev, "completedAt")
	if rt.VM["status"] != "SUSPENDED" || park["name"] != parkNativeStep || park["status"] != "running" || retirementTime(park, "startedAt") != completed {
		return false
	}
	if (prev["name"] == retireNativeStep || prev["name"] == retryNativeStep) && prev["status"] == "done" && completed >= *op.CutoverCommittedAt {
		return true
	}
	if n < 3 || prev["name"] != restoreStep || prev["status"] != "done" {
		return false
	}
	retired, _ := op.Steps[n-3].(map[string]any)
	retiredAt := retirementTime(retired, "completedAt")
	return (retired["name"] == retireNativeStep || retired["name"] == retryNativeStep) &&
		retired["status"] == "done" && retiredAt >= *op.CutoverCommittedAt &&
		retirementTime(prev, "startedAt") == retiredAt && completed >= retiredAt
}

func retiredBeforeRestore(op platformstate.OperationRecord) bool {
	n := len(op.Steps)
	if n < 2 || op.CutoverCommittedAt == nil {
		return false
	}
	prev, _ := op.Steps[n-2].(map[string]any)
	cur, _ := op.Steps[n-1].(map[string]any)
	completed := retirementTime(prev, "completedAt")
	return (prev["name"] == retireNativeStep || prev["name"] == retryNativeStep) &&
		prev["status"] == "done" && completed >= *op.CutoverCommittedAt &&
		cur["name"] == restoreStep && cur["status"] == "running" && retirementTime(cur, "startedAt") == completed
}

func returnAckAlreadyReleased(op platformstate.OperationRecord) bool {
	if op.CutoverCommittedAt == nil {
		return false
	}
	for _, raw := range op.Steps {
		step, _ := raw.(map[string]any)
		if step["name"] == retireNativeStep && retirementTime(step, "startedAt") >= *op.CutoverCommittedAt {
			return true
		}
	}
	return false
}

func confirmedStop(op platformstate.OperationRecord) bool {
	n := len(op.Steps)
	if n < 3 || op.CutoverCommittedAt == nil || op.Output["nativeCleanupSource"] == nil {
		return false
	}
	first, _ := op.Steps[n-3].(map[string]any)
	retry, _ := op.Steps[n-2].(map[string]any)
	stop, _ := op.Steps[n-1].(map[string]any)
	failed := retirementTime(first, "completedAt")
	retried := retirementTime(retry, "completedAt")
	return first["name"] == retireNativeStep && first["status"] == "failed" && failed >= *op.CutoverCommittedAt &&
		retry["name"] == retryNativeStep && retry["status"] == "failed" && retirementTime(retry, "startedAt") == failed &&
		retried >= failed+cleanupGraceMs && stop["name"] == stopNativeStep && stop["status"] == "running" && retirementTime(stop, "startedAt") == retried
}

func (m *moveSession) returnCheckpointMissed(ctx context.Context) (bool, error) {
	if !m.CanStopReturn() {
		return false, nil
	}
	rt, err := m.Worker.DB.FleetRegistry.Get(ctx, m.Request.From)
	if err != nil {
		return false, err
	}
	return vmhealth.ReturnCheckpointMissed(rt, &m.Operation), nil
}

func (s MoveState) StoppedParkChosen() bool {
	n := len(s.Operation.Steps)
	if n == 0 {
		return false
	}
	last, _ := s.Operation.Steps[n-1].(map[string]any)
	return last["name"] == stopNativeStep && last["status"] == "running"
}

func nativeStringSlice(v any) ([]string, bool) {
	switch raw := v.(type) {
	case nil:
		return nil, true
	case []string:
		for _, s := range raw {
			if s == "" {
				return nil, false
			}
		}
		return slices.Clone(raw), true
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			s, ok := item.(string)
			if !ok || s == "" {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

func nativeInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n >= 0 && n <= 9007199254740991 && float64(int64(n)) == n {
			return int64(n), true
		}
	case int64:
		if n >= 0 {
			return n, true
		}
	case int:
		if n >= 0 {
			return int64(n), true
		}
	case json.Number:
		i, err := n.Int64()
		if err == nil && i >= 0 {
			return i, true
		}
	}
	return 0, false
}

func (m *moveSession) nativeRestageSnapshot(scheduler string) ([]string, map[string]any, error) {
	in := m.Request
	if m.Transfer == nil || m.Transfer.NativeExport == nil || m.Transfer.NativeExport["operationId"] != scheduler {
		return nil, nil, errors.New("native scheduler export missing")
	}
	agentIDs, ok := nativeStringSlice(m.Transfer.NativeExport["agentIds"])
	if !ok || len(agentIDs) == 0 {
		return nil, nil, errors.New("native scheduler export scope missing")
	}
	wantAgents := slices.Clone(agentIDs)
	slices.Sort(wantAgents)

	if rawSnap, present := m.Transfer.NativeExport["snapshot"]; present && rawSnap != nil {
		snapMap, ok := rawSnap.(map[string]any)
		if !ok {
			return nil, nil, errors.New("native scheduler export snapshot invalid")
		}
		snap := maps.Clone(snapMap)
		if err := validateNativeSnapshot(snap, scheduler, wantAgents); err != nil {
			return nil, nil, err
		}
		return agentIDs, snap, nil
	}

	// Pre-fix in-flight moves did not persist NativeExport["snapshot"].
	// Recover only from the source VM's exact matching ScheduleCheckpoint so a
	// post-cutover empty target checkpoint can never silently drop jobs.
	cp := m.User.ScheduleCheckpoint
	if cp == nil || cp["gatewayId"] != in.From {
		return nil, nil, errors.New("native scheduler snapshot unavailable for replaced target")
	}
	epoch, ok := nativeInt64(cp["assignmentEpoch"])
	if !ok || epoch != int64(in.Epoch) {
		return nil, nil, errors.New("native scheduler checkpoint epoch mismatch")
	}
	cpSnap, ok := cp["snapshot"].(map[string]any)
	if !ok || cpSnap == nil {
		return nil, nil, errors.New("native scheduler checkpoint snapshot invalid")
	}
	snap := maps.Clone(cpSnap)
	if opID, _ := snap["operationId"].(string); opID == "" {
		return nil, nil, errors.New("native scheduler checkpoint operation missing")
	}
	snap["operationId"] = scheduler
	if err := validateNativeSnapshot(snap, scheduler, wantAgents); err != nil {
		return nil, nil, err
	}

	retained := map[string]bool{}
	for _, src := range []any{m.Transfer.NativeExport["retainedJobIds"], snap["retainedJobIds"]} {
		ids, ok := nativeStringSlice(src)
		if !ok {
			return nil, nil, errors.New("native scheduler retained job ids invalid")
		}
		for _, id := range ids {
			retained[id] = true
		}
	}
	if len(retained) > 0 {
		jobs, _ := snap["jobs"].([]any)
		keptJobs := make([]any, 0, len(jobs))
		for _, raw := range jobs {
			job, _ := raw.(map[string]any)
			if id, _ := job["id"].(string); id != "" && retained[id] {
				continue
			}
			keptJobs = append(keptJobs, raw)
		}
		scratch, _ := snap["scratch"].([]any)
		keptScratch := make([]any, 0, len(scratch))
		for _, raw := range scratch {
			row, _ := raw.(map[string]any)
			if id, _ := row["jobId"].(string); id != "" && retained[id] {
				continue
			}
			keptScratch = append(keptScratch, raw)
		}
		snap["jobs"] = keptJobs
		snap["scratch"] = keptScratch
	}
	delete(snap, "retainedJobIds")
	return agentIDs, snap, nil
}

func validateNativeSnapshot(snap map[string]any, scheduler string, wantAgents []string) error {
	ver, ok := nativeInt64(snap["version"])
	if !ok || ver != 1 || snap["operationId"] != scheduler {
		return errors.New("native scheduler snapshot header invalid")
	}
	snapAgents, ok := nativeStringSlice(snap["agentIds"])
	if !ok || len(snapAgents) == 0 {
		return errors.New("native scheduler snapshot scope invalid")
	}
	slices.Sort(snapAgents)
	if !slices.Equal(snapAgents, wantAgents) {
		return errors.New("native scheduler snapshot scope mismatch")
	}
	jobs, jobsOK := snap["jobs"].([]any)
	scratch, scratchOK := snap["scratch"].([]any)
	if !jobsOK || jobs == nil || !scratchOK || scratch == nil {
		return errors.New("native scheduler snapshot incomplete")
	}
	return nil
}
