package surgeopenclaw

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

const targetMigrationNotReserved = "surge OpenClaw process gate does not reserve this target migration"

type Gate struct {
	gatePath string
	log      func(string)
}

func NewGate(openclawDir string, log func(string)) *Gate {
	if log == nil {
		log = func(string) {}
	}
	return &Gate{
		gatePath: filepath.Join(openclawDir, SurgeOpenClawProcessGateFile),
		log:      log,
	}
}

func GatePhase(state GateState) string {
	return state.Role + "/" + state.Mode + "/" + state.Phase
}

func sameMigration(state GateState, input MigrationRequest) bool {
	return state.MigrationID == input.MigrationID &&
		state.Slug == input.Slug &&
		state.TargetPodUID == input.TargetPodUID
}

func ownedByAnotherMigration(state GateState, input MigrationRequest) bool {
	return state.Role != "normal" && !sameMigration(state, input)
}

func cloneTerminalTarget(t *TerminalTarget) *TerminalTarget {
	if t == nil {
		return nil
	}
	return &TerminalTarget{
		MigrationID:       t.MigrationID,
		Slug:              t.Slug,
		TargetPodUID:      t.TargetPodUID,
		CompletionStarted: cloneBoolPtr(t.CompletionStarted),
	}
}

func normalState(state GateState) GateState {
	return GateState{
		Version:        1,
		PodUID:         state.PodUID,
		Role:           "normal",
		Mode:           state.Mode,
		Phase:          state.Phase,
		TerminalTarget: cloneTerminalTarget(state.TerminalTarget),
	}
}

func terminalTargetMatches(state GateState, input MigrationRequest) bool {
	return state.TerminalTarget != nil &&
		state.TerminalTarget.MigrationID == input.MigrationID &&
		state.TerminalTarget.Slug == input.Slug &&
		state.TerminalTarget.TargetPodUID == input.TargetPodUID
}

func targetCancellationRequested(state GateState, input MigrationRequest) bool {
	return state.Role == "target" && sameMigration(state, input) && (state.Mode == "permitted" ||
		(state.Mode == "held" && (state.Phase == "held" || state.Phase == "completing")))
}

func completedMigrationCanBeReplaced(state GateState, isCancellation bool) bool {
	return !isCancellation && state.Role != "normal" && state.Mode == "permitted" && state.Phase == "running"
}

func describeGateChange(prior *GateState, next GateState) string {
	from := "none"
	if prior != nil {
		from = GatePhase(*prior)
	}
	to := GatePhase(next)
	if from == to && (prior != nil && prior.MigrationID == next.MigrationID) {
		return ""
	}
	owner := ""
	if next.MigrationID != "" {
		slug := next.Slug
		if slug == "" {
			slug = "none"
		}
		owner = fmt.Sprintf(" migration=%s slug=%s", next.MigrationID, slug)
	}
	return fmt.Sprintf("[surge-openclaw] process gate %s -> %s pod=%s%s", from, to, next.PodUID, owner)
}

func initialState(podUID string, readinessReleased bool) GateState {
	if readinessReleased {
		return GateState{
			Version: 1,
			PodUID:  podUID,
			Role:    "normal",
			Mode:    "permitted",
			Phase:   "starting",
		}
	}
	return GateState{
		Version: 1,
		PodUID:  podUID,
		Role:    "normal",
		Mode:    "held",
		Phase:   "held",
	}
}

func restartedState(state GateState, readinessReleased bool) GateState {
	if state.Role == "target" && state.Mode == "held" && (state.Phase == "completing" || state.Phase == "cancelling") {
		return state
	}
	if state.Mode == "held" {
		if readinessReleased && state.Role == "normal" {
			state.Mode = "permitted"
			state.Phase = "starting"
			state.PrelaunchPreparing = false
			return state
		}
		state.Phase = "held"
		return state
	}
	if !readinessReleased {
		state.Mode = "held"
		state.Phase = "held"
		return state
	}
	if state.Role == "target" && state.MigrationID != "" && state.Slug != "" && state.TargetPodUID != "" {
		next := normalState(state)
		next.Phase = "starting"
		next.TerminalTarget = &TerminalTarget{
			MigrationID:       state.MigrationID,
			Slug:              state.Slug,
			TargetPodUID:      state.TargetPodUID,
			CompletionStarted: cloneBoolPtr(state.CompletionStarted),
		}
		return next
	}
	next := normalState(state)
	next.Phase = "starting"
	return next
}

func (g *Gate) Read() (*GateState, error) {
	raw, err := os.ReadFile(g.gatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	state, err := ParseGateState(raw)
	if err != nil {
		return nil, err
	}
	return &state, nil
}

func (g *Gate) current(podUID string) (GateState, error) {
	state, err := g.Read()
	if err != nil {
		return GateState{}, err
	}
	if state == nil {
		return GateState{}, errors.New("surge OpenClaw process gate is not initialized")
	}
	if state.PodUID != podUID {
		return GateState{}, fmt.Errorf("surge OpenClaw process gate belongs to pod %s, not current pod %s", state.PodUID, podUID)
	}
	return *state, nil
}

func (g *Gate) write(next GateState) (GateState, error) {
	prior, err := g.Read()
	if err != nil {
		return GateState{}, err
	}
	if err := os.MkdirAll(filepath.Dir(g.gatePath), 0o755); err != nil {
		return GateState{}, err
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return GateState{}, err
	}
	encoded = append(encoded, '\n')
	if err := atomicfile.WriteFileStrictAtomically(g.gatePath, encoded, 0o600); err != nil {
		return GateState{}, err
	}
	if msg := describeGateChange(prior, next); msg != "" {
		g.log(msg)
	}
	return next, nil
}

func requireMigrationOwner(state GateState, input MigrationRequest) error {
	if ownedByAnotherMigration(state, input) {
		return fmt.Errorf("surge OpenClaw process gate belongs to %s/%s", state.MigrationID, state.Slug)
	}
	return nil
}

func requireReservedTarget(state GateState, input MigrationRequest) error {
	if state.Role != "target" || !sameMigration(state, input) {
		return errors.New(targetMigrationNotReserved)
	}
	return nil
}

func requireNormal(state GateState) error {
	if state.Role != "normal" {
		return errors.New("surge OpenClaw process gate is owned by a migration")
	}
	return nil
}

func requireMigrationMatch(state GateState, migrationID string) error {
	if migrationID != "" && state.MigrationID != migrationID {
		owner := state.MigrationID
		if owner == "" {
			owner = "normal"
		}
		return fmt.Errorf("surge OpenClaw process gate belongs to %s", owner)
	}
	return nil
}

func (g *Gate) Ensure(podUID string, readinessReleased bool) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.Read()
	if err != nil {
		return GateState{}, err
	}
	if state != nil && state.PodUID == podUID {
		return g.write(restartedState(*state, readinessReleased))
	}
	return g.write(initialState(podUID, readinessReleased))
}

// RebindPodUID updates an existing process gate to the restored pod's new UID
// after a Pod Snapshot wake, preserving its current role, mode, and phase.
func (g *Gate) RebindPodUID(newPodUID string) (*GateState, error) {
	if _, err := requireGateString(newPodUID, "podUid"); err != nil {
		return nil, err
	}
	state, err := g.Read()
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, nil
	}
	if state.PodUID == newPodUID {
		return state, nil
	}
	next := *state
	next.PodUID = newPodUID
	written, err := g.write(next)
	if err != nil {
		return nil, err
	}
	return &written, nil
}

func (g *Gate) HoldPrelaunch(podUID string) (GateState, error) {
	return g.holdPrelaunch(podUID, false)
}

func (g *Gate) holdPrelaunch(podUID string, preparing bool) (GateState, error) {
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	terminal := cloneTerminalTarget(state.TerminalTarget)
	if state.Role == "target" && state.MigrationID != "" && state.Slug != "" && state.TargetPodUID != "" {
		terminal = &TerminalTarget{
			MigrationID:       state.MigrationID,
			Slug:              state.Slug,
			TargetPodUID:      state.TargetPodUID,
			CompletionStarted: cloneBoolPtr(state.CompletionStarted),
		}
	}
	return g.write(GateState{
		Version:            1,
		PodUID:             podUID,
		Role:               "normal",
		Mode:               "held",
		Phase:              "held",
		PrelaunchPreparing: preparing,
		TerminalTarget:     terminal,
	})
}

func (g *Gate) Hold(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role == "normal" && terminalTargetMatches(state, input) {
		return GateState{}, errors.New("surge OpenClaw process gate target migration already released")
	}
	isCancellation := targetCancellationRequested(state, input)
	if state.Mode == "held" && !isCancellation && sameMigration(state, input) {
		return state, nil
	}
	completedMigration := completedMigrationCanBeReplaced(state, isCancellation)
	if !completedMigration {
		if err := requireMigrationOwner(state, input); err != nil {
			return GateState{}, err
		}
	}
	heldRole := "source"
	if input.TargetPodUID == podUID {
		heldRole = "target"
	}
	var completionStarted *bool
	if heldRole == "target" {
		if sameMigration(state, input) {
			completionStarted = cloneBoolPtr(state.CompletionStarted)
		} else {
			completionStarted = boolPtr(false)
		}
	}
	nextRole := state.Role
	if completedMigration || state.Role == "normal" {
		nextRole = heldRole
	}
	nextPhase := "stopping"
	if isCancellation {
		nextPhase = "cancelling"
	}
	return g.write(GateState{
		Version:           1,
		PodUID:            podUID,
		Role:              nextRole,
		Mode:              "held",
		Phase:             nextPhase,
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: completionStarted,
	})
}

func (g *Gate) ReholdReleasedTarget(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role != "normal" || !terminalTargetMatches(state, input) {
		return GateState{}, errors.New("surge OpenClaw process gate released target does not match this migration")
	}
	return g.write(GateState{
		Version:           1,
		PodUID:            podUID,
		Role:              "target",
		Mode:              "held",
		Phase:             "cancelling",
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: cloneBoolPtr(state.TerminalTarget.CompletionStarted),
	})
}

func (g *Gate) ReholdTarget(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireReservedTarget(state, input); err != nil {
		return GateState{}, err
	}
	if state.Mode == "held" && state.Phase == "cancelling" {
		return state, nil
	}
	phase := "stopping"
	if targetCancellationRequested(state, input) {
		phase = "cancelling"
	}
	state.Mode = "held"
	state.Phase = phase
	return g.write(state)
}

func (g *Gate) ClaimTargetCompletion(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireReservedTarget(state, input); err != nil {
		return GateState{}, err
	}
	if state.Mode != "held" || (state.Phase != "held" && state.Phase != "completing") {
		return GateState{}, errors.New("surge OpenClaw process gate target completion is not held")
	}
	if state.Phase == "completing" && state.CompletionStarted != nil && *state.CompletionStarted {
		return state, nil
	}
	state.Phase = "completing"
	state.CompletionStarted = boolPtr(true)
	return g.write(state)
}

func (g *Gate) FinalizeTargetCancellation(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role == "normal" {
		return state, nil
	}
	if err := requireReservedTarget(state, input); err != nil {
		return GateState{}, err
	}
	if state.Mode != "held" {
		return GateState{}, errors.New("surge OpenClaw process gate target cancellation is not held")
	}
	if state.Phase != "cancelling" {
		return GateState{}, errors.New("surge OpenClaw process gate target cancellation is not pending")
	}
	next := normalState(state)
	next.Mode = "held"
	next.Phase = "held"
	next.TerminalTarget = &TerminalTarget{
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: cloneBoolPtr(state.CompletionStarted),
	}
	return g.write(next)
}

func (g *Gate) PermitTarget(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role == "target" && state.Mode == "permitted" && sameMigration(state, input) {
		return state, nil
	}
	if err := requireReservedTarget(state, input); err != nil {
		return GateState{}, err
	}
	if state.Mode != "held" || state.Phase != "completing" {
		return GateState{}, errors.New("surge OpenClaw process gate target completion is not claimed")
	}
	return g.write(GateState{
		Version:           1,
		PodUID:            podUID,
		Role:              "target",
		Mode:              "permitted",
		Phase:             "starting",
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: boolPtr(true),
	})
}

func (g *Gate) HydrateTarget(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role == "target" && state.Mode == "held" && sameMigration(state, input) {
		return state, nil
	}
	if err := requireMigrationOwner(state, input); err != nil {
		return GateState{}, err
	}
	if state.Role == "normal" && terminalTargetMatches(state, input) {
		return GateState{}, errors.New("surge OpenClaw process gate target migration already released")
	}
	if state.Mode == "permitted" || state.Phase != "held" {
		return GateState{}, errors.New("cannot hydrate a surge OpenClaw process gate that is not held")
	}
	return g.write(GateState{
		Version:           1,
		PodUID:            podUID,
		Role:              "target",
		Mode:              "held",
		Phase:             "held",
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: boolPtr(false),
	})
}

func (g *Gate) UnreserveTarget(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role == "normal" {
		return state, nil
	}
	if err := requireReservedTarget(state, input); err != nil {
		return GateState{}, err
	}
	if state.Mode != "held" {
		return GateState{}, errors.New("cannot unreserve a permitted surge OpenClaw process gate")
	}
	if state.Phase != "held" {
		return GateState{}, errors.New("cannot unreserve a claimed surge OpenClaw process gate")
	}
	next := normalState(state)
	next.Mode = "held"
	next.Phase = "held"
	next.TerminalTarget = &TerminalTarget{
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: cloneBoolPtr(state.CompletionStarted),
	}
	return g.write(next)
}

func (g *Gate) SettleTargetCompletion(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role == "normal" && terminalTargetMatches(state, input) {
		return state, nil
	}
	if state.Role != "target" || state.Mode != "permitted" || !sameMigration(state, input) {
		return GateState{}, errors.New("surge OpenClaw process gate does not permit this target migration")
	}
	next := normalState(state)
	next.TerminalTarget = &TerminalTarget{
		MigrationID:       input.MigrationID,
		Slug:              input.Slug,
		TargetPodUID:      input.TargetPodUID,
		CompletionStarted: boolPtr(true),
	}
	return g.write(next)
}

func (g *Gate) HoldNormal(podUID string) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireNormal(state); err != nil {
		return GateState{}, err
	}
	if state.Mode == "held" && state.Phase == "held" {
		return state, nil
	}
	state.Mode = "held"
	state.Phase = "stopping"
	return g.write(state)
}

func (g *Gate) PermitNormal(podUID string) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireNormal(state); err != nil {
		return GateState{}, err
	}
	if state.Mode == "permitted" {
		return state, nil
	}
	state.Mode = "permitted"
	state.Phase = "starting"
	state.PrelaunchPreparing = false
	return g.write(state)
}

func (g *Gate) ResumeSource(podUID string, input MigrationRequest) (GateState, error) {
	if err := AssertMigrationRequest(podUID, input); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Role != "source" {
		return GateState{}, errors.New("surge OpenClaw process gate does not hold a source migration")
	}
	if err := requireMigrationOwner(state, input); err != nil {
		return GateState{}, err
	}
	if state.Mode == "permitted" {
		return state, nil
	}
	state.Mode = "permitted"
	state.Phase = "starting"
	state.PrelaunchPreparing = false
	return g.write(state)
}

func (g *Gate) Settle(podUID string) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if state.Mode != "permitted" {
		return GateState{}, errors.New("cannot settle a held surge OpenClaw process gate")
	}
	if state.Role == "normal" {
		return state, nil
	}
	return g.write(normalState(state))
}

func (g *Gate) MarkHeld(podUID string, migrationID string) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireMigrationMatch(state, migrationID); err != nil {
		return GateState{}, err
	}
	state.Mode = "held"
	state.Phase = "held"
	return g.write(state)
}

func (g *Gate) MarkRunning(podUID string, migrationID string) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireMigrationMatch(state, migrationID); err != nil {
		return GateState{}, err
	}
	if state.Mode != "permitted" {
		return GateState{}, errors.New("cannot mark a held surge OpenClaw process gate running")
	}
	state.Phase = "running"
	return g.write(state)
}

func (g *Gate) MarkStarting(podUID string, migrationID string) (GateState, error) {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return GateState{}, err
	}
	state, err := g.current(podUID)
	if err != nil {
		return GateState{}, err
	}
	if err := requireMigrationMatch(state, migrationID); err != nil {
		return GateState{}, err
	}
	if state.Mode != "permitted" {
		return GateState{}, errors.New("cannot mark a held surge OpenClaw process gate starting")
	}
	state.Phase = "starting"
	return g.write(state)
}
