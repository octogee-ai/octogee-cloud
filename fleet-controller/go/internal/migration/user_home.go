package migration

import (
	"context"
	"errors"
	"fmt"
)

type MigrationPhase string

const (
	PhaseInit           MigrationPhase = "init"
	PhaseSourceQuiesced MigrationPhase = "sourceQuiesced"
	PhaseTargetPrepared MigrationPhase = "targetPrepared"
	PhaseTransferred    MigrationPhase = "transferred"
	PhaseCutover        MigrationPhase = "cutover"
	PhaseVerified       MigrationPhase = "verified"
	PhaseUnmounted      MigrationPhase = "unmounted"
	PhaseDone           MigrationPhase = "done"
	PhaseFailed         MigrationPhase = "failed"
)

var validPhaseTransitions = map[MigrationPhase][]MigrationPhase{
	PhaseInit:           {PhaseSourceQuiesced, PhaseFailed},
	PhaseSourceQuiesced: {PhaseTargetPrepared, PhaseFailed},
	PhaseTargetPrepared: {PhaseTransferred, PhaseFailed},
	PhaseTransferred:    {PhaseCutover, PhaseFailed},
	PhaseCutover:        {PhaseVerified, PhaseFailed},
	PhaseVerified:       {PhaseUnmounted, PhaseDone, PhaseFailed},
	PhaseUnmounted:      {PhaseDone, PhaseFailed},
}

func AssertValidTransition(from, to MigrationPhase) error {
	allowed := validPhaseTransitions[from]
	for _, cand := range allowed {
		if cand == to {
			return nil
		}
	}
	return fmt.Errorf("invalid migration phase transition %s -> %s", from, to)
}

type UserHomeMigrationState struct {
	OperationID          string         `json:"operationId"`
	MigrationID          string         `json:"migrationId"`
	UID                  string         `json:"uid"`
	Slug                 string         `json:"slug"`
	SourceGatewayID      string         `json:"sourceGatewayId"`
	SourceEpoch          int            `json:"sourceEpoch"`
	TargetGatewayID      string         `json:"targetGatewayId"`
	SourceRelease        int            `json:"sourceRelease"`
	TargetRelease        int            `json:"targetRelease"`
	SourceAssignmentMode string         `json:"sourceAssignmentMode"`
	Phase                MigrationPhase `json:"phase"`
	Error                string         `json:"error,omitempty"`
}

func (s *UserHomeMigrationState) Advance(next MigrationPhase) error {
	if err := AssertValidTransition(s.Phase, next); err != nil {
		return err
	}
	s.Phase = next
	return nil
}

type UserHomeMigrationHandlers struct {
	QuiesceSource func(ctx context.Context, s *UserHomeMigrationState) error
	PrepareTarget func(ctx context.Context, s *UserHomeMigrationState) error
	TransferState func(ctx context.Context, s *UserHomeMigrationState) error
	CommitCutover func(ctx context.Context, s *UserHomeMigrationState) error
	VerifyTarget  func(ctx context.Context, s *UserHomeMigrationState) error
	UnmountSource func(ctx context.Context, s *UserHomeMigrationState) error
	Reporter      *ProgressReporter
}

func RunUserHomeMigration(ctx context.Context, state *UserHomeMigrationState, h UserHomeMigrationHandlers) error {
	if state == nil {
		return errors.New("migration state is required")
	}
	runPhase := func(phaseName string, target MigrationPhase, fn func(context.Context, *UserHomeMigrationState) error) error {
		execFn := func(c context.Context) error {
			if fn != nil {
				if err := fn(c, state); err != nil {
					return err
				}
			}
			return state.Advance(target)
		}
		if h.Reporter != nil {
			if err := h.Reporter.Run(ctx, phaseName, execFn); err != nil {
				state.Phase = PhaseFailed
				state.Error = err.Error()
				return err
			}
			return nil
		}
		if err := execFn(ctx); err != nil {
			state.Phase = PhaseFailed
			state.Error = err.Error()
			return err
		}
		return nil
	}

	if state.Phase == "" || state.Phase == PhaseInit {
		state.Phase = PhaseInit
		if err := runPhase("quiesce-source", PhaseSourceQuiesced, h.QuiesceSource); err != nil {
			return err
		}
	}
	if state.Phase == PhaseSourceQuiesced {
		if err := runPhase("prepare-target", PhaseTargetPrepared, h.PrepareTarget); err != nil {
			return err
		}
	}
	if state.Phase == PhaseTargetPrepared {
		if err := runPhase("transfer-state", PhaseTransferred, h.TransferState); err != nil {
			return err
		}
	}
	if state.Phase == PhaseTransferred {
		if err := runPhase("cutover", PhaseCutover, h.CommitCutover); err != nil {
			return err
		}
	}
	if state.Phase == PhaseCutover {
		if err := runPhase("verify-target", PhaseVerified, h.VerifyTarget); err != nil {
			return err
		}
	}
	if state.Phase == PhaseVerified {
		if h.UnmountSource != nil {
			if err := runPhase("unmount-source", PhaseUnmounted, h.UnmountSource); err != nil {
				return err
			}
		} else if err := state.Advance(PhaseDone); err != nil {
			return err
		}
	}
	if state.Phase == PhaseUnmounted {
		return state.Advance(PhaseDone)
	}
	return nil
}
