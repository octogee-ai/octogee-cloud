package loops

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

type OrphanedOpAction string

const (
	OrphanActionResume    DurableResumeFlag = iota
	OrphanActionResumeStr                   = "resume"
	OrphanActionFailStr                     = "fail"
	OrphanActionSkipStr                     = "skip"
)

type DurableResumeFlag int

func ClassifyOrphanedOperation(op platformstate.OperationRecord, controllerStartedAtMs int64) string {
	if op.Status != "running" {
		return OrphanActionSkipStr
	}
	if op.Kind == "prewarm-gateway" && op.Output["retainedVersion"] == "1" {
		return OrphanActionSkipStr
	}
	if op.Kind == "migrate-user" && op.Output["sharedMoveVersion"] == "1" && op.SchedulerHandoff != nil {
		return OrphanActionSkipStr
	}
	if OperationNeedsDurableRestartResume(op) {
		return OrphanActionResumeStr
	}
	if op.StartedAt != nil && controllerStartedAtMs > 0 && *op.StartedAt < controllerStartedAtMs {
		return OrphanActionFailStr
	}
	return OrphanActionSkipStr
}

type ResumeOrphanedDeps struct {
	Store               *platformstate.Store
	ControllerStartedAt int64
	Now                 func() time.Time
	Logger              *servicelogger.Logger
}

type ResumeOrphanedResult struct {
	Scanned int
	Resumed []string
	Failed  []string
}

func ResumeOrphanedOperations(ctx context.Context, deps ResumeOrphanedDeps) (ResumeOrphanedResult, error) {
	if deps.Store == nil {
		return ResumeOrphanedResult{}, errors.New("ResumeOrphanedOperations requires store")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	running, err := deps.Store.Journal.ListOperationsByStatus(ctx, []string{"running"})
	if err != nil {
		return ResumeOrphanedResult{}, err
	}
	nowMs := nowFn().UnixMilli()
	out := ResumeOrphanedResult{Scanned: len(running)}
	for _, op := range running {
		action := ClassifyOrphanedOperation(op, deps.ControllerStartedAt)
		switch action {
		case OrphanActionResumeStr:
			err := deps.Store.Journal.PatchOperation(ctx, op.ID, map[string]any{
				"status":        "pending",
				"lastResumedAt": nowMs,
			}, &platformstate.OperationFence{
				Revision:     op.Revision,
				Statuses:     []string{"running"},
				HasStartedAt: true,
				StartedAt:    op.StartedAt,
			})
			if err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "fence") {
					continue
				}
				return out, err
			}
			out.Resumed = append(out.Resumed, op.ID)
		case OrphanActionFailStr:
			err := deps.Store.Journal.PatchOperation(ctx, op.ID, map[string]any{
				"status":      "failed",
				"completedAt": nowMs,
				"error":       ReapedOperationErrorPrefix + "controller restarted before operation completed",
			}, &platformstate.OperationFence{
				Revision:     op.Revision,
				Statuses:     []string{"running"},
				HasStartedAt: true,
				StartedAt:    op.StartedAt,
			})
			if err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "fence") {
					continue
				}
				return out, err
			}
			out.Failed = append(out.Failed, op.ID)
		}
	}
	return out, nil
}
