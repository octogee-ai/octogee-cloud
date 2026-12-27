package loops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

// SuspendedWriterStep records that a suspension stopped the owner's computer
// instead of unmounting them from a running gateway.
const SuspendedWriterStep = "suspend-checkpointed-guest"

const ReapedOperationErrorPrefix = "reaped: "

func IsReapedOperationError(msg string) bool {
	return strings.HasPrefix(msg, ReapedOperationErrorPrefix)
}

func retainsJournalClaim(op platformstate.OperationRecord) bool {
	switch op.Kind {
	case "suspend-user", "erase-user":
		// The Go worker keeps its claim across ticks. Requeueing would change
		// startedAt, which is also part of the shared store cleanup receipt.
		// The worker revalidates the deletion job and owner on every attempt.
		uid, _ := op.Input["uid"].(string)
		deletionID, _ := op.Input["deletionId"].(string)
		if op.StartedAt == nil || *op.StartedAt <= 0 || op.FirstStartedAt == nil || *op.FirstStartedAt != *op.StartedAt ||
			op.LastProgressAt == nil || *op.LastProgressAt < *op.StartedAt || op.CompletedAt != nil ||
			strings.TrimSpace(uid) == "" || op.InputUID == nil || *op.InputUID != uid || strings.TrimSpace(deletionID) == "" ||
			op.CancellationRequestedAt != nil || op.CancelledByDeletionID != nil || op.SupersededBy != nil || op.StallPark != nil {
			return false
		}
		if len(op.Steps) == 0 {
			return true
		}
		step, _ := op.Steps[0].(map[string]any)
		return op.Kind == "suspend-user" && len(op.Steps) == 1 && (step["name"] == "unmount-gateway" || step["name"] == SuspendedWriterStep) && step["status"] == "done"
	case "add-gateway", "rollout", "retire-gateway":
		// The worker polls running rows directly. Preserve the original claim
		// and resource locks through leadership changes, including retirement
		// between Helm uninstall and the final ownership check.
		return true
	case "gateway-vm":
		switch op.Input["action"] {
		case "start", "stop", "replace", "archive", "release-home-backup":
			return true
		}
	case "prewarm-gateway":
		return !canRearmPrewarm(op)
	case "migrate-user":
		// A started move may already have held a scheduler or detached a
		// store. Never fail/requeue it without the matching recovery protocol.
		// The worker only dispatches journal versions it understands.
		return true
	case "restart-gateway":
		return true // Process restarts observe the existing dispatch on takeover.
	}
	return false
}

// The only prewarm that can re-enter the initial claim is a retained
// guest request without any side effect receipt. The pending worker also
// requires the original parked owner, suspended VM and disk proofs.
func canRearmPrewarm(op platformstate.OperationRecord) bool {
	return op.Kind == "prewarm-gateway" && op.Input["mode"] == "guest-release" &&
		(op.Input["sourceSha"] != nil || op.Input["operatorMove"] != nil) &&
		op.Output == nil && len(op.Steps) == 0 && op.SupersededBy == nil &&
		op.CancellationRequestedAt == nil && op.CancelledByDeletionID == nil && op.CompletedAt == nil && op.StallPark == nil
}

func OperationNeedsDurableRestartResume(op platformstate.OperationRecord) bool {
	if op.Status != "running" {
		return false
	}
	if retainsJournalClaim(op) {
		return true
	}
	return canRearmPrewarm(op) || op.SourceTransferExecution != nil
}

const DefaultStalenessMs = int64(15 * 60_000)

func exemptFromStallBound(op platformstate.OperationRecord) bool {
	switch op.Kind {
	case "migrate-user", "suspend-user", "erase-user", "prewarm-gateway":
		return true
	case "restart-gateway":
		return op.Input["restoreRecovery"] != nil || op.Input["sourceRecovery"] != nil
	case "gateway-vm":
		switch op.Input["action"] {
		case "archive":
			origin, actor := valueOf(op.Origin), valueOf(op.CreatedBy)
			return origin == "operator" || origin == "automatic" && actor == "glm-controller-return-home-archive"
		case "release-home-backup":
			return valueOf(op.Origin) == "automatic"
		}
	}
	return op.SchedulerHandoff["forwardRecovery"] != nil || sourceTransferBlocksRelease(op.SourceTransferExecution)
}

func sourceTransferBlocksRelease(record map[string]any) bool {
	return record != nil && (record["targetCleanup"] == "pending" || record["status"] != "transferred" && record["status"] != "failed")
}

func valueOf(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func StallBoundApplies(op platformstate.OperationRecord) bool {
	return op.Status == "running" && !exemptFromStallBound(op)
}

func ShouldReapOperation(op platformstate.OperationRecord, nowMs, baseStalenessMs int64) (bool, int64) {
	if !StallBoundApplies(op) {
		return false, 0
	}
	var anchor int64
	if op.LastProgressAt != nil && *op.LastProgressAt > anchor {
		anchor = *op.LastProgressAt
	}
	if op.StartedAt != nil && *op.StartedAt > anchor {
		anchor = *op.StartedAt
	}
	if op.CreatedAt > anchor {
		anchor = op.CreatedAt
	}
	if anchor <= 0 {
		return false, 0
	}
	if baseStalenessMs <= 0 {
		baseStalenessMs = DefaultStalenessMs
	}
	age := nowMs - anchor
	return age >= baseStalenessMs, age
}

type ReaperDeps struct {
	Store         *platformstate.Store
	Now           func() time.Time
	StalenessMs   int64
	Logger        *servicelogger.Logger
	SkipOperation func(id string) bool
}

type ReaperResult struct {
	Scanned int
	Reaped  int
}

func RunStuckOpReaperTick(ctx context.Context, deps ReaperDeps) (ReaperResult, error) {
	if deps.Store == nil {
		return ReaperResult{}, errors.New("RunStuckOpReaperTick requires platform state store")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	running, err := deps.Store.Journal.ListOperationsByStatus(ctx, []string{"running"})
	if err != nil {
		return ReaperResult{}, err
	}
	nowMs := nowFn().UnixMilli()
	res := ReaperResult{Scanned: len(running)}
	for _, op := range running {
		if deps.SkipOperation != nil && deps.SkipOperation(op.ID) {
			continue
		}
		stuck, ageMs := ShouldReapOperation(op, nowMs, deps.StalenessMs)
		if !stuck {
			continue
		}
		reaped, err := reapOperation(ctx, deps.Store, op, nowMs, deps.StalenessMs)
		if err != nil {
			return res, err
		}
		if !reaped {
			continue
		}
		res.Reaped++
		if deps.Logger != nil {
			deps.Logger.Warn("reaped stuck operation", servicelogger.Fields{"operationId": op.ID, "kind": op.Kind, "ageMs": ageMs})
		}
	}
	return res, nil
}

func reapOperation(ctx context.Context, store *platformstate.Store, listed platformstate.OperationRecord, nowMs, stalenessMs int64) (bool, error) {
	reaped := false
	err := store.Transaction(ctx, platformstate.TransactionOptions{Label: "stuck-op-reaper.reap"}, func(tx *platformstate.Store) error {
		reaped = false
		op, err := tx.Journal.GetOperation(ctx, listed.ID)
		if err != nil || op == nil || op.Revision != listed.Revision {
			return err
		}
		stuck, ageMs := ShouldReapOperation(*op, nowMs, stalenessMs)
		if !stuck {
			return nil
		}
		if op.Kind == "restart-gateway" {
			if err := releaseProcessRestartFence(ctx, tx, *op); err != nil {
				return err
			}
		}
		err = tx.Journal.PatchOperation(ctx, op.ID, map[string]any{
			"status":      "failed",
			"completedAt": nowMs,
			"error":       fmt.Sprintf("%sstalled in running state for %d minutes without progress", ReapedOperationErrorPrefix, ageMs/60_000),
		}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
		reaped = err == nil
		return err
	})
	var stale *platformstate.FenceMismatchError
	if errors.As(err, &stale) {
		return false, nil
	}
	return reaped, err
}

func releaseProcessRestartFence(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord) error {
	id, _ := op.Input["gatewayId"].(string)
	if id == "" {
		return nil
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil {
		return err
	}
	f := root.RuntimeRestartFence
	if f == nil || f["kind"] != "process" || f["attemptId"] != op.ID {
		return nil
	}
	return tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, id, f, nil)
}
