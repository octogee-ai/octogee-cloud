package migration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type SharedMove struct {
	VM               compute.VmClient
	VerifyRetry      func(context.Context, *platformstate.Store, MoveState, int64) error
	ProveReplacement func(context.Context, MoveState, surge.SurgePod) error
	Park             func(context.Context, MoveState, *compute.GuestDisks, func(context.Context) error) error
	Worker           TransferWorker
	Source, Target   surge.SurgePod
	TargetGone       bool
	TargetHeld       func() bool
	CheckPair        func(context.Context, MoveState) error
	Preflight        func(context.Context, HandoffRequest, func(context.Context) error) error
	RevertStores     func(context.Context, HandoffRequest, func(context.Context) error) error
	OnPhase          func(phase, status string, durationMs int64)
}
type moveSession struct {
	SharedMove
	MoveState
	phase   string
	retired bool
	stopped *compute.GuestDisks
}

const (
	earlyCopyRetries    = 2
	keysStep            = "keys-sync-state"
	preStep             = "pre-sync-state"
	drainStep           = "wait-for-active-work"
	resumeStep          = "resume-busy-source"
	stopStep            = "quiesce-source"
	removeStep          = "remove-schedules"
	flushStep           = "flush-source"
	finalStep           = "final-sync-state"
	verifyDisklessStep  = "verify-target"
	cutoverDisklessStep = "cutover-firestore"
	retirePriorStep     = "retire-prior-native-scheduler"
	restoreStep         = "restore-schedules"
	cleanupStep         = "unmount-source"
	revertStep          = "rollback:unmount-target"
)

func (m *moveSession) identity() string {
	target := m.SharedMove.Target
	if m.Request.BuilderLease != "" {
		// The same target becomes ready when the committed import releases its OpenClaw process.
		target.Ready = true
	}
	raw, _ := json.Marshal([]any{m.Request, m.SharedMove.Source, target})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func (m *moveSession) handoff() map[string]any {
	in := m.Request
	attempt := 1
	if m.Operation.Attempts != nil {
		attempt += *m.Operation.Attempts
	}
	h := map[string]any{"migrationId": fmt.Sprintf("%s:scheduler:%d:claim:%d", in.MigrationID, attempt, in.ClaimStartedAt), "uid": in.UID, "slug": in.Slug, "fromGatewayId": in.From, "toGatewayId": in.To, "scheduleTransfer": true}
	if in.ReturnInstance != "" {
		delete(h, "scheduleTransfer")
	}
	if in.BuilderLease != "" {
		if ack := m.Operation.SchedulerHandoff["builderAcknowledgment"]; ack != nil {
			h["builderAcknowledgment"] = ack
		}
	} else if m.phase == finalStep || m.phase == verifyDisklessStep || m.phase == cutoverDisklessStep || m.Operation.CutoverCommittedAt != nil {
		h["forwardRecovery"] = map[string]any{"schemaVersion": float64(1), "phase": "source-flushed", "sourceEpoch": float64(in.Epoch)}
	}
	return h
}
func (m *moveSession) read(ctx context.Context, tx *platformstate.Store) error {
	s, err := readMove(ctx, tx, m.Operation, m.lostDisklessTarget())
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(s.first, m.first) || !reflect.DeepEqual(s.warm, m.warm) || !reflect.DeepEqual(s.retirement, m.retirement) || !reflect.DeepEqual(s.Request, m.Request) || s.Assignment.Revision != m.Assignment.Revision || !SameGateway(s.Source, m.MoveState.Source) || !SameGateway(s.Target, m.MoveState.Target) || !reflect.DeepEqual(s.Transfer, m.Transfer) {
		return errors.New("migration state changed")
	}
	// Check before starting the copy and on both sides of the pre-drain
	// while Shared is still serving. A failed restore must not silence it.
	beforeDrain := m.phase == "" || m.phase == drainStep && s.User.Fences.Migration["phase"] == "waiting"
	if beforeDrain && s.Assignment.State == "serving" && s.Operation.CutoverCommittedAt == nil {
		if _, err := checkReplayBoundary(ctx, tx, m.Request); err != nil {
			return err
		}
	}
	if m.Request.Diskless && !m.lostDisklessTarget() {
		root, pod := m.disklessPod()
		if root.EphemeralWriter["podUid"] != pod.UID || root.EphemeralWriter["podName"] != pod.Name || pod.Terminating || pod.CrashLooping || !pod.GatewayContainerRunning {
			return errDisklessWriter
		}
	}
	if m.Request.ReturnInstance != "" && m.Operation.CutoverCommittedAt != nil {
		if !reflect.DeepEqual(s.User.Home.HomeDisk, m.User.Home.HomeDisk) || !reflect.DeepEqual(s.User.Home.HomeStorage, m.User.Home.HomeStorage) {
			return errors.New("native return home changed")
		}
		empty, err := tx.Gateways.IsEmpty(ctx, s.Request.From)
		if err != nil {
			return err
		}
		if !empty {
			return errors.New("native source still assigned")
		}
	}
	if m.phase == drainStep || m.phase == stopStep || m.phase == resumeStep {
		drain := m.phase
		if drain == resumeStep {
			steps := s.Operation.Steps
			if len(steps) < 2 {
				return errors.New("missing deferred source drain")
			}
			previous, _ := steps[len(steps)-2].(map[string]any)
			drain, _ = previous["name"].(string)
			if previous["status"] != "skipped" || drain != drainStep && drain != stopStep || drain == stopStep && s.Request.ReturnInstance != "" {
				return errors.New("invalid deferred source drain")
			}
		}
		if s.Transfer != nil || s.Operation.CutoverCommittedAt != nil || s.Operation.SchedulerHandoff["forwardRecovery"] != nil ||
			drain == drainStep && s.Assignment.State != "serving" || drain == stopStep && s.Assignment.State != "quiescing" {
			return errors.New("source drain authority changed")
		}
		for _, mode := range []string{"keys", "pre"} {
			if mode == "pre" && s.Request.ReturnInstance != "" {
				continue
			}
			task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(s.Request.MigrationID, mode))
			if err != nil {
				return err
			}
			if !completedTask(task, s.Request) {
				return errors.New("source drain lost transfer evidence")
			}
		}
	}
	return nil
}
func (m *moveSession) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.move-check"}, func(tx *platformstate.Store) error { return m.read(ctx, tx) })
}

// Keep the latest 20 complete busy retries. A legacy or unrelated step
// interrupts this sequence and is never pruned.
func boundDrainHistory(steps []any) []any {
	matches := func(i int, name, status string) bool {
		if i < 0 {
			return false
		}
		step, _ := steps[i].(map[string]any)
		return step["name"] == name && step["status"] == status
	}
	end := len(steps)
	for n := 0; matches(end-1, resumeStep, "done"); n++ {
		start := end - 2
		switch {
		case matches(start, drainStep, "skipped"):
		case matches(start, stopStep, "skipped") && matches(start-1, drainStep, "done"):
			start--
		default:
			return steps
		}
		if n == 20 {
			return slices.Delete(steps, start, end)
		}
		end = start
	}
	return steps
}

func (m *moveSession) advance(ctx context.Context, next string, snapshot *platformstate.ScheduleTransfer) error {
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.advance"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		in, op, a := m.Request, m.Operation, m.Assignment
		// A competing worker may already have started writing the destination.
		// Once a final import exists only its normal recovery path can proceed.
		if m.phase == finalStep && next == revertStep && in.BuilderLease != "" {
			task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
			if err != nil {
				return err
			}
			if task != nil {
				return ErrWakePending
			}
		}
		now := m.Worker.Now().UnixMilli()
		fields := map[string]any{"lastProgressAt": now}
		if waitsToPause(op) {
			fields["waitingOn"], fields["nextAttemptAt"] = platformstate.Clear, platformstate.Clear
		}
		steps := slices.Clone(op.Steps)
		if m.phase == "" {
			if op.Input["sharedRebuildRetryOf"] != nil || op.Input["sharedRebuildRetryAuditId"] != nil || op.Input["sharedSourceRepairId"] != nil {
				if m.VerifyRetry == nil {
					return errors.New("missing Shared retry authority")
				}
				if err := m.VerifyRetry(ctx, tx, m.MoveState, now); err != nil {
					return err
				}
			}
			in.ClaimStartedAt = now
			m.Request = in
			fields["startedAt"] = now
			// The fenced claim consumes any pending readiness backoff.
			fields["nextAttemptAt"] = platformstate.Clear
			if op.FirstStartedAt == nil {
				fields["firstStartedAt"] = now
			}
			if m.QueuedRetry {
				fields["schedulerHandoffReleasedAt"] = platformstate.Clear
				fields["error"] = platformstate.Clear
			}
			fields["status"] = "running"
			agents := make([]string, len(in.Anchors))
			for i, anchor := range in.Anchors {
				agents[i] = anchor.AgentID
			}
			fields["output"] = map[string]any{"sharedMoveVersion": "1", "transferAgentIds": agents, "identity": m.identity(), "targetEndpoint": m.SharedMove.Target, "sourceEndpoint": m.SharedMove.Source, "sourcePodUid": m.SharedMove.Source.UID}
			if in.Diskless {
				root, _ := m.disklessPod()
				fields["output"].(map[string]any)["disklessWriter"] = disklessPin(root)
			}
			if in.ReturnInstance != "" {
				fields["output"].(map[string]any)["returnInstance"] = in.ReturnInstance
			}
			if in.BuilderLease != "" {
				fields["output"].(map[string]any)["targetPodUid"] = m.SharedMove.Target.UID
				if m.retirement != nil {
					fields["output"].(map[string]any)["priorSchedulerDigest"] = m.retirement.digest()
				}
			}
			fields["schedulerHandoff"] = m.handoff()
			fields["schedulerHandoffReleased"] = false
			// The broker allows the serving source to converge its activation
			// manifest during preparation and drain only. Quiescence closes it.
			if err := tx.Users.SetFence(ctx, in.UID, "migration", map[string]any{"operationId": op.ID, "state": "preparing", "phase": "preparing", "startedAt": now}, m.ExpectedPreparation()); err != nil {
				return err
			}
		} else {
			if in.Diskless {
				root, _ := m.disklessPod()
				pin := disklessPin(root)
				if !reflect.DeepEqual(op.Output["disklessWriter"], pin) {
					output := maps.Clone(op.Output)
					output["disklessWriter"] = pin
					fields["output"] = output
				}
			}
			last := steps[len(steps)-1].(map[string]any)
			status := "done"
			if next == resumeStep {
				status = "skipped"
			}
			if next == retryNativeStep || next == stopNativeStep || next == revertStep || m.phase == flushStep && next == flushStep {
				status = "failed"
			}
			steps[len(steps)-1] = map[string]any{"name": m.phase, "status": status, "startedAt": last["startedAt"], "completedAt": now}
		}
		if snapshot != nil {
			expected := removeStep
			if in.ReturnInstance != "" {
				expected = flushStep
			} else if next == revertStep {
				// Snapshotting fences movable jobs before the supervisor knows
				// whether every other job can move. Save those original records
				// and the failed step atomically for a source-only restoration.
				expected = revertStep
				ids, err := JobIDs(in, snapshot.Records)
				if err != nil {
					return err
				}
				blocked := scheduleSkipError(ids, snapshot.Skipped)
				if blocked == nil {
					return errors.New("unexpected schedule rollback")
				}
				steps[len(steps)-1].(map[string]any)["error"] = blocked.Error()
				if snapshot.Skipped == nil {
					// The journal requires an array. The missing list is recorded
					// on the failed step and can never authorize a forward move.
					snapshot.Skipped = []any{}
				}
			}
			if m.phase != stopStep || next != expected || m.Transfer != nil {
				return errors.New("schedule snapshot already present")
			}
			if err := tx.ScheduleTransfers.Create(ctx, *snapshot); err != nil {
				return err
			}
		}
		if next == drainStep {
			marker := maps.Clone(m.User.Fences.Migration)
			marker["phase"] = "waiting"
			if m.phase == resumeStep {
				// Preserve this claim and the staged transfer. Only publish a
				// serving assignment after the matching ingress resume receipt.
				if a.State == "quiescing" {
					if err := tx.Gateways.PatchAssignment(ctx, in.From, in.UID, map[string]any{"state": "serving", "updatedByOperationId": op.ID, "updatedAt": now}, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, States: []string{"quiescing"}}); err != nil {
						return err
					}
				}
				marker["state"] = "preparing"
				fields["waitingOn"], fields["nextAttemptAt"] = waitForIdle, now+15_000
				steps = boundDrainHistory(steps)
			}
			if err := tx.Users.SetFence(ctx, in.UID, "migration", marker, m.User.Fences.Migration); err != nil {
				return err
			}
		}
		if next == stopStep || next == "" && m.phase == revertStep {
			marker := any(platformstate.Clear)
			state := "serving"
			if next == stopStep {
				state = "quiescing"
				marker = map[string]any{"state": "moving", "phase": "transferring", "operationId": op.ID, "startedAt": in.ClaimStartedAt}
			}
			if err := tx.Users.SetFence(ctx, in.UID, "migration", marker, m.User.Fences.Migration); err != nil {
				return err
			}
			if a.State != state {
				if err := tx.Gateways.PatchAssignment(ctx, in.From, in.UID, map[string]any{"state": state, "updatedByOperationId": op.ID, "updatedAt": now}, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, States: []string{a.State}}); err != nil {
					return err
				}
			}
		}
		if next == finalStep {
			m.phase = next
			fields["schedulerHandoff"] = m.handoff()
			fields["schedulerHandoffReleased"] = false
		}
		if in.ReturnInstance != "" {
			if err := m.nativeTransition(ctx, tx, next, fields, now); err != nil {
				return err
			}
		}
		if next == restoreStep && m.retirement != nil {
			if m.phase != retirePriorStep || !m.retired || op.CutoverCommittedAt == nil || m.User.Gateway.GatewayID != in.To {
				return errRetirement
			}
			if err := tx.Users.SetFence(ctx, in.UID, "pendingNativeSchedulerRetirement", platformstate.Clear, m.retirement.Receipt); err != nil {
				return err
			}
			output := maps.Clone(op.Output)
			delete(output, "priorSchedulerDigest")
			output["retiredSchedulerMigrationId"] = m.retirement.Receipt["migrationId"]
			fields["output"] = output
		}
		schedulesPending := m.phase == revertStep && m.sourceReplaced() && m.Transfer != nil && len(m.Transfer.Records) > 0
		if m.phase == restoreStep || next == "" && m.phase == revertStep && m.Transfer != nil && m.Transfer.RestoredTo == "" && !schedulesPending {
			at := in.To
			if m.phase == revertStep {
				at = in.From
			}
			if m.Transfer == nil {
				return errors.New("missing transfer")
			}
			if err := tx.ScheduleTransfers.Patch(ctx, in.UID, in.MigrationID, map[string]any{"restoreAttemptedTo": at, "restoreAttemptedAt": now, "restoreFailures": []any{}, "restoredTo": at, "restoredAt": now}, m.Transfer.Revision); err != nil {
				return err
			}
		}
		if next == "" {
			fields["completedAt"] = now
			fields["schedulerHandoffReleased"] = true
			fields["schedulerHandoffReleasedAt"] = now
			fields["status"] = "succeeded"
			fields["rolledBack"] = false
			if m.phase == revertStep {
				fields["rolledBack"] = true
				fields["status"] = "failed"
				reason := "shared migration failed before final sync"
				if cancelledRevert(op.Steps) {
					reason = cancelledRolledBack
					if prior, _ := op.Steps[len(op.Steps)-2].(map[string]any); prior["name"] == finalStep {
						reason = cancelledUncommittedFinal
					}
				}
				fields["error"] = reason + "; source retained"
				if schedulesPending {
					fields["error"] = reason + "; source retained on a replaced pod; schedules await restore from the schedule transfer"
				} else if reason != cancelledRolledBack && reason != cancelledUncommittedFinal && (m.discardsReplacedTarget() || m.lostDisklessTarget()) {
					fields["error"] = "isolated target pod replaced before cutover; source retained"
				}
			}
		} else {
			steps = append(steps, map[string]any{"name": next, "status": "running", "startedAt": now})
		}
		fields["steps"] = steps
		return tx.Journal.PatchOperation(ctx, op.ID, fields, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}

// ReadMove checks the saved preparation against this exact operation, lease
// and Shared epoch. The transfer worker rechecks it before every signed call.
func (s MoveState) operatorRebind() *surge.OperatorRebind {
	in := s.Request
	if s.Operation.Input["source"] != "operator-isolated-gateway" ||
		s.Operation.CutoverCommittedAt != nil || s.Operation.Status != "running" ||
		!validMoveOwner(in, s.Source, s.Target, s.User, s.Operation, s.retirement) {
		return nil
	}
	proof := &surge.OperatorRebind{UID: in.UID, LeaseID: in.BuilderLease, SourceGatewayID: in.From, SourceEpoch: in.Epoch, ClaimStartedAt: in.ClaimStartedAt}
	switch {
	case s.retirement != nil:
		proof.TargetPodUID = compute.GatewayVMPodName(in.To, s.retirement.Instance)
	case s.warm != nil:
		proof.TargetPodUID = compute.GatewayVMPodName(in.To, s.warm.instance)
		proof.Generation = s.Target.Allocation.Generation
		proof.ReturnMigrationID = "mig-" + s.warm.prior
	case s.first != nil:
		proof.TargetPodUID = compute.GatewayVMPodName(in.To, s.first.instance)
	default:
		return nil
	}
	return proof
}

func (m *moveSession) transfer(ctx context.Context, mode string) error {
	w, in := m.Worker, m.Request
	task, err := w.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
	if err != nil {
		return err
	}
	if completedTask(task, in) {
		if mode != "final" || !verifiesImport(in) {
			return nil
		}
		return w.Client.VerifyTarget(ctx, surge.SurgeUserTransferReq{GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID, SourcePod: m.SharedMove.Source, TargetPod: m.SharedMove.Target})
	}
	if m.first != nil && (mode == "pre" || mode == "final") {
		if err := m.first.verify(ctx, m.VM, in, m.SharedMove.Target); err != nil {
			return err
		}
	}
	w.Check = func(ctx context.Context, _ HandoffRequest) error { return m.check(ctx) }
	w.operatorRebind = m.operatorRebind()
	w.TargetHeld = m.TargetHeld
	return w.Run(ctx, in, m.SharedMove.Source, m.SharedMove.Target, mode)
}
func (m *moveSession) do(ctx context.Context) error {
	if m.Request.BuilderLease != "" {
		switch m.phase {
		case drainStep, stopStep, removeStep, resumeStep, revertStep:
			return withBuilderSource(ctx, m.Worker, m.Request, m.runStep)
		}
	}
	return m.runStep(ctx)
}

func (m *moveSession) runStep(ctx context.Context) error {
	in, client := m.Request, m.Worker.Client
	src := surge.MoveEndpoint{Pod: m.SharedMove.Source, GatewayID: in.From, MigrationID: in.MigrationID, Slug: in.Slug}
	dst := surge.MoveEndpoint{Pod: m.SharedMove.Target, GatewayID: in.To, MigrationID: in.MigrationID, Slug: in.Slug}
	if err := m.check(ctx); err != nil {
		return err
	}
	if m.warm != nil && (m.phase == "" || m.phase == finalStep) {
		if err := m.warm.verify(ctx, m.VM, in, dst.Pod); err != nil {
			return err
		}
		if err := m.check(ctx); err != nil {
			return err
		}
	}
	if m.retirement != nil {
		// Verify physical custody before admission and again before cutover. The
		// retirement RPC needs the committed target's running OpenClaw process.
		if m.phase == "" || m.phase == finalStep {
			if err := m.retirement.verify(ctx, m.VM, dst.Pod); err != nil {
				return err
			}
			if err := m.check(ctx); err != nil {
				return err
			}
		} else if m.Operation.CutoverCommittedAt != nil && m.phase != retirePriorStep {
			return errRetirement
		}
	}
	if m.phase == resumeStep {
		if err := client.Resume(ctx, src, false); err != nil {
			return err
		}
		return m.advance(ctx, drainStep, nil)
	}
	if m.phase == drainStep {
		if m.sharedPair() {
			if ready, err := m.nextToLeave(ctx); err != nil || !ready {
				return err
			}
		}
		err := client.Drain(ctx, src, true)
		if errors.Is(err, surge.ErrDrainPending) {
			return m.advance(ctx, resumeStep, nil)
		}
		if err != nil {
			if in.ReturnInstance != "" {
				return err
			}
			return errors.Join(err, m.advance(ctx, revertStep, nil))
		}
		return m.advance(ctx, stopStep, nil)
	}
	if in.ReturnInstance != "" {
		return m.native(ctx, src, dst)
	}
	var err error
	next := ""
	var snapshot *platformstate.ScheduleTransfer
	switch m.phase {
	case "":
		next = keysStep
	case keysStep:
		if err = m.transfer(ctx, "keys"); err != nil {
			return m.failedTransfer(ctx, "keys", err)
		}
		next = preStep
	case preStep:
		if err = m.transfer(ctx, "pre"); err != nil {
			return m.failedTransfer(ctx, "pre", err)
		}
		next = drainStep
	case stopStep:
		err = client.Drain(ctx, src, false)
		if errors.Is(err, surge.ErrDrainPending) {
			return m.advance(ctx, resumeStep, nil)
		}
		if err == nil {
			if err = m.check(ctx); err != nil {
				return err
			}
			var records, skipped []any
			records, skipped, err = client.SnapshotJobs(ctx, src)
			if err == nil {
				var ids []string
				ids, err = JobIDs(in, records)
				if err == nil {
					snapshot = &platformstate.ScheduleTransfer{MigrationID: in.MigrationID, UID: in.UID, Slug: in.Slug, SourceGatewayID: in.From, TargetGatewayID: in.To, SnapshotAt: m.Worker.Now().UnixMilli(), Records: records, Skipped: skipped}
					if blocked := scheduleSkipError(ids, skipped); blocked != nil {
						return errors.Join(blocked, m.advance(ctx, revertStep, snapshot))
					}
				}
			}
		}
		next = removeStep
	case removeStep:
		if m.Transfer == nil || m.Transfer.RestoredTo != "" {
			return errors.New("missing schedule snapshot")
		}
		ids, e := JobIDs(in, m.Transfer.Records)
		if e != nil {
			return e
		}
		if err = client.RemoveJobs(ctx, src, ids); err == nil {
			err = m.Preflight(ctx, in, m.check)
			// Another move between these gateways is still working. Keep this
			// step running: the controller repeats it and counts the failure.
			var busy *storeLockWaitError
			if errors.As(err, &busy) {
				return err
			}
		}
		next = flushStep
	case flushStep:
		if m.Transfer == nil || m.Transfer.RestoredTo != "" || m.Operation.CutoverCommittedAt != nil || m.Assignment.State != "quiescing" {
			return errors.New("source flush lost migration authority")
		}
		attempts := 0
		removed := false
		for _, raw := range m.Operation.Steps {
			st, _ := raw.(map[string]any)
			if st["name"] == removeStep && st["status"] == "done" {
				removed = true
			}
			if st["name"] == flushStep {
				attempts++
			}
		}
		if !removed {
			return errors.New("source schedule removal not checkpointed")
		}
		if err = client.Flush(ctx, src); err != nil {
			if !errors.Is(err, surge.ErrFlushRejected) {
				return err
			}
			if attempts < 3 {
				return errors.Join(err, m.advance(ctx, flushStep, nil))
			}
		}
		next = finalStep
	case finalStep:
		if m.Operation.CutoverCommittedAt == nil {
			// A restart after draining Shared can find the destination asleep.
			// Restore the source before starting a final import in that case.
			if in.BuilderLease != "" && m.Operation.SchedulerHandoff["builderAcknowledgment"] == nil {
				if _, err = checkReplayBoundary(ctx, m.Worker.DB, in); errors.Is(err, ErrWakePending) {
					task, readErr := m.Worker.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
					if readErr != nil {
						return readErr
					}
					if task != nil {
						return ErrWakePending
					}
					return m.advance(ctx, revertStep, nil)
				} else if err != nil {
					return err
				}
			}
			if err = m.transfer(ctx, "final"); err != nil {
				return err
			}
			if in.Diskless && in.ReturnLease != "" {
				return m.advance(ctx, verifyDisklessStep, nil)
			}
			if in.BuilderLease != "" && m.Operation.SchedulerHandoff["builderAcknowledgment"] == nil {
				return nil
			}
			// The final transfer can outlive an image proof. Recheck the physical
			// replacement and current claim just before committing ownership.
			if m.retirement != nil && m.retirement.ImageID != "" {
				if err = m.retirement.verify(ctx, m.VM, dst.Pod); err != nil {
					return err
				}
			}
			if err = m.check(ctx); err != nil {
				return err
			}
			return commitSharedCutover(ctx, m.Worker.DB, in, m.Worker.Now().UnixMilli(), m.Operation.Revision)
		}
		if in.BuilderLease != "" {
			if err = client.Resume(ctx, dst, true); err != nil {
				return err
			}
			if in.Diskless {
				return m.advance(ctx, verifyDisklessStep, nil)
			}
			if m.retirement != nil {
				return m.advance(ctx, retirePriorStep, nil)
			}
		}
		next = restoreStep
	case verifyDisklessStep:
		// A prepared Builder starts only after cutover and target resume.
		// On return the Shared import must be verified before committing.
		activating := in.BuilderLease != ""
		if !in.Diskless || activating != (m.Operation.CutoverCommittedAt != nil) || m.Transfer == nil || m.Transfer.RestoredTo != "" {
			return errDisklessWriter
		}
		if err := client.VerifyDisklessTarget(ctx, dst, activating); err != nil {
			return err
		}
		next = cutoverDisklessStep
		if activating {
			next = restoreStep
		}
	case cutoverDisklessStep:
		if !in.Diskless || in.ReturnLease == "" || !verifiedDisklessCutover(m.Operation) {
			return errDisklessWriter
		}
		if m.Operation.CutoverCommittedAt == nil {
			return commitSharedCutover(ctx, m.Worker.DB, in, m.Worker.Now().UnixMilli(), m.Operation.Revision)
		}
		next = restoreStep
	case retirePriorStep:
		if m.retirement == nil || m.Operation.CutoverCommittedAt == nil || m.Transfer == nil || m.Transfer.RestoredTo != "" {
			return errRetirement
		}
		if err = m.retirement.retire(ctx, m.VM, dst.Pod, m.check, client.CallSchedulerMigration); err != nil {
			return err
		}
		m.retired = true
		next = restoreStep
	case restoreStep:
		if m.Operation.CutoverCommittedAt == nil || m.Transfer == nil {
			return errors.New("attempted schedule restore before cutover")
		}
		if err = client.RestoreJobs(ctx, dst, m.Transfer.Records); err != nil {
			return err
		}
		next = cleanupStep
	case cleanupStep:
		if m.Operation.CutoverCommittedAt == nil || m.Transfer == nil || m.Transfer.RestoredTo != in.To {
			return errors.New("source unmount before schedule restoration")
		}
		if err = client.Unmount(ctx, src.Pod, in.From, in.MigrationID, in.Slug); err != nil {
			return err
		}
		if in.ReturnLease != "" && in.ReturnInstance == "" {
			m.UnmountedSourcePodUID = src.Pod.UID
		}
	case revertStep:
		if m.Operation.CutoverCommittedAt != nil || m.Operation.SchedulerHandoff["forwardRecovery"] != nil {
			return errors.New("cannot reverse committed migration")
		}
		finalTaskSeen := false
		for _, mode := range []string{"keys", "pre", "final"} {
			task, e := m.Worker.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
			if e != nil {
				return e
			}
			if mode == "final" && task != nil {
				finalTaskSeen = true
			}
			if task != nil && task.Status == "running" && (mode != "final" || m.discardsReplacedTarget() || m.TargetGone) {
				reason := "move rolled back before cutover"
				if m.TargetGone {
					reason = "target gateway has no pod"
				} else if m.discardsReplacedTarget() {
					reason = "target pod replaced before cutover"
				}
				if e = m.Worker.Discard(ctx, *task, m.SharedMove.Target, reason); e != nil {
					return e
				}
			} else if task != nil && mode == "final" && !m.discardsReplacedTarget() && !m.lostDisklessTarget() &&
				!((cancelledRevert(m.Operation.Steps) || m.TargetGone) && in.BuilderLease != "" && task.Status == "failed" && task.Error != nil && m.Operation.SchedulerHandoff["builderAcknowledgment"] == nil) {
				return errors.New("target import still holds state")
			}
		}
		if !m.TargetGone {
			if err = client.Unmount(ctx, dst.Pod, in.To, in.MigrationID, in.Slug); err != nil {
				return err
			}
		}
		priorDrainFailed := false
		if n := len(m.Operation.Steps); n >= 2 {
			prior, _ := m.Operation.Steps[n-2].(map[string]any)
			priorDrainFailed = (prior["name"] == drainStep || prior["name"] == resumeStep) && prior["status"] == "failed"
		}
		// The rights belong to the gateway, so a replaced source pod needs them too.
		if finalTaskSeen && m.Assignment.State == "quiescing" && m.RevertStores != nil {
			if err = m.RevertStores(ctx, in, m.check); err != nil {
				return err
			}
		}
		if (m.Assignment.State == "quiescing" || priorDrainFailed) && !m.sourceReplaced() {
			if err = m.check(ctx); err != nil {
				return err
			}
			if err = client.Resume(ctx, src, false); err != nil {
				return err
			}
			if m.Transfer != nil {
				if err = m.check(ctx); err != nil {
					return err
				}
				if err = client.RestoreJobs(ctx, src, m.Transfer.Records); err != nil {
					return err
				}
			}
		}
	default:
		return errors.New("invalid migration checkpoint")
	}
	if err != nil {
		return errors.Join(err, m.advance(ctx, revertStep, nil))
	}
	return m.advance(ctx, next, snapshot)
}

func (sm SharedMove) Run(ctx context.Context, op platformstate.OperationRecord) error {
	if sm.CheckPair == nil || sm.Preflight == nil || sm.Worker.Now == nil || sm.Worker.Client == nil || sm.Worker.DB == nil || sm.Worker.PrepareStores == nil || sm.Worker.Pod.UID == "" || sm.Worker.Pod.Name == "" {
		return errors.New("shared migration dependencies missing")
	}
	for i := 0; i < 14; i++ {
		if op.NextAttemptAt != nil && *op.NextAttemptAt > sm.Worker.Now().UnixMilli() {
			return nil
		}
		var state MoveState
		err := sm.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.read-move", ReadOnly: true}, func(tx *platformstate.Store) error {
			var e error
			state, e = readMove(ctx, tx, op, sm.TargetGone)
			return e
		})
		if err != nil {
			return err
		}
		m := moveSession{SharedMove: sm, MoveState: state}
		if op.Status == "running" {
			if len(op.Steps) == 0 {
				return errors.New("shared migration has no checkpoint")
			}
			last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
			m.phase, _ = last["name"].(string)
			if m.phase == "" || last["status"] != "running" || !reflect.DeepEqual(op.SchedulerHandoff, m.handoff()) {
				return errors.New("migration checkpoint mismatch")
			}
		}
		phaseName := m.phase
		if phaseName == "" {
			phaseName = "claim"
		} else if phaseName == finalStep && m.Operation.CutoverCommittedAt != nil && m.Request.ReturnInstance != "" {
			phaseName = "checkpoint"
		}
		phaseStart := sm.Worker.Now()
		if op.Status == "running" && op.Output["identity"] != m.identity() {
			rebind := m.rebindDestination
			rebindPhase := "rebind"
			if m.reversible() || cancelledRevert(m.Operation.Steps) || m.TargetGone && m.phase == revertStep || m.lostDisklessTarget() {
				rebind = m.reverse
				rebindPhase = "rollback"
			}
			if err := rebind(ctx); err != nil {
				if sm.OnPhase != nil {
					sm.OnPhase(rebindPhase, "failed", max(int64(0), sm.Worker.Now().Sub(phaseStart).Milliseconds()))
				}
				return err
			}
			if sm.OnPhase != nil {
				sm.OnPhase(rebindPhase, "done", max(int64(0), sm.Worker.Now().Sub(phaseStart).Milliseconds()))
			}
		} else if err := m.do(ctx); err != nil {
			if errors.Is(err, errAwaitingCheckpoint) {
				if sm.OnPhase != nil {
					sm.OnPhase(phaseName, "waiting", max(int64(0), sm.Worker.Now().Sub(phaseStart).Milliseconds()))
				}
				return nil
			}
			if sm.OnPhase != nil {
				sm.OnPhase(phaseName, "failed", max(int64(0), sm.Worker.Now().Sub(phaseStart).Milliseconds()))
			}
			return err
		} else if sm.OnPhase != nil {
			sm.OnPhase(phaseName, "done", max(int64(0), sm.Worker.Now().Sub(phaseStart).Milliseconds()))
		}
		current, err := sm.Worker.DB.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil {
			return errors.New("migration lost")
		}
		if current.Status != "running" {
			return nil
		}
		op = *current
	}
	return errors.New("migration step limit reached")
}

func (m *moveSession) failedTransfer(ctx context.Context, mode string, cause error) error {
	task, err := m.Worker.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(m.Request.MigrationID, mode))
	if err != nil || task == nil || task.Status != "failed" || task.StartedAt < m.Request.ClaimStartedAt || task.Slug != m.Request.Slug || task.SourceGatewayID != m.Request.From || task.TargetGatewayID != m.Request.To {
		return errors.Join(err, cause)
	}
	// A failed automatic Shared move ends its drain until an operator repairs it.
	// Keep this step running: the controller repeats it and counts the failure.
	if m.sharedPair() && retirementTime(m.Operation.Output, "retryCount") < earlyCopyRetries {
		return cause
	}
	return errors.Join(cause, m.advance(ctx, revertStep, nil))
}

func (m *moveSession) sharedPair() bool {
	return m.MoveState.Source.GatewayClass == "shared" && m.MoveState.Target.GatewayClass == "shared" &&
		m.Request.BuilderLease == "" && m.Request.ReturnLease == "" && m.Request.ReturnInstance == ""
}

func (m *moveSession) sourceReplaced() bool {
	uid, _ := m.Operation.Output["sourcePodUid"].(string)
	return uid != "" && uid != m.SharedMove.Source.UID
}

func (m *moveSession) reversible() bool {
	in, op := m.Request, m.Operation
	uid, _ := op.Output["sourcePodUid"].(string)
	target := m.MoveState.Target.GatewayClass == "shared" && in.BuilderLease == "" ||
		m.MoveState.Target.GatewayClass == "isolated" && in.BuilderLease != "" && (m.TargetPodBacked && m.Assignment.State == "quiescing" || m.onlySourceChanged() && (m.Assignment.State == "serving" || m.phase != finalStep))
	return uid != "" && op.CutoverCommittedAt == nil && op.SchedulerHandoff["forwardRecovery"] == nil && in.ReturnLease == "" && in.ReturnInstance == "" &&
		m.MoveState.Source.GatewayClass == "shared" && target
}

func (m *moveSession) discardsReplacedTarget() bool {
	_, replaced := m.Operation.Output["replacedTargetEndpoint"]
	return replaced && m.Request.BuilderLease != "" && m.TargetPodBacked && (!m.sourceReplaced() || m.phase == revertStep)
}

func (m *moveSession) reverse(ctx context.Context) error {
	if m.Request.BuilderLease != "" && !m.lostDisklessTarget() {
		final, err := m.Worker.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(m.Request.MigrationID, "final"))
		if err != nil {
			return err
		}
		if final != nil && m.phase == finalStep && (m.sourceReplaced() || !m.targetChanged()) {
			return m.rebindDestination(ctx)
		}
	}
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.reverse-replaced-pod"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		op := m.Operation
		now := m.Worker.Now().UnixMilli()
		output := maps.Clone(op.Output)
		if m.Request.BuilderLease != "" {
			prior, err := recordedPod(op.Output["targetEndpoint"])
			if err != nil {
				return err
			}
			prior.Ready = m.SharedMove.Target.Ready
			if !m.TargetGone && prior != m.SharedMove.Target {
				output["replacedTargetEndpoint"] = op.Output["targetEndpoint"]
			}
		}
		output["identity"], output["targetEndpoint"] = m.identity(), m.SharedMove.Target
		fields := map[string]any{"output": output, "lastProgressAt": now}
		if waitsToPause(op) {
			fields["waitingOn"], fields["nextAttemptAt"] = platformstate.Clear, platformstate.Clear
		}
		if m.phase != revertStep {
			steps := slices.Clone(op.Steps)
			last := steps[len(steps)-1].(map[string]any)
			steps[len(steps)-1] = map[string]any{"name": m.phase, "status": "failed", "startedAt": last["startedAt"], "completedAt": now, "error": "gateway pod replaced"}
			fields["steps"] = append(steps, map[string]any{"name": revertStep, "status": "running", "startedAt": now})
		}
		return tx.Journal.PatchOperation(ctx, op.ID, fields, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}

func (m *moveSession) rebindFlushedSource(ctx context.Context, blocked error) error {
	op, in := m.Operation, m.Request
	builder := in.BuilderLease != ""
	if builder && !m.TargetPodBacked || m.phase != finalStep || in.ReturnLease != "" || in.ReturnInstance != "" || op.CutoverCommittedAt != nil || m.Assignment.State != "quiescing" || m.Transfer == nil || m.Transfer.RestoredTo != "" || !m.onlySourceChanged() {
		return blocked
	}
	prior, err := recordedPod(op.Output["targetEndpoint"])
	if err != nil {
		return err
	}
	prior.Ready = m.SharedMove.Target.Ready
	if prior != m.SharedMove.Target || builder && op.Output["targetPodUid"] != prior.UID {
		return blocked
	}
	flushed := func(tx *platformstate.Store) error {
		task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
		if err != nil {
			return err
		}
		if builder {
			ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
			if !completedTask(task, in) || !validBuilderAck(ack, in, prior.UID, task.AttemptID) {
				return blocked
			}
		} else if !completedTask(task, in) {
			return blocked
		}
		return nil
	}
	if err := flushed(m.Worker.DB); err != nil {
		return err
	}
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.rebind-flushed-source"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		if err := flushed(tx); err != nil {
			return err
		}
		return m.recordReboundSource(ctx, tx)
	})
}

func (m *moveSession) targetChanged() bool {
	prior, err := recordedPod(m.Operation.Output["targetEndpoint"])
	prior.Ready = m.SharedMove.Target.Ready
	return err != nil || prior != m.SharedMove.Target
}

func (m *moveSession) onlySourceChanged() bool {
	op := m.Operation
	prior, err := recordedPod(op.Output["sourceEndpoint"])
	current := m.SharedMove.Source
	restarted := current.GatewayContainerID != "" && current.GatewayContainerID != prior.GatewayContainerID || current.EdgeContainerID != "" && current.EdgeContainerID != prior.EdgeContainerID
	if err != nil || prior.UID == "" || current.UID == "" || current.UID == prior.UID && !restarted {
		return false
	}
	before := *m
	before.SharedMove.Source = prior
	return op.Output["identity"] == before.identity()
}

func (m *moveSession) rebindCommittedSource(ctx context.Context, blocked error) error {
	in := m.Request
	if in.ReturnLease != "" || in.ReturnInstance != "" || m.MoveState.Source.GatewayClass != "shared" || !m.onlySourceChanged() {
		return blocked
	}
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.rebind-committed-source"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		return m.recordReboundSource(ctx, tx)
	})
}

func (m *moveSession) recordReboundSource(ctx context.Context, tx *platformstate.Store) error {
	op := m.Operation
	output := maps.Clone(op.Output)
	output["identity"], output["sourceEndpoint"], output["reboundSourcePodUid"] = m.identity(), m.SharedMove.Source, m.SharedMove.Source.UID
	return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"output": output, "lastProgressAt": m.Worker.Now().UnixMilli()}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
}

func recordedPod(v any) (surge.SurgePod, error) {
	var pod surge.SurgePod
	raw, err := json.Marshal(v)
	if err != nil {
		return pod, err
	}
	return pod, json.Unmarshal(raw, &pod)
}

func (m *moveSession) rebindDestination(ctx context.Context) error {
	op, in := m.Operation, m.Request
	blocked := errors.New("migration checkpoint mismatch")
	if op.CutoverCommittedAt != nil {
		return m.rebindCommittedSource(ctx, blocked)
	}
	if in.BuilderLease != "" && !m.TargetPodBacked && !m.onlySourceChanged() {
		return m.rebindUpgradedBuilderTarget(ctx, blocked)
	}
	if in.BuilderLease != "" || m.onlySourceChanged() {
		return m.rebindFlushedSource(ctx, blocked)
	}
	if m.ProveReplacement == nil || m.phase != finalStep || in.BuilderLease != "" || op.CutoverCommittedAt != nil || m.Assignment.State != "quiescing" || m.Transfer == nil || m.Transfer.RestoredTo != "" || op.SchedulerHandoff["forwardRecovery"] == nil {
		return blocked
	}
	var old surge.SurgePod
	raw, err := json.Marshal(op.Output["targetEndpoint"])
	if err != nil || json.Unmarshal(raw, &old) != nil {
		return blocked
	}
	prior := *m
	prior.SharedMove.Target = old
	current := m.SharedMove.Target
	if op.Output["identity"] != prior.identity() || old.Name == "" || old.UID == "" || current.Name == "" || current.UID == "" || current.UID == old.UID || current.GatewayContainerID == "" || current.GatewayContainerID == old.GatewayContainerID || current.EdgeContainerID == "" || current.EdgeContainerID == old.EdgeContainerID || !current.Ready || current.Terminating || current.CrashLooping || !current.GatewayContainerRunning {
		return blocked
	}
	for _, images := range [][2]string{{old.ObservedGatewayImage, current.ObservedGatewayImage}, {old.ObservedEdgeImage, current.ObservedEdgeImage}} {
		before := surge.ImmutableImage(images[0])
		if before == "" || before != surge.ImmutableImage(images[1]) {
			return blocked
		}
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	if err := m.ProveReplacement(ctx, m.MoveState, old); err != nil {
		return err
	}
	taskID := platformstate.MigrationTransferTaskID(in.MigrationID, "final")
	task, err := m.Worker.DB.MigrationTasks.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if task != nil {
		if task.Kind != "gateway-rsync-transfer" || task.Mode != "final" || task.MigrationID != in.MigrationID || task.Slug != in.Slug || task.SourceGatewayID != in.From || task.TargetGatewayID != in.To || task.StartedAt < in.ClaimStartedAt || task.AttemptID == "" || task.Attempt < 1 || task.Status != "failed" && task.Status != "running" || m.Worker.Recover == nil {
			return blocked
		}
		if err := m.Worker.Recover(ctx, *task, current); err != nil {
			return err
		}
	}
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.replace-destination"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		live, err := tx.MigrationTasks.Get(ctx, taskID)
		if err != nil {
			return err
		}
		if (task == nil) != (live == nil) || live != nil && task.Revision != live.Revision {
			return blocked
		}
		output := maps.Clone(op.Output)
		output["identity"], output["targetEndpoint"], output["replacedPodUid"] = m.identity(), current, old.UID
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"output": output, "lastProgressAt": m.Worker.Now().UnixMilli()}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}

func (m *moveSession) rebindUpgradedBuilderTarget(ctx context.Context, blocked error) error {
	op, in := m.Operation, m.Request
	target := m.MoveState.Target
	if op.CutoverCommittedAt != nil || in.BuilderLease == "" || m.TargetPodBacked || in.Diskless ||
		in.ReturnLease != "" || in.ReturnInstance != "" || m.sourceReplaced() ||
		op.Input["source"] != "builder-activation-lease" || op.SchedulerHandoff["builderAcknowledgment"] != nil ||
		target.GatewayClass != "isolated" || target.LiveRelease == nil || *target.LiveRelease != target.DesiredRelease ||
		in.ToRelease != target.DesiredRelease || in.ToRelease <= 1 {
		return blocked
	}
	mode := ""
	switch m.phase {
	case keysStep:
		mode = "keys"
	case preStep:
		mode = "pre"
	case finalStep:
		mode = "final"
	case drainStep, resumeStep, stopStep, removeStep, flushStep:
	case revertStep:
		if !cancelledRevert(op.Steps) {
			return blocked
		}
	default:
		return blocked
	}
	claimAt := retirementTime(op.StallPark, "claimStartedAt")
	parkedAt := retirementTime(op.StallPark, "parkedAt")
	resumedAt := retirementTime(op.StallPark, "resumedAt")
	if op.StallPark == nil || claimAt <= 0 || claimAt != in.ClaimStartedAt || parkedAt < claimAt || resumedAt < parkedAt {
		return blocked
	}
	old, err := recordedPod(op.Output["targetEndpoint"])
	if err != nil {
		return blocked
	}
	current := m.SharedMove.Target
	if old.UID == "" || current.UID != old.UID || op.Output["targetPodUid"] != current.UID ||
		old.Name == "" || current.Name != old.Name || old.PodIP == "" || current.PodIP == "" ||
		current.GatewayContainerID == "" || current.EdgeContainerID == "" ||
		current.Terminating || current.CrashLooping || !current.GatewayContainerRunning ||
		surge.ImmutableImage(old.ObservedGatewayImage) == "" || surge.ImmutableImage(current.ObservedGatewayImage) == "" ||
		surge.ImmutableImage(old.ObservedEdgeImage) == "" || surge.ImmutableImage(current.ObservedEdgeImage) == "" {
		return blocked
	}
	verifyLineage := func(tx *platformstate.Store) (int, error) {
		ops, err := tx.Journal.ListOperationsByGateway(ctx, in.To, 50)
		if err != nil {
			return 0, err
		}
		curRel := in.ToRelease
		for range 16 {
			rel, err := tx.Gateways.GetRelease(ctx, in.To, curRel)
			if err != nil {
				return 0, err
			}
			if rel == nil || rel.GatewayID != in.To || rel.Release != curRel || rel.SourceRelease == nil ||
				rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
				return 0, blocked
			}
			prevRel := *rel.SourceRelease
			if prevRel < 1 || prevRel >= curRel {
				return 0, blocked
			}
			rolled := false
			for _, roll := range ops {
				if roll.Kind != "rollout" || (roll.GatewayID != nil && *roll.GatewayID != in.To) ||
					roll.Input["gatewayId"] != in.To || retirementTime(roll.Input, "targetRelease") != int64(curRel) ||
					roll.CreatedAt < in.ClaimStartedAt {
					continue
				}
				if curRel == in.ToRelease && (roll.Status != "succeeded" || roll.CompletedAt == nil ||
					roll.CancellationRequestedAt != nil || roll.SupersededBy != nil) {
					continue
				}
				rolled = true
				break
			}
			if !rolled {
				return 0, blocked
			}
			prior := *m
			prior.Request.ToRelease = prevRel
			prior.SharedMove.Target = old
			if op.Output["identity"] == prior.identity() {
				return prevRel, nil
			}
			if prevRel == 1 {
				break
			}
			curRel = prevRel
		}
		return 0, blocked
	}
	if _, err := verifyLineage(m.Worker.DB); err != nil {
		return err
	}
	var taskID string
	var task *platformstate.MigrationTransferTask
	if mode != "" {
		taskID = platformstate.MigrationTransferTaskID(in.MigrationID, mode)
		task, err = m.Worker.DB.MigrationTasks.Get(ctx, taskID)
		if err != nil {
			return err
		}
		if task != nil && !(mode != "final" && completedTask(task, in)) {
			if task.Kind != "gateway-rsync-transfer" || task.Mode != mode || task.MigrationID != in.MigrationID ||
				task.Slug != in.Slug || task.SourceGatewayID != in.From || task.TargetGatewayID != in.To ||
				task.StartedAt < in.ClaimStartedAt || task.AttemptID == "" || task.Attempt < 1 ||
				(task.Status != "failed" && task.Status != "running") || m.Worker.Recover == nil {
				return blocked
			}
			if err := m.Worker.Recover(ctx, *task, current); err != nil {
				return err
			}
		}
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.rebind-upgraded-builder"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		if _, err := verifyLineage(tx); err != nil {
			return err
		}
		if mode != "" {
			live, err := tx.MigrationTasks.Get(ctx, taskID)
			if err != nil {
				return err
			}
			if (task == nil) != (live == nil) || (live != nil && task.Revision != live.Revision) {
				return blocked
			}
		}
		output := maps.Clone(op.Output)
		output["identity"], output["targetEndpoint"], output["reboundTargetRelease"] = m.identity(), current, in.ToRelease
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"output": output, "lastProgressAt": m.Worker.Now().UnixMilli()}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}
