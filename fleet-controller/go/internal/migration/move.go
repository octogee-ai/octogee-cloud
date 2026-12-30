package migration

import (
	"cmp"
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
	moveEdge
	wake      *MoveState // pinned source-only recovery while the target sleeps
	phase     string
	src, dst  surge.MoveEndpoint
	snapshot  *platformstate.ScheduleTransfer
	scheduler string
	stopped   *compute.GuestDisks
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
func (m *moveSession) handoffAt(phase string) map[string]any {
	in := m.Request
	attempt := 1 + *cmp.Or(m.Operation.Attempts, new(int))
	h := map[string]any{"migrationId": fmt.Sprintf("%s:scheduler:%d:claim:%d", in.MigrationID, attempt, in.ClaimStartedAt), "uid": in.UID, "slug": in.Slug, "fromGatewayId": in.From, "toGatewayId": in.To, "scheduleTransfer": true}
	if in.ReturnInstance != "" {
		delete(h, "scheduleTransfer")
	}
	if in.BuilderLease != "" {
		if ack := m.Operation.SchedulerHandoff["builderAcknowledgment"]; ack != nil {
			h["builderAcknowledgment"] = ack
		}
	} else if phase == finalStep || phase == verifyDisklessStep || phase == cutoverDisklessStep || m.Operation.CutoverCommittedAt != nil {
		h["forwardRecovery"] = map[string]any{"schemaVersion": float64(1), "phase": "source-flushed", "sourceEpoch": float64(in.Epoch)}
	}
	return h
}
func (m *moveSession) read(ctx context.Context, tx *platformstate.Store) (MoveState, error) {
	lost := m.lostDisklessTarget()
	s, err := readMove(ctx, tx, m.Operation, lost)
	if err != nil {
		return s, err
	}
	if !reflect.DeepEqual(s.first, m.first) || !reflect.DeepEqual(s.warm, m.warm) || !reflect.DeepEqual(s.retirement, m.retirement) || !reflect.DeepEqual(s.Request, m.Request) || s.Assignment.Revision != m.Assignment.Revision || !SameGateway(s.Source, m.MoveState.Source) || !SameGateway(s.Target, m.MoveState.Target) || !reflect.DeepEqual(s.Transfer, m.Transfer) {
		return s, errors.New("migration state changed")
	}
	// Check before starting the copy and on both sides of the pre-drain
	// while Shared is still serving. A failed restore must not silence it.
	beforeDrain := m.phase == "" || m.phase == drainStep && s.User.Fences.Migration["phase"] == "waiting"
	if beforeDrain {
		if _, err := checkReplayBoundary(ctx, tx, m.Request); err != nil {
			return s, err
		}
	}
	if m.Request.Diskless && !lost {
		root, pod := m.disklessPod()
		if root.EphemeralWriter["podUid"] != pod.UID || root.EphemeralWriter["podName"] != pod.Name || pod.Terminating || pod.CrashLooping || !pod.GatewayContainerRunning {
			return s, errDisklessWriter
		}
	}
	if m.Request.ReturnInstance != "" && m.Operation.CutoverCommittedAt != nil {
		if !reflect.DeepEqual(s.User.Home.HomeDisk, m.User.Home.HomeDisk) || !reflect.DeepEqual(s.User.Home.HomeStorage, m.User.Home.HomeStorage) {
			return s, errors.New("native return home changed")
		}
		empty, err := tx.Gateways.IsEmpty(ctx, s.Request.From)
		if err != nil || !empty {
			return s, cmp.Or(err, errors.New("native source still assigned"))
		}
	}
	if m.phase == drainStep || m.phase == stopStep || m.phase == resumeStep {
		// Run pinned the full handoff to this operation revision. The
		// transfer tasks have independent revisions and must be reread.
		return s, s.Request.verifyTransfers(ctx, tx, s.Operation, false)
	}
	return s, nil
}
func (m *moveSession) check(ctx context.Context) error {
	return m.update(ctx, "migration.move-check", nil)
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

func (m *moveSession) claim(ctx context.Context, tx *platformstate.Store, fields map[string]any, now int64) error {
	in, op := m.Request, m.Operation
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
	out := map[string]any{"sharedMoveVersion": "1", "transferAgentIds": agents, "identity": m.identity(), "targetEndpoint": m.SharedMove.Target, "sourceEndpoint": m.SharedMove.Source, "sourcePodUid": m.SharedMove.Source.UID}
	if in.Diskless {
		root, _ := m.disklessPod()
		out["disklessWriter"] = disklessPin(root)
	}
	if in.ReturnInstance != "" {
		out["returnInstance"] = in.ReturnInstance
	}
	if in.BuilderLease != "" {
		out["targetPodUid"] = m.SharedMove.Target.UID
		if m.retirement != nil {
			out["priorSchedulerDigest"] = m.retirement.digest()
		}
	}
	fields["output"] = out
	// The broker allows the serving source to converge its activation
	// manifest during preparation and drain only. Quiescence closes it.
	return tx.Users.SetFence(ctx, in.UID, "migration", map[string]any{"operationId": op.ID, "state": "preparing", "phase": "preparing", "startedAt": now}, m.ExpectedPreparation())
}

// sourceState writes the assignment and the corresponding user fence together.
// Resuming a busy source or restoring ingress during wake keeps a preparation
// fence. Completing rollback clears it.
func (m *moveSession) sourceState(ctx context.Context, tx *platformstate.Store, next string, now int64) error {
	in, a := m.Request, m.Assignment
	state := "serving"
	var marker any = platformstate.Clear
	switch next {
	case drainStep:
		waiting := maps.Clone(m.User.Fences.Migration)
		waiting["state"], waiting["phase"] = "preparing", "waiting"
		marker = waiting
	case stopStep:
		state = "quiescing"
		marker = map[string]any{"state": "moving", "phase": "transferring", "operationId": m.Operation.ID, "startedAt": in.ClaimStartedAt}
	default:
		if m.phase != revertStep {
			return nil
		}
	}
	if err := tx.Users.SetFence(ctx, in.UID, "migration", marker, m.User.Fences.Migration); err != nil {
		return err
	}
	if a.State == state {
		return nil
	}
	return tx.Gateways.PatchAssignment(ctx, in.From, in.UID, map[string]any{"state": state, "updatedByOperationId": m.Operation.ID, "updatedAt": now}, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, States: []string{a.State}})
}

// Revalidate the endpoints and operation snapshot in the transaction that
// uses them. A nil callback performs just the read-only check.
func (m *moveSession) update(ctx context.Context, label string, apply func(*platformstate.Store, MoveState) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	return m.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: label, ReadOnly: apply == nil}, func(tx *platformstate.Store) error {
		state, err := m.read(ctx, tx)
		if err == nil && apply != nil {
			return apply(tx, state)
		}
		m.sourceRuntime = state.sourceRuntime
		return err
	})
}

func moveProgress(op platformstate.OperationRecord, now int64) map[string]any {
	fields := map[string]any{"lastProgressAt": now}
	if waitsToPause(op) {
		fields["waitingOn"], fields["nextAttemptAt"] = platformstate.Clear, platformstate.Clear
	}
	return fields
}

var closingStatus = map[string]string{resumeStep: "skipped", retryNativeStep: "failed", stopNativeStep: "failed", revertStep: "failed"}

// Execution, cancellation and replacement journal the same transition.
// A claim only opens a step. A terminal transition only closes one.
func moveSteps(op platformstate.OperationRecord, next string, now int64, note map[string]any) []any {
	steps := slices.Clone(op.Steps)
	if op.Status == "running" {
		last := currentStep(op)
		status := cmp.Or(closingStatus[next], "done")
		if next == flushStep && last["name"] == flushStep {
			status = "failed"
		}
		done := map[string]any{}
		maps.Copy(done, note)
		done["name"], done["status"], done["startedAt"], done["completedAt"] = last["name"], status, last["startedAt"], now
		steps[len(steps)-1] = done
		if last["name"] == resumeStep {
			steps = boundDrainHistory(steps)
		}
	}
	if next != "" {
		steps = append(steps, map[string]any{"name": next, "status": "running", "startedAt": now})
	}
	return steps
}

func (m *moveSession) advance(ctx context.Context, next string, failure error) error {
	return m.update(ctx, "migration.advance", func(tx *platformstate.Store, state MoveState) error {
		in, op := m.Request, m.Operation
		// A competing worker may already have started writing the destination.
		// Once a final import exists only its normal recovery path can proceed.
		if m.phase == finalStep && next == revertStep {
			task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
			if err != nil || task != nil {
				return cmp.Or(err, ErrWakePending)
			}
		}
		now := m.Worker.Now().UnixMilli()
		fields := moveProgress(op, now)
		var note map[string]any
		if m.phase == "" {
			if err := m.claim(ctx, tx, fields, now); err != nil {
				return err
			}
		} else if in.Diskless {
			root, _ := m.disklessPod()
			pin := disklessPin(root)
			if !reflect.DeepEqual(op.Output["disklessWriter"], pin) {
				output := maps.Clone(op.Output)
				output["disklessWriter"] = pin
				fields["output"] = output
			}
		}
		if m.snapshot != nil {
			// A blocked snapshot may already have fenced jobs. Keep it with
			// the failed step so rollback can restore them on the source.
			if failure != nil {
				note = map[string]any{"error": failure.Error()}
			}
			if err := tx.ScheduleTransfers.Create(ctx, *m.snapshot); err != nil {
				return err
			}
		}
		if err := m.sourceState(ctx, tx, next, now); err != nil {
			return err
		}
		if m.phase == resumeStep {
			fields["waitingOn"], fields["nextAttemptAt"] = waitForIdle, now+15_000
		}
		if m.phase == "" || next == finalStep {
			fields["schedulerHandoff"] = m.handoffAt(next)
			fields["schedulerHandoffReleased"] = false
		}
		if in.ReturnInstance != "" {
			if err := m.nativeTransition(ctx, tx, state, next, fields, now); err != nil {
				return err
			}
		}
		if m.phase == retirePriorStep {
			if err := tx.Users.SetFence(ctx, in.UID, "pendingNativeSchedulerRetirement", platformstate.Clear, m.retirement.Receipt); err != nil {
				return err
			}
			output := maps.Clone(op.Output)
			delete(output, "priorSchedulerDigest")
			output["retiredSchedulerMigrationId"] = m.retirement.Receipt["migrationId"]
			fields["output"] = output
		}
		rollingBack := m.phase == revertStep
		restoreSource := rollingBack && m.Transfer != nil && m.Transfer.RestoredTo == ""
		pending := restoreSource && m.sourceReplaced() && len(m.Transfer.Records) != 0
		// The live assignment still belongs to the source on rollback and
		// belongs to the target before restoration.
		if m.phase == restoreStep || restoreSource && !pending {
			if err := m.recordRestoration(ctx, tx, m.Assignment.GatewayID, now); err != nil {
				return err
			}
		}
		if next == "" {
			fields["completedAt"], fields["schedulerHandoffReleased"], fields["schedulerHandoffReleasedAt"] = now, true, now
			fields["status"], fields["rolledBack"] = "succeeded", rollingBack
			if rollingBack {
				fields["status"] = "failed"
				reason := "shared migration failed before final sync"
				cancelled := cancelledRevert(op.Steps)
				if cancelled {
					reason = cancelledRolledBack
					if stepFromEnd(m.Operation.Steps, 2)["name"] == finalStep {
						reason = cancelledUncommittedFinal
					}
				}
				fields["error"] = reason + "; source retained"
				if pending {
					fields["error"] = reason + "; source retained on a replaced pod; schedules await restore from the schedule transfer"
				} else if !cancelled && (m.discardsReplacedTarget() || m.lostDisklessTarget()) {
					fields["error"] = "isolated target pod replaced before cutover; source retained"
				}
			}
		}
		fields["steps"] = moveSteps(op, next, now, note)
		return tx.Journal.PatchOperation(ctx, op.ID, fields, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}

func (m *moveSession) recordRestoration(ctx context.Context, tx *platformstate.Store, at string, now int64) error {
	in := m.Request
	return tx.ScheduleTransfers.Patch(ctx, in.UID, in.MigrationID, map[string]any{"restoreAttemptedTo": at, "restoreAttemptedAt": now, "restoreFailures": []any{}, "restoredTo": at, "restoredAt": now}, m.Transfer.Revision)
}

// ReadMove checks the saved preparation against this exact operation, lease
// and Shared epoch. The transfer worker rechecks it before every signed call.
func (s MoveState) operatorRebind() *surge.OperatorRebind {
	in := s.Request
	if s.Operation.Input["source"] != "operator-isolated-gateway" ||
		s.Operation.CutoverCommittedAt != nil || s.Operation.Status != "running" {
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

func (m *moveSession) transfer(ctx context.Context) error {
	mode := transferMode[m.phase]
	w, in := m.Worker, m.Request
	task, err := w.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
	if err != nil {
		return err
	}
	if completedTask(task, in) {
		if mode != "final" || !verifiesImport(in) {
			return nil
		}
		return m.verifyImport(ctx)
	}
	if m.first != nil && mode != "keys" {
		if err := m.first.verify(ctx, m.VM, in, m.SharedMove.Target); err != nil {
			return err
		}
	}
	w.Check = func(ctx context.Context, _ HandoffRequest) error { return m.check(ctx) }
	w.operatorRebind = m.operatorRebind()
	w.TargetHeld = m.TargetHeld
	return w.Run(ctx, in, m.SharedMove.Source, m.SharedMove.Target, mode)
}

var locksSource = map[string]bool{drainStep: true, stopStep: true, removeStep: true, resumeStep: true, revertStep: true}

func (m *moveSession) do(ctx context.Context) error {
	if m.Request.BuilderLease != "" && locksSource[m.phase] {
		return withBuilderSource(ctx, m.Worker, m.Request, m.runStep)
	}
	return m.runStep(ctx)
}

func (m *moveSession) runStep(ctx context.Context) error {
	in := m.Request
	if (m.phase == "" || m.phase == finalStep) && (m.warm != nil || m.retirement != nil) {
		if err := m.check(ctx); err != nil {
			return err
		}
		// A retained warm guest has no pending scheduler retirement.
		var err error
		if m.warm != nil {
			err = m.warm.verify(ctx, m.VM, in, m.dst.Pod)
		} else {
			err = m.retirement.verify(ctx, m.VM, m.dst.Pod)
		}
		if err != nil {
			return err
		}
	}
	// advance revalidates both endpoints and ownership in the write path.
	if m.run == nil {
		return m.advance(ctx, m.next, nil)
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	if in.ReturnInstance != "" && m.Park == nil {
		return errors.New("native return dependencies missing")
	}
	if m.phase == drainStep && m.sharedPair() {
		if ready, err := m.nextToLeave(ctx); err != nil || !ready {
			return err
		}
	}
	// An in-place commit writes ownership itself. Reload the same checkpoint
	// on the target side, without appending a second journal entry.
	if err := m.run(m, ctx); err != nil || m.next == m.phase {
		return err
	}
	return m.advance(ctx, m.next, nil)
}

func (m *moveSession) begin(ctx context.Context) error {
	return m.Worker.Client.NativeSourceReady(ctx, m.src)
}

var transferMode = map[string]string{keysStep: "keys", preStep: "pre", finalStep: "final"}

func (m *moveSession) earlyCopy(ctx context.Context) error {
	cause := m.transfer(ctx)
	// Every early Shared failure keeps this step running until the
	// controller spends its retry budget, regardless of the task status.
	if cause == nil || m.sharedPair() && retirementTime(m.Operation.Output, "retryCount") < earlyCopyRetries {
		return cause
	}
	task, err := m.Worker.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(m.Request.MigrationID, transferMode[m.phase]))
	if err != nil || !m.Request.matchesTransfer(task) || task.Status != "failed" {
		return errors.Join(err, cause)
	}
	return m.abortOnError(ctx, cause)
}

// A released snapshot claim is terminal. The busy backoff makes the latest
// completed resume a stable retry boundary, including after a worker restart.
// Keep the durable scheduler handoff unchanged.
func (m *moveSession) snapshotClaim() string {
	for _, raw := range slices.Backward(m.Operation.Steps) {
		step, _ := raw.(map[string]any)
		if step["name"] == keysStep {
			break
		}
		if step["name"] == resumeStep && step["status"] == "done" {
			return fmt.Sprintf("%s:resume:%d", m.scheduler, retirementTime(step, "completedAt"))
		}
	}
	return m.scheduler
}

func (m *moveSession) resume(ctx context.Context) error {
	// If snapshot never committed, only the source knows which jobs it paused.
	var release string
	if m.Transfer == nil && (m.phase == revertStep || m.Assignment.State == "quiescing") {
		release = m.snapshotClaim()
	}
	return m.Worker.Client.Resume(ctx, m.src, false, release)
}

func (m *moveSession) drain(ctx context.Context) error {
	err := m.Worker.Client.Drain(ctx, m.src, m.phase == drainStep)
	if errors.Is(err, surge.ErrDrainPending) {
		m.next = resumeStep
		return nil
	}
	if m.Request.ReturnInstance == "" {
		return m.abortOnError(ctx, err)
	}
	return err
}

func (m *moveSession) abortOnError(ctx context.Context, cause error) error {
	if cause == nil {
		return nil
	}
	return errors.Join(cause, m.advance(ctx, revertStep, cause))
}

func (m *moveSession) capture(ctx context.Context) error {
	if err := m.drain(ctx); err != nil || m.next == resumeStep {
		return err
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	records, skipped, err := m.Worker.Client.SnapshotJobs(ctx, m.src, m.snapshotClaim())
	if err == nil {
		var captured map[string]bool
		if _, captured, err = m.Request.captureJobs(records); err == nil {
			m.snapshot = m.newSnapshot(records, skipped, nil)
			err = scheduleSkipError(captured, skipped)
		}
	}
	return m.abortOnError(ctx, err)
}

func (m *moveSession) newSnapshot(records, skipped []any, export map[string]any) *platformstate.ScheduleTransfer {
	in := m.Request
	return &platformstate.ScheduleTransfer{MigrationID: in.MigrationID, UID: in.UID, Slug: in.Slug, SourceGatewayID: in.From, TargetGatewayID: in.To, SnapshotAt: m.Worker.Now().UnixMilli(), Records: records, Skipped: skipped, NativeExport: export}
}

func (m *moveSession) removeJobs(ctx context.Context) error {
	err := m.Worker.Client.RemoveJobs(ctx, m.src, m.jobIDs)
	if err == nil {
		err = m.Preflight(ctx, m.Request, m.check)
		var busy *storeLockWaitError
		if errors.As(err, &busy) {
			return err // keep this checkpoint while the other move finishes
		}
	}
	return m.abortOnError(ctx, err)
}

func (m *moveSession) flush(ctx context.Context) error {
	attempts, removed := 0, false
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
	err := m.Worker.Client.Flush(ctx, m.src)
	if !errors.Is(err, surge.ErrFlushRejected) {
		return err
	}
	if attempts < 3 {
		return errors.Join(err, m.advance(ctx, flushStep, nil))
	}
	return m.abortOnError(ctx, err)
}

func (m *moveSession) startTarget(ctx context.Context) error {
	return m.Worker.Client.Resume(ctx, m.dst, true, "")
}

func (m *moveSession) verifyTarget(ctx context.Context) error {
	return m.Worker.Client.VerifyDisklessTarget(ctx, m.dst, m.Request.BuilderLease != "")
}

func (m *moveSession) disklessCommit(ctx context.Context) error {
	if !verifiedDisklessCutover(m.Operation) {
		return errDisklessWriter
	}
	if m.Operation.CutoverCommittedAt == nil {
		return m.commit(ctx)
	}
	return nil
}

func (m *moveSession) retirePrior(ctx context.Context) error {
	return m.retirement.retire(ctx, m.VM, m.dst.Pod, m.check, m.Worker.Client.CallSchedulerMigration)
}

func (m *moveSession) restoreJobs(ctx context.Context) error {
	return m.Worker.Client.RestoreJobs(ctx, m.dst, m.Transfer.Records)
}

func (m *moveSession) verifyImport(ctx context.Context) error {
	in := m.Request
	return m.Worker.Client.VerifyTarget(ctx, surge.SurgeUserTransferReq{GatewayID: in.To, MigrationID: in.MigrationID, Slug: in.Slug, TargetPod: m.dst.Pod, SourcePod: m.src.Pod})
}

func (m *moveSession) cleanup(ctx context.Context) error {
	in := m.Request
	if in.ReturnInstance != "" {
		return m.verifyImport(ctx)
	}
	err := m.Worker.Client.Unmount(ctx, m.src.Pod, in.From, in.MigrationID, in.Slug)
	if err == nil && in.ReturnLease != "" {
		m.UnmountedSourcePodUID = m.src.Pod.UID
	}
	return err
}

func (m *moveSession) finalCopy(ctx context.Context) error {
	in := m.Request
	var err error
	// A restart after draining Shared can find the destination asleep.
	// Restore the source before starting a final import in that case.
	awaitingAck := in.BuilderLease != "" && m.Operation.SchedulerHandoff["builderAcknowledgment"] == nil
	if awaitingAck {
		if _, err = checkReplayBoundary(ctx, m.Worker.DB, in); errors.Is(err, ErrWakePending) {
			// advance rechecks the absence of a final import under the claim fence.
			return m.advance(ctx, revertStep, nil)
		} else if err != nil {
			return err
		}
	}
	if err = m.transfer(ctx); err != nil || m.next == verifyDisklessStep || awaitingAck {
		return err
	}
	// The final transfer can outlive an image proof. Recheck the physical
	// replacement and current claim just before committing ownership.
	if m.retirement != nil && m.retirement.ImageID != "" {
		if err = m.retirement.verify(ctx, m.VM, m.dst.Pod); err != nil {
			return err
		}
	}
	if err = m.check(ctx); err != nil {
		return err
	}
	return m.commit(ctx)
}

func (m *moveSession) commit(ctx context.Context) error {
	return CommitSharedCutover(ctx, m.Worker.DB, m.Request, m.Worker.Now().UnixMilli(), m.Operation.Revision)
}

func (m *moveSession) rollback(ctx context.Context) error {
	in := m.Request
	tasks, err := in.rollbackTasks(ctx, m.Worker.DB)
	if err != nil {
		return err
	}
	replaced := m.discardsReplacedTarget()
	for _, mode := range in.transferModes() {
		task := tasks[mode]
		if task == nil {
			continue
		}
		final := mode == "final"
		if task.Status == "running" && (!final || replaced || m.TargetGone) {
			reason := "move rolled back before cutover"
			if m.TargetGone {
				reason = "target gateway has no pod"
			} else if replaced {
				reason = "target pod replaced before cutover"
			}
			if e := m.Worker.Discard(ctx, *task, m.SharedMove.Target, reason); e != nil {
				return e
			}
		} else if final && !replaced && !m.lostDisklessTarget() {
			failedImport := task.Status == "failed" && m.Operation.SchedulerHandoff["builderAcknowledgment"] == nil
			if !failedImport || in.BuilderLease == "" || !(cancelledRevert(m.Operation.Steps) || m.TargetGone) {
				return errors.New("target import still holds state")
			}
		}
	}
	if !m.TargetGone {
		if err = m.Worker.Client.Unmount(ctx, m.dst.Pod, in.To, in.MigrationID, in.Slug); err != nil {
			return err
		}
	}
	prior := stepFromEnd(m.Operation.Steps, 2)
	priorDrainFailed := (prior["name"] == drainStep || prior["name"] == resumeStep) && prior["status"] == "failed"
	// The rights belong to the gateway, so a replaced source pod needs them too.
	if tasks["final"] != nil && m.Assignment.State == "quiescing" && m.RevertStores != nil {
		if err = m.RevertStores(ctx, in, m.check); err != nil {
			return err
		}
	}
	if (m.Assignment.State == "quiescing" || priorDrainFailed) && !m.sourceReplaced() {
		return m.restoreSource(ctx)
	}
	return nil
}

func (sm SharedMove) Run(ctx context.Context, op platformstate.OperationRecord) error {
	if sm.CheckPair == nil || sm.Preflight == nil || sm.Worker.Now == nil || sm.Worker.Client == nil || sm.Worker.DB == nil || sm.Worker.PrepareStores == nil || sm.Worker.Pod.UID == "" || sm.Worker.Pod.Name == "" {
		return errors.New("shared migration dependencies missing")
	}
	if op.NextAttemptAt != nil && *op.NextAttemptAt > sm.Worker.Now().UnixMilli() {
		return nil
	}
	const stepLimit = 14
	for i := 0; ; i++ {
		// After an effect, decide whether to continue and plan the next
		// step from one serializable snapshot. Only entry is caller-pinned.
		var state MoveState
		err := sm.Worker.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.read-move", ReadOnly: true}, func(tx *platformstate.Store) error {
			current, err := tx.Journal.GetOperation(ctx, op.ID)
			if err != nil {
				return err
			}
			if current == nil || i == 0 && current.Revision != op.Revision {
				return errMoveScope
			}
			if i > 0 && (current.Status != "running" || i < stepLimit && current.NextAttemptAt != nil && *current.NextAttemptAt > sm.Worker.Now().UnixMilli()) {
				state = MoveState{}
				return nil
			}
			if i == stepLimit {
				return errors.New("migration step limit reached")
			}
			state, err = ReadMoveState(ctx, tx, current, sm.TargetGone)
			return err
		})
		if err != nil || state.Operation.ID == "" {
			return err
		}
		m := moveSession{SharedMove: sm, MoveState: state}
		phase, run := m.plan()
		if run == nil {
			return errMoveCheckpoint
		}
		started := sm.Worker.Now()
		err = run(ctx)
		status := "done"
		if errors.Is(err, errAwaitingCheckpoint) {
			status = "waiting"
			err = nil
		} else if err != nil {
			status = "failed"
		}
		if sm.OnPhase != nil {
			sm.OnPhase(phase, status, max(int64(0), sm.Worker.Now().Sub(started).Milliseconds()))
		}
		if status != "done" {
			return err
		}
	}
}

func (m *moveSession) sharedPair() bool {
	return m.MoveState.Source.GatewayClass == "shared" && m.MoveState.Target.GatewayClass == "shared"
}

func (m *moveSession) sourceReplaced() bool {
	uid, _ := m.Operation.Output["sourcePodUid"].(string)
	return uid != "" && uid != m.SharedMove.Source.UID
}

func (m *moveSession) reversible() bool {
	op := m.Operation
	uid, _ := op.Output["sourcePodUid"].(string)
	if uid == "" || op.CutoverCommittedAt != nil || op.SchedulerHandoff["forwardRecovery"] != nil || m.MoveState.Source.GatewayClass != "shared" {
		return false
	}
	// A pre-commit final edge always holds a quiescing source.
	return m.MoveState.Target.GatewayClass == "shared" || m.TargetPodBacked && m.Assignment.State == "quiescing" ||
		m.phase != finalStep && m.onlySourceChanged()
}

func (m *moveSession) discardsReplacedTarget() bool {
	_, replaced := m.Operation.Output["replacedTargetEndpoint"]
	// Called only while rolling back. Only an isolated target can be pod-backed.
	return replaced && m.TargetPodBacked
}

func (m *moveSession) reverse(ctx context.Context) error {
	// Non-Builder final copies already carry the forward recovery fence.
	if m.phase == finalStep && !m.lostDisklessTarget() && (m.sourceReplaced() || !m.targetChanged()) {
		final, err := m.Worker.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(m.Request.MigrationID, "final"))
		if err != nil {
			return err
		}
		if final != nil {
			return m.rebindDestination(ctx)
		}
	}
	return m.update(ctx, "migration.reverse-replaced-pod", func(tx *platformstate.Store, _ MoveState) error {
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
		fields := moveProgress(op, now)
		fields["output"] = output
		if m.phase != revertStep {
			fields["steps"] = moveSteps(op, revertStep, now, map[string]any{"error": "gateway pod replaced"})
		}
		return tx.Journal.PatchOperation(ctx, op.ID, fields, runningMoveFence(op))
	})
}

func (m *moveSession) rebindSource(ctx context.Context) error {
	op, in := m.Operation, m.Request
	if m.MoveState.Source.GatewayClass != "shared" {
		return errMoveCheckpoint
	}
	pod := m.SharedMove.Source
	fields := map[string]any{"sourceEndpoint": pod, "reboundSourcePodUid": pod.UID}
	if op.CutoverCommittedAt != nil {
		return m.update(ctx, "migration.rebind-committed-source", func(tx *platformstate.Store, _ MoveState) error {
			return m.recordRebind(ctx, tx, fields)
		})
	}
	if m.phase != finalStep || m.targetChanged() || in.BuilderLease != "" && !m.TargetPodBacked {
		return errMoveCheckpoint
	}
	return m.update(ctx, "migration.rebind-flushed-source", func(tx *platformstate.Store, _ MoveState) error {
		task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
		if err != nil || !completedTask(task, in) {
			return cmp.Or(err, errMoveCheckpoint)
		}
		if in.BuilderLease != "" {
			pod := m.SharedMove.Target.UID
			ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
			if op.Output["targetPodUid"] != pod || !ValidBuilderAck(ack, in, pod, task.AttemptID) {
				return errMoveCheckpoint
			}
		}
		return m.recordRebind(ctx, tx, fields)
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

func (m *moveSession) recordRebind(ctx context.Context, tx *platformstate.Store, changes map[string]any) error {
	op := m.Operation
	output := maps.Clone(op.Output)
	maps.Copy(output, changes)
	output["identity"] = m.identity()
	return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"output": output, "lastProgressAt": m.Worker.Now().UnixMilli()}, runningMoveFence(op))
}

func recordedPod(v any) (surge.SurgePod, error) {
	var pod surge.SurgePod
	raw, err := json.Marshal(v)
	if err != nil {
		return pod, err
	}
	return pod, json.Unmarshal(raw, &pod)
}

// RecoverableTransfer binds a persisted transfer task to the current move and phase.
func (in HandoffRequest) RecoverableTransfer(task *platformstate.MigrationTransferTask, mode string) bool {
	return in.matchesTransfer(task) && task.Mode == mode && (task.Status == "failed" || task.Status == "running")
}

func (m *moveSession) rebindDestination(ctx context.Context) error {
	op, in := m.Operation, m.Request
	if m.onlySourceChanged() {
		return m.rebindSource(ctx)
	}
	if op.CutoverCommittedAt != nil || m.TargetPodBacked {
		return errMoveCheckpoint
	}
	old, err := recordedPod(op.Output["targetEndpoint"])
	current := m.SharedMove.Target
	if err != nil || old.Name == "" || old.UID == "" || current.GatewayContainerID == "" ||
		current.EdgeContainerID == "" || current.Terminating || current.CrashLooping || !current.GatewayContainerRunning {
		return errMoveCheckpoint
	}
	for _, images := range [][2]string{{old.ObservedGatewayImage, current.ObservedGatewayImage}, {old.ObservedEdgeImage, current.ObservedEdgeImage}} {
		before, after := surge.ImmutableImage(images[0]), surge.ImmutableImage(images[1])
		if before == "" || after == "" || in.BuilderLease == "" && before != after {
			return errMoveCheckpoint
		}
	}
	if in.BuilderLease != "" {
		return m.rebindUpgradedBuilderTarget(ctx, old)
	}
	prior := *m
	prior.SharedMove.Target = old
	if m.ProveReplacement == nil || m.phase != finalStep || op.Output["identity"] != prior.identity() ||
		current.Name == "" || current.UID == "" || current.UID == old.UID || !current.Ready ||
		current.GatewayContainerID == old.GatewayContainerID || current.EdgeContainerID == old.EdgeContainerID {
		return errMoveCheckpoint
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	if err := m.ProveReplacement(ctx, m.MoveState, old); err != nil {
		return err
	}
	return m.replaceTarget(ctx, "final", "replacedPodUid", old.UID, nil)
}

func (m *moveSession) rebindUpgradedBuilderTarget(ctx context.Context, old surge.SurgePod) error {
	op, in := m.Operation, m.Request
	// The caller selected an uncommitted, non-pod Builder. readMove
	// already pinned ToRelease to the live isolated target.
	if m.phase == revertStep || m.sourceReplaced() || op.Input["source"] != "builder-activation-lease" ||
		op.SchedulerHandoff["builderAcknowledgment"] != nil || in.ToRelease <= 1 {
		return errMoveCheckpoint
	}
	current := m.SharedMove.Target
	if current.UID != old.UID || op.Output["targetPodUid"] != current.UID ||
		current.Name != old.Name || old.PodIP == "" || current.PodIP == "" {
		return errMoveCheckpoint
	}
	verifyLineage := func(tx *platformstate.Store) error {
		ok, err := m.HasBuilderAncestor(ctx, tx, func(rel *platformstate.GatewayRelease) bool {
			prior := *m
			prior.Request.ToRelease = rel.Release
			prior.SharedMove.Target = old
			return op.Output["identity"] == prior.identity()
		})
		if err == nil && !ok {
			return errMoveCheckpoint
		}
		return err
	}
	if err := verifyLineage(m.Worker.DB); err != nil {
		return err
	}
	return m.replaceTarget(ctx, transferMode[m.phase], "reboundTargetRelease", in.ToRelease, verifyLineage)
}

// HasBuilderAncestor follows at most 16 post-claim rollouts from the pinned
// target. A compatible guest build and the original endpoint identity may
// match different ancestors, but both require the same verified release chain.
func (s MoveState) HasBuilderAncestor(ctx context.Context, tx *platformstate.Store, matches func(*platformstate.GatewayRelease) bool) (bool, error) {
	op, in := s.Operation, s.Request
	claimAt := retirementTime(op.StallPark, "claimStartedAt")
	parkedAt := retirementTime(op.StallPark, "parkedAt")
	resumedAt := retirementTime(op.StallPark, "resumedAt")
	if claimAt <= 0 || claimAt != in.ClaimStartedAt || parkedAt < claimAt || resumedAt < parkedAt {
		return false, nil
	}
	ops, err := tx.Journal.ListOperationsByGateway(ctx, in.To, 50)
	if err != nil {
		return false, err
	}
	// The journal query is scoped to this gateway, and each release is
	// fetched by its composite (gateway, release) primary key.
	for release, depth := in.ToRelease, 0; depth <= 16; depth++ {
		rel, err := tx.Gateways.GetRelease(ctx, in.To, release)
		if err != nil {
			return false, err
		}
		if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
			return false, nil
		}
		if depth > 0 && matches(rel) {
			return true, nil
		}
		if rel.SourceRelease == nil || *rel.SourceRelease < 1 || *rel.SourceRelease >= release {
			return false, nil
		}
		if !slices.ContainsFunc(ops, func(roll platformstate.OperationRecord) bool {
			return roll.Kind == "rollout" &&
				roll.Input["gatewayId"] == in.To && retirementTime(roll.Input, "targetRelease") == int64(release) &&
				roll.CreatedAt >= in.ClaimStartedAt && (depth > 0 ||
				roll.Status == "succeeded" && roll.CompletedAt != nil && roll.CancellationRequestedAt == nil && roll.SupersededBy == nil)
		}) {
			return false, nil
		}
		release = *rel.SourceRelease
	}
	return false, nil
}

// Both kinds of replacement recover any pending copy and require its revision
// to be unchanged when the new endpoint is recorded. A release upgrade must
// additionally prove its lineage again inside the write transaction.
func (m *moveSession) replaceTarget(ctx context.Context, mode, key string, value any, lineage func(*platformstate.Store) error) error {
	in, target := m.Request, m.SharedMove.Target
	read := func(tx *platformstate.Store) (*platformstate.MigrationTransferTask, error) {
		if mode == "" {
			return nil, nil
		}
		return tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
	}
	task, err := read(m.Worker.DB)
	if err != nil {
		return err
	}
	if task != nil && (mode == "final" || !completedTask(task, in)) {
		if !in.RecoverableTransfer(task, mode) || m.Worker.Recover == nil {
			return errMoveCheckpoint
		}
		if err := m.Worker.Recover(ctx, *task, target); err != nil {
			return err
		}
	}
	label := "migration.replace-destination"
	if lineage != nil {
		label = "migration.rebind-upgraded-builder"
	}
	return m.update(ctx, label, func(tx *platformstate.Store, _ MoveState) error {
		if lineage != nil {
			if err := lineage(tx); err != nil {
				return err
			}
		}
		live, err := read(tx)
		// A persisted revision is a non-null bigint. The zero value denotes absence.
		absent := &platformstate.MigrationTransferTask{}
		if err != nil || cmp.Or(task, absent).Revision != cmp.Or(live, absent).Revision {
			return cmp.Or(err, errMoveCheckpoint)
		}
		return m.recordRebind(ctx, tx, map[string]any{"targetEndpoint": target, key: value})
	})
}
