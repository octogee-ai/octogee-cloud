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
	return task != nil && task.ID == expected.ID && task.Kind == expected.Kind && task.Status == "running" &&
		task.MigrationID == expected.MigrationID && task.Mode == expected.Mode && task.Attempt == expected.Attempt && task.AttemptID == expected.AttemptID &&
		task.Slug == expected.Slug && task.SourceGatewayID == expected.SourceGatewayID && task.TargetGatewayID == expected.TargetGatewayID &&
		task.LeaseOwner != nil && *task.LeaseOwner == *expected.LeaseOwner && task.LeasePod != nil && *task.LeasePod == *expected.LeasePod && task.LeaseRestartCount != nil && *task.LeaseRestartCount == *expected.LeaseRestartCount && task.LeaseExpiresAt != nil && *task.LeaseExpiresAt > now
}

func newAttemptID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 15) | 0x40
	raw[8] = (raw[8] & 63) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:]), nil
}

func (w TransferWorker) Discard(ctx context.Context, prior platformstate.MigrationTransferTask, target surge.SurgePod, reason string) error {
	if w.Recover == nil || prior.Status != "running" || prior.Attempt < 1 || prior.AttemptID == "" || prior.Revision == "" {
		return errors.New("prior transfer cannot be reclaimed")
	}
	if err := w.Recover(ctx, prior, target); err != nil {
		return err
	}
	attemptID, err := newAttemptID()
	if err != nil {
		return err
	}
	workerID := fmt.Sprintf("%s:%d", w.Pod.UID, w.RestartCount)
	now := w.Now()
	expires := now.Add(transferLease).UnixMilli()
	claim := platformstate.MigrationTransferClaim{Attempt: prior.Attempt + 1, AttemptID: attemptID, LeaseOwner: workerID}
	task := prior
	task.Attempt, task.AttemptID, task.LeaseOwner, task.LeasePod, task.LeaseRestartCount, task.LeaseExpiresAt, task.UpdatedAt = claim.Attempt, attemptID, &workerID, &w.Pod, &w.RestartCount, &expires, now.UnixMilli()
	if err := w.DB.MigrationTasks.Claim(ctx, task, prior.Revision, false); err != nil {
		return err
	}
	return w.DB.MigrationTasks.Finish(ctx, task.ID, claim, now.UnixMilli(), &reason)
}

func verifiesImport(in HandoffRequest) bool {
	return in.BuilderLease == "" && in.ReturnInstance == "" && !in.Diskless
}

func (w TransferWorker) Run(ctx context.Context, in HandoffRequest, source, target surge.SurgePod, mode string) (err error) {
	if w.Client == nil || w.DB == nil || w.Now == nil || w.Pod.UID == "" || w.Pod.Name == "" || w.RestartCount < 0 || w.Check == nil || w.PrepareStores == nil ||
		(mode != "keys" && mode != "pre" && mode != "final") || in.OperationID == "" || in.MigrationID != "mig-"+in.OperationID || in.From == in.To || in.UID == "" || in.Epoch < 0 || len(in.Anchors) == 0 || in.ClaimStartedAt < 1 {
		return errors.New("missing transfer authority")
	}
	if err := w.Check(ctx, in); err != nil {
		return err
	}
	start := w.Now()
	expires := start.Add(transferLease).UnixMilli()
	workerID := fmt.Sprintf("%s:%d", w.Pod.UID, w.RestartCount)
	attemptID, err := newAttemptID()
	if err != nil {
		return err
	}
	claim := platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: attemptID, LeaseOwner: workerID}
	task := platformstate.MigrationTransferTask{
		ID: platformstate.MigrationTransferTaskID(in.MigrationID, mode), Kind: "gateway-rsync-transfer", MigrationID: in.MigrationID, Slug: in.Slug,
		Mode: mode, SourceGatewayID: in.From, TargetGatewayID: in.To, Status: "running", Attempt: claim.Attempt, AttemptID: claim.AttemptID, LeaseOwner: &workerID, LeasePod: &w.Pod, LeaseRestartCount: &w.RestartCount, LeaseExpiresAt: &expires,
		CreatedAt: start.UnixMilli(), UpdatedAt: start.UnixMilli(), StartedAt: start.UnixMilli(),
	}
	prior, err := w.DB.MigrationTasks.Get(ctx, task.ID)
	if err != nil {
		return err
	}
	revision := ""
	if prior != nil {
		if w.Recover == nil || prior.Kind != task.Kind || prior.ID != task.ID || prior.Status != "running" && prior.Status != "failed" || prior.Attempt < 1 || prior.AttemptID == "" || prior.Slug != in.Slug || prior.MigrationID != in.MigrationID || prior.Mode != mode || prior.SourceGatewayID != in.From || prior.TargetGatewayID != in.To || prior.StartedAt < in.ClaimStartedAt || prior.Revision == "" {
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
		task.Attempt = prior.Attempt + 1
		claim.Attempt = task.Attempt
	}
	err = w.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration-transfer.claim"}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, in.OperationID)
		if err != nil {
			return err
		}
		if op == nil || op.Kind != "migrate-user" || op.Status != "running" || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.CancellationRequestedAt != nil || RollingBack(*op) || op.CutoverCommittedAt != nil || op.Input["uid"] != in.UID || op.Input["userSlug"] != in.Slug || op.Input["fromGatewayId"] != in.From || op.Input["toGatewayId"] != in.To {
			return errors.New("migration claim changed")
		}
		existing, err := tx.MigrationTasks.Get(ctx, task.ID)
		if err != nil {
			return err
		}
		if existing == nil && prior != nil || existing != nil && (prior == nil || existing.Revision != revision) {
			return errors.New("prior transfer requires recovery")
		}
		if mode != "keys" {
			previous := "keys"
			if mode == "final" && in.ReturnInstance == "" {
				previous = "pre"
			}
			keys, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, previous))
			if err != nil {
				return err
			}
			if keys == nil || keys.Status != "succeeded" || keys.MigrationID != in.MigrationID || keys.Mode != previous || keys.StartedAt < in.ClaimStartedAt || keys.CompletedAt == nil || keys.Error != nil || keys.Slug != in.Slug || keys.SourceGatewayID != in.From || keys.TargetGatewayID != in.To {
				return errors.New("previous transfer not synchronized")
			}
		}
		return tx.MigrationTasks.Claim(ctx, task, revision, prior == nil)
	})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil || ctx.Err() == nil {
			return
		}
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		reason := "controller stopped during transfer"
		err = errors.Join(err, w.DB.MigrationTasks.Finish(release, task.ID, claim, w.Now().UnixMilli(), &reason))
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
		reason := "transfer lost migration authority"
		return errors.Join(cause, w.DB.MigrationTasks.Finish(ctx, task.ID, claim, w.Now().UnixMilli(), &reason))
	}
	if prior != nil {
		if err := check(ctx); err != nil {
			return release(err)
		}
		if err := w.Recover(ctx, *prior, target); err != nil {
			failure := "target import scope changed"
			return errors.Join(err, w.DB.MigrationTasks.Finish(ctx, task.ID, claim, w.Now().UnixMilli(), &failure))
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
			if !validBuilderAck(receipt, in, target.UID, claim.AttemptID) {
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
	if err == nil && ack != nil {
		return w.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.builder-ack"}, func(tx *platformstate.Store) error {
			op, e := tx.Journal.GetOperation(ctx, in.OperationID)
			if e != nil {
				return e
			}
			if op == nil || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.Status != "running" || op.CutoverCommittedAt != nil || op.SchedulerHandoff == nil || op.SchedulerHandoff["builderAcknowledgment"] != nil || op.Output["targetPodUid"] != target.UID {
				return errors.New("builder claim changed")
			}
			s, e := ReadMove(ctx, tx, *op)
			if e != nil {
				return e
			}
			if s.Request.BuilderLease != in.BuilderLease || s.Request.Epoch != in.Epoch || s.Assignment.State != "quiescing" {
				return errors.New("builder custody changed")
			}
			handoff := maps.Clone(op.SchedulerHandoff)
			handoff["builderAcknowledgment"] = ack
			if err := tx.MigrationTasks.Finish(ctx, task.ID, claim, w.Now().UnixMilli(), nil); err != nil {
				return err
			}
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": handoff}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
		})
	}
	var failure *string
	if err != nil {
		reason := "transfer did not complete"
		failure = &reason
	}
	return errors.Join(err, w.DB.MigrationTasks.Finish(ctx, task.ID, claim, w.Now().UnixMilli(), failure))
}

var systemConfigCommit = regexp.MustCompile("^[0-9a-f]{40,64}$")

func validBuilderAck(ack map[string]any, in HandoffRequest, pod, attempt string) bool {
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
	if !completedTask(task, in) || !validBuilderAck(ack, in, pod, task.AttemptID) {
		return errors.New("builder final delivery is not acknowledged")
	}
	return nil
}

// VerifyPreviousBuilderDelivery is only for an isolated source being
// returned directly after activation. A later move for the same user cannot
// reuse an earlier terminal, even if it returns to the same guest.
func VerifyPreviousBuilderDelivery(ctx context.Context, tx *platformstate.Store, s MoveState, pod, terminal string) error {
	deny := errors.New("activation receipt does not own this serving assignment")
	id, ok := strings.CutPrefix(terminal, "mig-")
	a, lease := s.Assignment, s.Source.Allocation
	if !ok || id == "" || len(id) > 200 || lease == nil || s.Request.ReturnLease == "" || lease.LeaseID != s.Request.ReturnLease ||
		a.Source != "migrate-user" || a.State != "serving" || a.GatewayID != s.Request.From || a.Epoch < 1 || s.User.Gateway == nil ||
		s.User.Gateway.GatewayAssignedAt == nil || *s.User.Gateway.GatewayAssignedAt != a.CreatedAt {
		return deny
	}
	op, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || op.SupersededBy != nil || op.CancellationRequestedAt != nil ||
		op.RolledBack == nil || *op.RolledBack || op.StartedAt == nil || *op.StartedAt <= 0 || *op.StartedAt > a.CreatedAt ||
		op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != a.CreatedAt || op.CompletedAt == nil || *op.CompletedAt < a.CreatedAt ||
		op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || *op.SchedulerHandoffReleasedAt != *op.CompletedAt ||
		op.Input["uid"] != a.UID || op.Input["userSlug"] != a.Slug || op.Input["toGatewayId"] != a.GatewayID || op.Output["sharedMoveVersion"] != "1" {
		return deny
	}
	if strings.HasPrefix(lease.LeaseID, "operator-") {
		if op.Input["source"] != "operator-isolated-gateway" || s.User.OpenClaw.ManagedBy != "operator" {
			return deny
		}
	} else if op.ID != fmt.Sprintf("builder-activate-%s-g%d", a.GatewayID, lease.Generation) || op.Input["source"] != "builder-activation-lease" {
		return deny
	}
	from, _ := op.Input["fromGatewayId"].(string)
	if from == "" || from == a.GatewayID {
		return deny
	}
	prior := HandoffRequest{OperationID: id, MigrationID: terminal, From: from, To: a.GatewayID, BuilderLease: lease.LeaseID, ClaimStartedAt: *op.StartedAt, UID: a.UID, Slug: a.Slug, Epoch: a.Epoch - 1}
	return VerifyBuilderDelivery(ctx, tx, *op, prior, pod)
}
