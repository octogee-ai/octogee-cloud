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

const (
	ReapedOperationErrorPrefix = "reaped: "
	MigrationTransferLeaseMs   = int64(3*(330_000) + 1_650_000 + 120_000)
)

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
		return op.Kind == "suspend-user" && len(op.Steps) == 1 && step["name"] == "unmount-gateway" && step["status"] == "done"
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
		return op.Input["sourceRecovery"] != nil || op.Input["restoreRecovery"] != nil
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

func OperationStalenessBudget(op platformstate.OperationRecord, baseStalenessMs int64) int64 {
	if baseStalenessMs <= 0 {
		baseStalenessMs = (15 * time.Minute).Milliseconds()
	}
	if op.Kind == "migrate-user" && len(op.Steps) > 0 {
		last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
		if last != nil && last["name"] == "final-sync-state" && last["status"] == "running" {
			if MigrationTransferLeaseMs+60_000 > baseStalenessMs {
				return MigrationTransferLeaseMs + 60_000
			}
		}
	}
	return baseStalenessMs
}

func ShouldReapOperation(op platformstate.OperationRecord, nowMs, baseStalenessMs int64) (bool, int64) {
	if op.Status != "running" || OperationNeedsDurableRestartResume(op) {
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
	age := nowMs - anchor
	budget := OperationStalenessBudget(op, baseStalenessMs)
	if age >= budget {
		return true, age
	}
	return false, age
}

type ReaperDeps struct {
	Store       *platformstate.Store
	Now         func() time.Time
	StalenessMs int64
	Logger      *servicelogger.Logger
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
		stuck, ageMs := ShouldReapOperation(op, nowMs, deps.StalenessMs)
		if !stuck {
			continue
		}
		errMsg := fmt.Sprintf("%sstalled in running state for %d minutes without progress", ReapedOperationErrorPrefix, ageMs/60_000)
		patchErr := deps.Store.Journal.PatchOperation(ctx, op.ID, map[string]any{
			"status":      "failed",
			"completedAt": nowMs,
			"error":       errMsg,
		}, &platformstate.OperationFence{
			Revision:     op.Revision,
			Statuses:     []string{"running"},
			HasStartedAt: true,
			StartedAt:    op.StartedAt,
		})
		if patchErr != nil {
			if strings.Contains(strings.ToLower(patchErr.Error()), "fence") {
				continue
			}
			return res, patchErr
		}
		res.Reaped++
		if deps.Logger != nil {
			deps.Logger.Warn("reaped stuck operation", servicelogger.Fields{"operationId": op.ID, "kind": op.Kind, "ageMs": ageMs})
		}
	}
	return res, nil
}
