package adminapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func (deps *ServerDeps) RetryStrandedSources(tracker *loops.StrandedSourceTracker) func(context.Context) error {
	auditor := &MutationAuditor{Store: deps.Store, Now: deps.Now}
	return func(ctx context.Context) error {
		rows, err := deps.Store.Journal.ListFailedSourceResumes(ctx)
		if err != nil {
			return err
		}
		attempts := 0
		var failures []error
		for _, op := range tracker.Overdue(rows, deps.Now().UnixMilli()) {
			if attempts >= 5 {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			uid := asString(op.Input["uid"])
			if uid == "" || op.SchedulerHandoff["forwardRecovery"] != nil || op.Output["sharedMoveVersion"] != nil {
				tracker.Settle(op)
				continue
			}
			s := sourceRecovery{deps: deps}
			err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "stranded-source.retry", ReadOnly: true}, func(tx *platformstate.Store) error { return s.load(ctx, tx, uid, "restore") })
			if err == nil {
				if s.op != op.ID || s.finalCopy {
					tracker.Settle(op)
					continue
				}
				if s.move.Revision != op.Revision {
					continue
				}
				attempts++
				input := MutationInput{What: "restore stranded source to serving", Why: "a failed move left the source closed", Target: map[string]any{"uid": uid, "gatewayId": s.from}, PreActionStatus: map[string]any{"gatewayId": s.from, "assignmentState": "quiescing", "failedMoveId": op.ID}, Mutation: map[string]any{"kind": "restore-source-serving", "uid": uid, "gatewayId": s.from, "failedMoveId": op.ID, "automatic": true}}
				_, _, err = recordMutation(ctx, auditor, input, "fleet-controller", "", func(ctx context.Context, c AuditClaim) (map[string]any, MutationClassification, error) {
					return s.restore(ctx, c.AuditID)
				})
			}
			if err == nil {
				tracker.Settle(op)
				continue
			}
			var refusal *HTTPRefusalError
			if errors.As(err, &refusal) && refusal.Status == 409 {
				tracker.RecordTransientRefusal(op, asString(refusal.Body["reasonCode"]), deps.Now().UnixMilli())
				continue
			}
			tracker.RecordFailure(op, deps.Now().UnixMilli())
			failures = append(failures, fmt.Errorf("retry source %s: %w", op.ID, err))
		}
		return errors.Join(failures...)
	}
}
