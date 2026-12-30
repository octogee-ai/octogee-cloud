package migration

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errMoveCheckpoint = errors.New("migration checkpoint mismatch")

// An edge binds a durable successor to the only work allowed to reach it.
// A nil action goes straight to the fenced journal write. The zero
// edge (no action or successor) refuses the checkpoint before any call.
type moveEdge struct {
	next string
	run  func(*moveSession, context.Context) error
}

type edges map[string]moveEdge

// A segment ends when a durable fact changes (e.g. capture or commit).
// Generate dispatch for both execution and restart once, before any worker
// starts. Method expressions keep per-move state out of the shared tables.
type checkpoint struct {
	phase string
	run   func(*moveSession, context.Context) error
}

func movePath(next string, steps ...checkpoint) edges {
	p := make(edges, len(steps))
	for _, step := range slices.Backward(steps) {
		if _, exists := p[step.phase]; exists {
			panic("duplicate move checkpoint: " + step.phase)
		}
		p[step.phase] = moveEdge{next, step.run}
		next = step.phase
	}
	return p
}

var (
	drainSource    = checkpoint{drainStep, (*moveSession).drain}
	removeJobs     = checkpoint{removeStep, (*moveSession).removeJobs}
	flushSource    = checkpoint{flushStep, (*moveSession).flush}
	finalCopy      = checkpoint{finalStep, (*moveSession).finalCopy}
	verifyTarget   = checkpoint{verifyDisklessStep, (*moveSession).verifyTarget}
	commitDiskless = checkpoint{cutoverDisklessStep, (*moveSession).disklessCommit}
	startTarget    = checkpoint{finalStep, (*moveSession).startTarget}
	restoreJobs    = checkpoint{restoreStep, (*moveSession).restoreJobs}

	claimMove    = map[bool]edges{false: movePath(keysStep, checkpoint{"", nil}), true: movePath(keysStep, checkpoint{"", (*moveSession).begin})}
	prepareMove  = movePath(stopStep, checkpoint{keysStep, (*moveSession).earlyCopy}, checkpoint{preStep, (*moveSession).earlyCopy}, drainSource)
	prepareVM    = movePath(stopStep, checkpoint{keysStep, (*moveSession).transfer}, drainSource)
	resumeBusy   = movePath(drainStep, checkpoint{resumeStep, (*moveSession).resume})
	captureMove  = movePath(removeStep, checkpoint{stopStep, (*moveSession).capture})
	captureVM    = movePath(flushStep, checkpoint{stopStep, (*moveSession).stageNative})
	rollbackMove = movePath("", checkpoint{revertStep, (*moveSession).rollback})

	beforeSnapshot   = map[bool]edges{true: prepareMove, false: captureMove}
	vmBeforeSnapshot = map[bool]edges{true: prepareVM, false: captureVM}

	// Cutover preserves the checkpoint, but its new owner selects a different segment.
	stageMove           = movePath(finalStep, removeJobs, flushSource, finalCopy)
	stageVM             = movePath(finalStep, checkpoint{flushStep, (*moveSession).flushNative}, finalCopy)
	stageDisklessReturn = movePath(cutoverDisklessStep, removeJobs, flushSource, finalCopy, verifyTarget, commitDiskless)

	retirePrevious        = movePath(restoreStep, startTarget, checkpoint{retirePriorStep, (*moveSession).retirePrior})
	finishMove            = map[bool]edges{false: movePath(cleanupStep, checkpoint{finalStep, nil}, restoreJobs), true: movePath(cleanupStep, startTarget, restoreJobs)}
	finishDisklessBuilder = movePath(cleanupStep, startTarget, verifyTarget, restoreJobs)
	finishDisklessReturn  = movePath(cleanupStep, commitDiskless, restoreJobs)
	finishVM              = movePath(parkNativeStep, checkpoint{finalStep, (*moveSession).checkpoint}, checkpoint{retireNativeStep, (*moveSession).retireNative}, checkpoint{restoreStep, (*moveSession).activateNative})
	// Older journals can park first. Retrying or stopping requires explicit authority.
	recoverVM = edges{
		parkNativeStep:  {restoreStep, (*moveSession).parkNative},
		retryNativeStep: {restoreStep, (*moveSession).retireNative},
		stopNativeStep:  {restoreStep, (*moveSession).parkNative},
	}
	activateParked = movePath(cleanupStep, checkpoint{restoreStep, (*moveSession).activateNative})
	parkRestored   = movePath(cleanupStep, checkpoint{parkNativeStep, (*moveSession).parkNative})
	cleanupMove    = movePath("", checkpoint{cleanupStep, (*moveSession).cleanup})
)

// Both workers validate the durable edge before choosing an effect. A
// replacement can redirect a valid step, never repair an invalid journal.
func (m *moveSession) plan() (string, func(context.Context) error) {
	op, in := m.Operation, m.Request
	if op.Status == "running" {
		last := currentStep(op)
		m.phase, _ = last["name"].(string)
		if last["status"] != "running" || !reflect.DeepEqual(op.SchedulerHandoff, m.handoffAt(m.phase)) {
			return "", nil
		}
		m.scheduler, _ = op.SchedulerHandoff["migrationId"].(string)
	}
	m.moveEdge = m.edge()
	if m.run == nil && m.next == "" {
		return "", nil
	}
	m.src = surge.MoveEndpoint{Pod: m.SharedMove.Source, GatewayID: in.From, MigrationID: in.MigrationID, Slug: in.Slug}
	m.dst = surge.MoveEndpoint{Pod: m.SharedMove.Target, GatewayID: in.To, MigrationID: in.MigrationID, Slug: in.Slug}
	switch {
	case m.wake != nil:
		// The caller holds the source lock. Never use a sleeping target
		// for identity repair, transfer, or cleanup.
		if m.phase == resumeStep {
			return m.phase, m.runStep
		}
		return revertStep, m.restoreSource
	case op.Status == "pending":
		return "claim", m.do
	case op.Output["identity"] != m.identity():
		if m.reversible() || cancelledRevert(op.Steps) || m.TargetGone && m.phase == revertStep || m.lostDisklessTarget() {
			return "rollback", m.reverse
		}
		return "rebind", m.rebindDestination
	case m.phase == finalStep && op.CutoverCommittedAt != nil && m.Request.ReturnInstance != "":
		return "checkpoint", m.do
	default:
		return m.phase, m.do
	}
}

// Select a segment from durable evidence, then dispatch by journal name.
// Missing entries reject malformed histories, including stale recovery steps.
func (m *moveSession) edge() moveEdge {
	return m.segment()[m.phase]
}

func (m *moveSession) segment() edges {
	op, in, tr := m.Operation, m.Request, m.Transfer
	native := in.ReturnInstance != ""
	if op.Status == "pending" {
		return claimMove[native]
	}
	if op.CutoverCommittedAt != nil {
		return m.committedPath()
	}
	serving := m.Assignment.State == "serving"
	switch {
	case tr != nil && serving != (tr.RestoredTo == in.From):
		return nil
	case m.phase == revertStep && !native && op.SchedulerHandoff["forwardRecovery"] == nil:
		return rollbackMove
	case tr == nil && m.phase == resumeStep:
		prev := stepFromEnd(op.Steps, 2)
		if prev["status"] == "skipped" && (serving && prev["name"] == drainStep || !serving && !native && prev["name"] == stopStep) {
			return resumeBusy
		}
		return nil
	case tr == nil:
		if native {
			return vmBeforeSnapshot[serving]
		}
		return beforeSnapshot[serving]
	case serving:
		return nil // ingress restored, only rollback remains
	case native:
		return stageVM
	case in.Diskless && in.ReturnLease != "":
		return stageDisklessReturn
	}
	return stageMove
}

func (m *moveSession) committedPath() edges {
	in := m.Request
	activeVM := in.ReturnInstance != "" && m.MoveState.Source.DesiredStatus != "paused"
	switch {
	case m.retirement != nil:
		if m.Transfer.RestoredTo != "" {
			return nil
		}
		return retirePrevious
	case m.Transfer.RestoredTo == in.To:
		if activeVM {
			return parkRestored
		}
		return cleanupMove
	case activeVM:
		if _, recovery := recoverVM[m.phase]; recovery {
			if m.phase == parkNativeStep || m.CanStopReturn() {
				return recoverVM
			}
			return nil
		}
		return finishVM
	case in.ReturnInstance != "":
		return activateParked
	case !in.Diskless:
		return finishMove[in.BuilderLease != ""]
	case in.BuilderLease == "":
		return finishDisklessReturn
	}
	prior := stepFromEnd(m.Operation.Steps, 2)
	if m.phase == restoreStep && (prior["name"] != verifyDisklessStep || prior["status"] != "done") {
		return nil
	}
	return finishDisklessBuilder
}

// Native returns stage a scheduler export instead of a pre-copy.
func (in HandoffRequest) transferModes() []string {
	if in.ReturnInstance != "" {
		return []string{"keys", "final"}
	}
	return []string{"keys", "pre", "final"}
}
