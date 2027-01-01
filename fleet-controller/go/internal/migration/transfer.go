package migration

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type TransferWorker struct {
	operatorRebind *surge.OperatorRebind
	TargetHeld     func() bool
	DB             *platformstate.Store
	Client         *surge.SurgeRuntimeClient
	Pod            platformstate.MigrationTransferLeasePod
	RestartCount   int
	Now            func() time.Time
	Check          func(context.Context, HandoffRequest) error
	Recover        func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error
	Finished       func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error
	PrepareStores  func(context.Context, HandoffRequest, func(context.Context) error) ([]SourceAnchor, error)
}

const transferLease = 3810 * time.Second

func trustedClaim(task *platformstate.MigrationTransferTask, expected platformstate.MigrationTransferTask, now int64) bool {
	// The primary-key lookup pins the task ID, and the schema requires
	// that ID to end in its mode. Normalization still requires the raw migration ID.
	// A running rsync row has an owner, including a reopened Builder attempt.
	return task != nil && task.Kind == expected.Kind && task.Status == "running" &&
		task.MigrationID == expected.MigrationID && task.Attempt == expected.Attempt && task.AttemptID == expected.AttemptID &&
		task.Slug == expected.Slug && task.SourceGatewayID == expected.SourceGatewayID && task.TargetGatewayID == expected.TargetGatewayID &&
		*task.LeaseOwner == *expected.LeaseOwner && task.LeasePod != nil && *task.LeasePod == *expected.LeasePod && task.LeaseRestartCount != nil && *task.LeaseRestartCount == *expected.LeaseRestartCount && task.LeaseExpiresAt != nil && *task.LeaseExpiresAt > now
}

// A fresh copy, a retry and a discard acquire the same lease. Discard
// keeps the previous start time and records its failure under the new claim.
func (w TransferWorker) lease(task *platformstate.MigrationTransferTask, now time.Time) platformstate.MigrationTransferClaim {
	var raw [16]byte
	rand.Read(raw[:])
	raw[6] = (raw[6] & 15) | 0x40
	raw[8] = (raw[8] & 63) | 0x80
	task.Attempt++
	task.AttemptID = fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
	owner := fmt.Sprintf("%s:%d", w.Pod.UID, w.RestartCount)
	expires := now.Add(transferLease).UnixMilli()
	task.LeaseOwner, task.LeasePod, task.LeaseRestartCount, task.LeaseExpiresAt = &owner, &w.Pod, &w.RestartCount, &expires
	task.UpdatedAt = now.UnixMilli()
	return platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: owner}
}

func (w TransferWorker) Discard(ctx context.Context, prior platformstate.MigrationTransferTask, target surge.SurgePod, reason string) error {
	if w.Recover == nil || prior.Status != "running" || prior.Attempt < 1 || prior.AttemptID == "" || prior.Revision == "" {
		return errors.New("prior transfer cannot be reclaimed")
	}
	if err := w.Recover(ctx, prior, target); err != nil {
		return err
	}
	claim := w.lease(&prior, w.Now())
	if err := w.DB.MigrationTasks.Claim(ctx, prior, prior.Revision, false); err != nil {
		return err
	}
	return w.DB.MigrationTasks.Finish(ctx, prior.ID, claim, prior.UpdatedAt, &reason)
}

func verifiesImport(in HandoffRequest) bool {
	return in.BuilderLease == "" && in.ReturnInstance == "" && !in.Diskless
}

func (w TransferWorker) Run(ctx context.Context, in HandoffRequest, source, target surge.SurgePod, mode string) (err error) {
	modes := in.transferModes()
	index := slices.Index(modes, mode)
	if w.Client == nil || w.DB == nil || w.Now == nil || w.Pod.UID == "" || w.Pod.Name == "" || w.RestartCount < 0 || w.Check == nil || w.PrepareStores == nil ||
		index < 0 || in.OperationID == "" || in.MigrationID != "mig-"+in.OperationID || in.From == in.To || in.UID == "" || in.Epoch < 0 || len(in.Anchors) == 0 || in.ClaimStartedAt < 1 {
		return errors.New("missing transfer authority")
	}
	if err := w.Check(ctx, in); err != nil {
		return err
	}
	start := w.Now()
	task := platformstate.MigrationTransferTask{
		ID: platformstate.MigrationTransferTaskID(in.MigrationID, mode), Kind: "gateway-rsync-transfer", MigrationID: in.MigrationID, Slug: in.Slug,
		Mode: mode, SourceGatewayID: in.From, TargetGatewayID: in.To, Status: "running",
		CreatedAt: start.UnixMilli(), StartedAt: start.UnixMilli(),
	}
	prior, err := w.DB.MigrationTasks.Get(ctx, task.ID)
	if err != nil {
		return err
	}
	// A persisted task always has a non-null bigint revision. Empty denotes absence.
	revision := ""
	if prior != nil {
		if w.Recover == nil || !in.RecoverableTransfer(prior, mode) {
			return errors.New("prior transfer cannot be reclaimed")
		}
		if err := w.Recover(ctx, *prior, target); err != nil {
			return err
		}
		if mode == "final" && in.BuilderLease != "" && w.Finished != nil {
			if err := w.Finished(ctx, *prior, target); err != nil {
				return err
			}
		}
		revision = prior.Revision
		task.CreatedAt = prior.CreatedAt
		task.Attempt = prior.Attempt
	}
	claim := w.lease(&task, start)
	err = w.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration-transfer.claim"}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, in.OperationID)
		if err != nil {
			return err
		}
		if op == nil || op.Kind != "migrate-user" || !in.matchesClaim(op) || op.CancellationRequestedAt != nil || RollingBack(*op) {
			return errors.New("migration claim changed")
		}
		if index > 0 {
			previous, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, modes[index-1]))
			if err != nil {
				return err
			}
			if !completedTask(previous, in) {
				return errors.New("previous transfer not synchronized")
			}
		}
		// Claim atomically requires absence or the exact recovered revision.
		return tx.MigrationTasks.Claim(ctx, task, revision, prior == nil)
	})
	if err != nil {
		return err
	}
	fail := func(ctx context.Context, cause error, reason string) error {
		return errors.Join(cause, w.DB.MigrationTasks.Finish(ctx, task.ID, claim, w.Now().UnixMilli(), &reason))
	}
	defer func() {
		if err == nil || ctx.Err() == nil {
			return
		}
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = fail(release, err, "controller stopped during transfer")
	}()
	check := func(ctx context.Context) error {
		if err := w.Check(ctx, in); err != nil {
			return err
		}
		live, err := w.DB.MigrationTasks.Get(ctx, task.ID)
		if err != nil {
			return err
		}
		if !trustedClaim(live, task, w.Now().UnixMilli()) {
			return errors.New("transfer lease lost")
		}
		return ctx.Err()
	}
	release := func(cause error) error {
		if ctx.Err() != nil || mode == "final" && (in.BuilderLease != "" || in.ReturnInstance != "") {
			return cause
		}
		return fail(ctx, cause, "transfer lost migration authority")
	}
	if prior != nil {
		if err := check(ctx); err != nil {
			return release(err)
		}
		if err := w.Recover(ctx, *prior, target); err != nil {
			return fail(ctx, err, "target import scope changed")
		}
	}
	request := surge.SurgeUserTransferReq{GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID, SourcePod: source, TargetPod: target}
	attempt := surge.TransferAttempt{SourceGatewayID: in.From, Claim: claim, PrepareStores: func(ctx context.Context) error {
		installed, err := w.PrepareStores(ctx, in, check)
		if err != nil {
			return err
		}
		if !slices.Equal(installed, in.Anchors) {
			return errors.New("installed PostgreSQL anchor mismatch")
		}
		return check(ctx)
	}}
	var ack map[string]any
	if in.BuilderLease != "" {
		attempt.PreserveSource = true
		attempt.OperatorRebind = w.operatorRebind
		attempt.TargetHeld = mode == "final" && w.operatorRebind == nil && w.TargetHeld != nil && w.TargetHeld()
		attempt.BuilderAck = func(receipt map[string]any) error {
			if !ValidBuilderAck(receipt, in, target.UID, claim.AttemptID) {
				return errors.New("builder handoff did not match the active claim")
			}
			ack = receipt
			return nil
		}
	}
	err = w.Client.TransferAcross(ctx, request, mode, attempt, check)
	// Diskless returns journal their own verification before the cutover transaction.
	if err == nil && mode == "final" && verifiesImport(in) {
		if err = check(ctx); err == nil {
			err = w.Client.VerifyTarget(ctx, request)
		}
	}
	if lost := check(ctx); lost != nil {
		return release(errors.Join(err, lost))
	}
	if err != nil {
		return fail(ctx, err, "transfer did not complete")
	}
	finish := func(tx *platformstate.Store) error {
		return tx.MigrationTasks.Finish(ctx, task.ID, claim, w.Now().UnixMilli(), nil)
	}
	if ack != nil {
		return in.CommitBuilderAck(ctx, w.DB, target.UID, ack, false, finish)
	}
	return finish(w.DB)
}

// CommitBuilderAck finishes the transfer and journals its validated receipt
// atomically. Recovery must also rule out rollback before reopening a task.
func (in HandoffRequest) CommitBuilderAck(ctx context.Context, db *platformstate.Store, pod string, ack map[string]any, recovering bool, finish func(*platformstate.Store) error) error {
	label := "migration.builder-ack"
	if recovering {
		label = "migration.recover-builder-ack"
	}
	return db.Transaction(ctx, platformstate.TransactionOptions{Label: label}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, in.OperationID)
		if err != nil {
			return err
		}
		if op == nil || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.Status != "running" || op.CutoverCommittedAt != nil ||
			op.SchedulerHandoff["builderAcknowledgment"] != nil || op.Output["targetPodUid"] != pod {
			return errors.New("builder claim changed")
		}
		s, err := ReadMoveState(ctx, tx, op, false)
		if err != nil {
			return err
		}
		if recovering && RollingBack(*op) {
			return errors.New("builder claim changed")
		}
		if s.Request.BuilderLease != in.BuilderLease || s.Request.Epoch != in.Epoch || s.Assignment.State != "quiescing" {
			return errors.New("builder custody changed")
		}
		if err := finish(tx); err != nil {
			return err
		}
		handoff := maps.Clone(op.SchedulerHandoff)
		handoff["builderAcknowledgment"] = ack
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": handoff}, runningMoveFence(*op))
	})
}

var systemConfigCommit = regexp.MustCompile("^[0-9a-f]{40,64}$")

// ValidBuilderAck binds a Builder's import receipt to the exact move, pod and final attempt.
func ValidBuilderAck(ack map[string]any, in HandoffRequest, pod, attempt string) bool {
	commit, _ := ack["systemConfigCommit"].(string)
	return pod != "" && attempt != "" && ack["migrationId"] == in.MigrationID && ack["slug"] == in.Slug && ack["uid"] == in.UID && ack["gatewayId"] == in.To && ack["sourceGatewayId"] == in.From && ack["sourceEpoch"] == float64(in.Epoch) && ack["claimStartedAt"] == float64(in.ClaimStartedAt) && ack["targetPodUid"] == pod && ack["transferAttemptId"] == attempt && systemConfigCommit.MatchString(commit)
}

// VerifyBuilderDelivery binds a terminal process report to the same final
// transfer attempt and custody receipt required at ownership cutover.
func VerifyBuilderDelivery(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, in HandoffRequest, pod string) error {
	if op.ID != in.OperationID || in.MigrationID != "mig-"+op.ID || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.Output["targetPodUid"] != pod || in.BuilderLease == "" {
		return errors.New("builder delivery scope changed")
	}
	task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
	if err != nil {
		return err
	}
	ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
	if !completedTask(task, in) || !ValidBuilderAck(ack, in, pod, task.AttemptID) {
		return errors.New("builder final delivery is not acknowledged")
	}
	return nil
}

// VerifyPreviousBuilderDelivery is only for an isolated source being
// returned after activation or a durable rebuild. A later move for the same user cannot
// reuse an earlier terminal, even if it returns to the same guest.
func VerifyPreviousBuilderDelivery(ctx context.Context, tx *platformstate.Store, s MoveState, pod, terminal string) error {
	id, ok := strings.CutPrefix(terminal, "mig-")
	if s.Assignment.State != "serving" || !ok || id == "" || len(id) > 200 {
		return errors.New("activation receipt does not own this serving assignment")
	}
	op, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	return verifyBuilderAssignment(ctx, tx, s, op, pod, terminal)
}

// The caller verifies either a serving assignment or the same assignment
// quiesced under the current store handoff claim.
func verifyBuilderAssignment(ctx context.Context, tx *platformstate.Store, s MoveState, op *platformstate.OperationRecord, pod, terminal string) error {
	deny := errors.New("activation receipt does not own this serving assignment")
	a, lease := s.Assignment, s.Source.Allocation
	if lease == nil || s.Request.ReturnLease == "" || lease.LeaseID != s.Request.ReturnLease ||
		a.Source != "migrate-user" || a.GatewayID != s.Request.From || a.Epoch < 1 || s.User.Gateway == nil ||
		s.User.Gateway.GatewayAssignedAt == nil {
		return deny
	}
	if op == nil || terminal != "mig-"+op.ID || op.Kind != "migrate-user" || op.Status != "succeeded" || op.SupersededBy != nil || op.CancellationRequestedAt != nil ||
		op.StartedAt == nil || *op.StartedAt <= 0 || *op.StartedAt > a.CreatedAt ||
		op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != *s.User.Gateway.GatewayAssignedAt || *op.CutoverCommittedAt < a.CreatedAt ||
		op.CompletedAt == nil || *op.CompletedAt < *op.CutoverCommittedAt ||
		op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || *op.SchedulerHandoffReleasedAt != *op.CompletedAt ||
		op.Input["uid"] != a.UID || op.Input["userSlug"] != a.Slug || op.Input["toGatewayId"] != a.GatewayID {
		return deny
	}
	from, _ := op.Input["fromGatewayId"].(string)
	if from == "" || from == a.GatewayID {
		return deny
	}
	operator := strings.HasPrefix(lease.LeaseID, "operator-")
	if operator && s.User.OpenClaw.ManagedBy != "operator" {
		return deny
	}
	if op.Input["durableRebuild"] == true {
		if !rebuiltBuilderDelivery(s, op, pod, from, terminal) {
			return deny
		}
		transfer, err := tx.ScheduleTransfers.Get(ctx, a.UID, terminal)
		if err != nil {
			return err
		}
		if transfer == nil || transfer.Slug != a.Slug || transfer.SourceGatewayID != from || transfer.TargetGatewayID != a.GatewayID ||
			transfer.RestoredTo != a.GatewayID || transfer.RestoredAt != *op.CompletedAt || retirementObject(transfer.NativeExport, "snapshot")["operationId"] != terminal {
			return deny
		}
		return nil
	}
	if op.RolledBack == nil || *op.RolledBack || *op.CutoverCommittedAt != a.CreatedAt || op.Output["sharedMoveVersion"] != "1" {
		return deny
	}
	if operator {
		if op.Input["source"] != "operator-isolated-gateway" {
			return deny
		}
	} else if op.ID != fmt.Sprintf("builder-activate-%s-g%d", a.GatewayID, lease.Generation) || op.Input["source"] != "builder-activation-lease" {
		return deny
	}
	prior := HandoffRequest{OperationID: op.ID, MigrationID: terminal, From: from, To: a.GatewayID, BuilderLease: lease.LeaseID, ClaimStartedAt: *op.StartedAt, UID: a.UID, Slug: a.Slug, Epoch: a.Epoch - 1}
	return VerifyBuilderDelivery(ctx, tx, *op, prior, pod)
}
