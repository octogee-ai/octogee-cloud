package surgeopenclaw

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

var rebuildTerminal = regexp.MustCompile(`^mig-rebuild-[0-9a-f]{64}$`)

// Activation completes a target, or rolls back pre-cutover without starting
// completion. The legacy warm return instead reserves the target for unmount
// cleanup, then unreserves it without starting completion. An absent
// completion flag proves none of those transitions.
func (t TerminalTarget) retainedPrefix() string {
	if t.CompletionStarted != nil {
		if *t.CompletionStarted && rebuildTerminal.MatchString(t.MigrationID) {
			return "mig-rebuild-"
		}
		if strings.HasPrefix(t.MigrationID, "mig-builder-activate-") {
			return "mig-builder-activate-"
		}
		if !*t.CompletionStarted && strings.HasPrefix(t.MigrationID, "mig-builder-return-") {
			return "mig-builder-return-"
		}
	}
	return ""
}

func (t TerminalTarget) rolledBackActivation() bool {
	return t.CompletionStarted != nil && !*t.CompletionStarted && strings.HasPrefix(t.MigrationID, "mig-builder-activate-")
}

// A retained VM keeps its pod UID across allocations. Only the broker can
// establish that the previous activation and its return to Shared committed,
// or that a pre-cutover activation rolled back cleanly.
func (b BootMode) retirementVerifier(read func(context.Context, fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error)) func(context.Context, TerminalTarget) (bool, error) {
	owner := b.prelaunchVM
	if owner == nil || owner.LeaseID == nil || owner.Generation == nil || strings.HasPrefix(*owner.LeaseID, "operator-") {
		return nil
	}
	return func(ctx context.Context, receipt TerminalTarget) (bool, error) {
		prefix := receipt.retainedPrefix()
		if prefix == "" || receipt.Slug != owner.BuilderSlug {
			return false, nil
		}
		// Rebuild IDs are opaque. The broker binds their generation using
		// the committed restore attempt, not a guest-supplied number.
		if prefix != "mig-rebuild-" {
			suffix, ok := strings.CutPrefix(receipt.MigrationID, prefix+owner.GatewayID+"-g")
			prior, err := strconv.ParseInt(suffix, 10, 64)
			if !ok || err != nil || suffix != strconv.FormatInt(prior, 10) || prior < 1 || prior >= *owner.Generation {
				return false, nil
			}
		}
		opts := fleetbroker.BuilderIdentityOptions{NativeBoot: true, DurableRebuildHeld: true}
		if receipt.rolledBackActivation() {
			opts.RolledBackTargetMigrationID = receipt.MigrationID
		} else {
			opts.CompletedTargetMigrationID = receipt.MigrationID
		}
		current, err := read(ctx, opts)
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
// Retire an exact, confirmed receipt in the same atomic write that permits
// normal startup. With no attestation the receipt still fences future imports.
func (s *Supervisor) permitPrelaunch(held GateState) (GateState, error) {
	verify := s.opts.ConfirmRetiredTarget
	target := held.TerminalTarget
	if verify == nil || target == nil || target.TargetPodUID != s.opts.PodUID || target.retainedPrefix() == "" {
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
	held.Mode, held.Phase, held.PrelaunchPreparing = "permitted", "starting", false
	return s.gate.write(held)
}
