package migration

import (
	"context"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	waitForIdle    = "builder-idle"
	waitForRemoval = "source-removal"

	removalPoll  = 5 * time.Second
	removalLimit = 5 * time.Minute
)

func waitsToPause(op platformstate.OperationRecord) bool {
	return op.WaitingOn != nil && (*op.WaitingOn == waitForIdle || *op.WaitingOn == waitForRemoval)
}

// nextToLeave holds a move before it pauses its user. A gateway removes one
// user's agents at a time, so a user paused earlier would only wait for the
// others. One user may be paused while another is being removed. A move that
// neither progressed nor asked for its turn for removalLimit no longer holds
// the others.
func (m *moveSession) nextToLeave(ctx context.Context) (bool, error) {
	moves, err := m.Worker.DB.Journal.ListOperationsByKind(ctx, "migrate-user", "running")
	if err != nil {
		return false, err
	}
	now := m.Worker.Now().UnixMilli()
	since := drainStart(m.Operation)
	leaving, ahead := 0, false
	for _, other := range moves {
		if other.ID == m.Operation.ID || other.Input["fromGatewayId"] != m.Request.From || other.CutoverCommittedAt != nil || other.CancellationRequestedAt != nil ||
			other.StallPark != nil && other.StallPark["resumedAt"] == nil ||
			now-lastSeen(other) >= removalLimit.Milliseconds() {
			continue
		}
		switch currentStep(other)["name"] {
		case drainStep:
			at := drainStart(other)
			ahead = ahead || (other.WaitingOn == nil || *other.WaitingOn != waitForIdle) && (at < since || at == since && other.ID < m.Operation.ID)
		case stopStep, removeStep, flushStep:
			ahead = true
		case finalStep:
			leaving++
		}
	}
	if !ahead && leaving < 2 {
		return true, nil
	}
	op := m.Operation
	return false, m.Worker.DB.Journal.PatchOperation(ctx, op.ID, map[string]any{"waitingOn": waitForRemoval, "nextAttemptAt": now + removalPoll.Milliseconds()},
		&platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
}

func lastSeen(op platformstate.OperationRecord) int64 {
	at := int64(0)
	if op.LastProgressAt != nil {
		at = *op.LastProgressAt
	}
	if op.WaitingOn != nil && *op.WaitingOn == waitForRemoval && op.NextAttemptAt != nil {
		at = max(at, *op.NextAttemptAt)
	}
	return at
}

func currentStep(op platformstate.OperationRecord) map[string]any {
	if len(op.Steps) == 0 {
		return nil
	}
	step, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	return step
}

func drainStart(op platformstate.OperationRecord) int64 {
	return retirementTime(currentStep(op), "startedAt")
}
