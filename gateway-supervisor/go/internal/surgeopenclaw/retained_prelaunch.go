package surgeopenclaw

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

// A retained VM keeps its pod UID across allocations. Only the broker can
// establish that the previous activation and its return to Shared committed.
func (b BootMode) retirementVerifier(read func(context.Context, fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error)) func(context.Context, TerminalTarget) (bool, error) {
	owner := b.prelaunchVM
	if owner == nil || owner.LeaseID == nil || owner.Generation == nil || strings.HasPrefix(*owner.LeaseID, "operator-") {
		return nil
	}
	return func(ctx context.Context, receipt TerminalTarget) (bool, error) {
		suffix, ok := strings.CutPrefix(receipt.MigrationID, "mig-builder-activate-"+owner.GatewayID+"-g")
		prior, err := strconv.ParseInt(suffix, 10, 64)
		if !ok || err != nil || suffix != strconv.FormatInt(prior, 10) || prior < 1 || prior >= *owner.Generation || receipt.Slug != owner.BuilderSlug {
			return false, nil
		}
		current, err := read(ctx, fleetbroker.BuilderIdentityOptions{NativeBoot: true, DurableRebuildHeld: true, CompletedTargetMigrationID: receipt.MigrationID})
		if err != nil {
			return false, err
		}
		if current == nil || current.State != "claimed" || current.BootMode != "prelaunch" || userAllocationKey(current) != b.UserAuthorityKey {
			return false, errors.New("isolated prelaunch allocation changed during terminal confirmation")
		}
		return current.RetiredTargetMigrationID == receipt.MigrationID, nil
	}
}

// Called under the supervisor command lock after guarded config preparation.
// Retire an exact, completed receipt in the same atomic write that permits
// normal startup. With no attestation the receipt still fences future imports.
func (s *Supervisor) permitPrelaunch(held GateState) (GateState, error) {
	verify := s.opts.ConfirmRetiredTarget
	target := held.TerminalTarget
	if verify == nil || target == nil || target.TargetPodUID != s.opts.PodUID || target.CompletionStarted == nil || !*target.CompletionStarted {
		return s.gate.PermitNormal(s.opts.PodUID)
	}
	check := func() error {
		live, err := s.gate.current(s.opts.PodUID)
		if err != nil {
			return err
		}
		if GatePhase(live) != "normal/held/held" || !reflect.DeepEqual(live, held) {
			return errors.New("isolated prelaunch terminal changed")
		}
		return nil
	}
	if err := check(); err != nil {
		return GateState{}, err
	}
	retired, err := verify(s.shutdownCtx, *target)
	if err != nil {
		return GateState{}, err
	}
	if err := check(); err != nil {
		return GateState{}, err
	}
	if retired {
		held.TerminalTarget = nil
	}
	held.Mode, held.Phase = "permitted", "starting"
	return s.gate.write(held)
}
