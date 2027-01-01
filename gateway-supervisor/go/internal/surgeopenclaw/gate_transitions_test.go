package surgeopenclaw

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// Every step of a migration is tried from every state of the gate, by the
// migration that owns it and by another one. What is not listed as allowed has
// to be refused and must leave the gate as it was.
func TestGateRefusesEveryStepThatIsNotAllowed(t *testing.T) {
	const (
		normalHeld, normalRunning, released  = "normal/held/held", "normal/permitted/running", "normal/permitted/running released"
		sourceHeld, sourceRunning            = "source/held/held", "source/permitted/running"
		targetHeld, completing, targetStops  = "target/held/held", "target/held/completing", "target/held/stopping"
		cancelling, targetStarts, targetRuns = "target/held/cancelling", "target/permitted/starting", "target/permitted/running"
		heldReleased                         = "normal/held/held released"
	)
	type step = func(*Gate, MigrationRequest) (GateState, error)
	migration := func(run func(*Gate, string, MigrationRequest) (GateState, error)) step {
		return func(g *Gate, m MigrationRequest) (GateState, error) { return run(g, "pod-a", m) }
	}
	own := func(run func(*Gate, string) (GateState, error)) step {
		return func(g *Gate, _ MigrationRequest) (GateState, error) { return run(g, "pod-a") }
	}
	for name, tc := range map[string]struct {
		run step
		// By state: the result for the owner, then for another migration.
		allowed map[string][2]string
	}{
		"hold": {migration((*Gate).Hold), map[string][2]string{
			normalHeld: {"target/held/stopping", "target/held/stopping"}, normalRunning: {"target/held/stopping", "target/held/stopping"}, released: {"", "target/held/stopping"},
			sourceHeld: {sourceHeld, ""}, sourceRunning: {"source/held/stopping", "target/held/stopping"},
			targetHeld: {cancelling, ""}, completing: {cancelling, ""}, targetStops: {targetStops, ""}, cancelling: {cancelling, ""},
			targetStarts: {cancelling, ""}, targetRuns: {cancelling, "target/held/stopping"},
		}},
		"hydrate": {migration((*Gate).HydrateTarget), map[string][2]string{
			normalHeld: {targetHeld, targetHeld},
			targetHeld: {targetHeld, ""}, completing: {completing, ""}, targetStops: {targetStops, ""}, cancelling: {cancelling, ""},
		}},
		"claim": {migration((*Gate).ClaimTargetCompletion), map[string][2]string{targetHeld: {completing, ""}, completing: {completing, ""}}},
		"permit": {migration((*Gate).PermitTarget), map[string][2]string{
			completing: {targetStarts, ""}, targetStarts: {targetStarts, ""}, targetRuns: {targetRuns, ""},
		}},
		"settle target": {migration((*Gate).SettleTargetCompletion), map[string][2]string{
			released: {released, ""}, targetStarts: {"normal/permitted/starting released", ""}, targetRuns: {released, ""},
		}},
		"rehold": {migration((*Gate).ReholdTarget), map[string][2]string{
			targetHeld: {cancelling, ""}, completing: {cancelling, ""}, targetStops: {targetStops, ""}, cancelling: {cancelling, ""},
			targetStarts: {cancelling, ""}, targetRuns: {cancelling, ""},
		}},
		"rehold released": {migration((*Gate).ReholdReleasedTarget), map[string][2]string{released: {cancelling, ""}}},
		"finalize cancellation": {migration((*Gate).FinalizeTargetCancellation), map[string][2]string{
			normalHeld: {normalHeld, normalHeld}, normalRunning: {normalRunning, normalRunning}, released: {released, released}, cancelling: {heldReleased, ""},
		}},
		"unreserve": {migration((*Gate).UnreserveTarget), map[string][2]string{
			normalHeld: {normalHeld, normalHeld}, normalRunning: {normalRunning, normalRunning}, released: {released, released}, targetHeld: {heldReleased, ""},
		}},
		"resume source": {migration((*Gate).ResumeSource), map[string][2]string{
			sourceHeld: {"source/permitted/starting", "-"}, sourceRunning: {sourceRunning, "-"},
		}},
		"hold normal": {own((*Gate).HoldNormal), map[string][2]string{
			normalHeld: {normalHeld, normalHeld}, normalRunning: {"normal/held/stopping", "normal/held/stopping"}, released: {"normal/held/stopping released", "normal/held/stopping released"},
		}},
		"permit normal": {own((*Gate).PermitNormal), map[string][2]string{
			normalHeld: {"normal/permitted/starting", "normal/permitted/starting"}, normalRunning: {normalRunning, normalRunning}, released: {released, released},
		}},
		"settle": {own((*Gate).Settle), map[string][2]string{
			normalRunning: {normalRunning, normalRunning}, released: {released, released}, sourceRunning: {normalRunning, normalRunning},
			targetStarts: {"normal/permitted/starting", "normal/permitted/starting"}, targetRuns: {normalRunning, normalRunning},
		}},
		"mark running": {func(g *Gate, m MigrationRequest) (GateState, error) { return g.MarkRunning("pod-a", m.MigrationID) }, map[string][2]string{
			sourceRunning: {sourceRunning, ""}, targetStarts: {targetRuns, ""}, targetRuns: {targetRuns, ""},
		}},
		"mark starting": {func(g *Gate, m MigrationRequest) (GateState, error) { return g.MarkStarting("pod-a", m.MigrationID) }, map[string][2]string{
			sourceRunning: {"source/permitted/starting", ""}, targetStarts: {targetStarts, ""}, targetRuns: {targetStarts, ""},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, from := range []string{normalHeld, normalRunning, released, sourceHeld, sourceRunning, targetHeld, completing, targetStops, cancelling, targetStarts, targetRuns} {
				owner := MigrationRequest{MigrationID: "mig-1", Slug: "alice", TargetPodUID: "pod-a"}
				if strings.HasPrefix(from, "source") {
					owner.TargetPodUID = "pod-b"
				}
				other := MigrationRequest{MigrationID: "mig-2", Slug: "bob", TargetPodUID: "pod-a"}
				for i, by := range []MigrationRequest{owner, other} {
					want := tc.allowed[from][i]
					if want == "-" || name == "hydrate" && from == sourceHeld && i == 0 {
						continue
					}
					phase, isReleased := strings.CutSuffix(from, " released")
					parts := strings.Split(phase, "/")
					state := GateState{Version: 1, PodUID: "pod-a", Role: parts[0], Mode: parts[1], Phase: parts[2]}
					if state.Role != "normal" {
						state.MigrationID, state.Slug, state.TargetPodUID = owner.MigrationID, owner.Slug, owner.TargetPodUID
					}
					if state.Role == "target" {
						state.CompletionStarted = boolPtr(state.Phase != "held")
					}
					if isReleased {
						state.TerminalTarget = &TerminalTarget{MigrationID: owner.MigrationID, Slug: owner.Slug, TargetPodUID: owner.TargetPodUID, CompletionStarted: boolPtr(true)}
					}
					g := NewGate(t.TempDir(), func(string) {})
					if _, err := g.write(state); err != nil {
						t.Fatal(err)
					}
					before, err := os.ReadFile(g.gatePath)
					if err != nil {
						t.Fatal(err)
					}
					returned, err := tc.run(g, by)
					after, readErr := os.ReadFile(g.gatePath)
					if readErr != nil {
						t.Fatal(readErr)
					}
					if want == "" {
						if err == nil || !bytes.Equal(before, after) {
							t.Errorf("%s by %s: %v, and the gate is now %s, want a refusal that changes nothing", from, by.MigrationID, err, after)
						}
						continue
					}
					stored, readErr := g.Read()
					if err != nil || readErr != nil {
						t.Errorf("%s by %s: %v, %v, want %s", from, by.MigrationID, err, readErr, want)
						continue
					}
					got := GatePhase(*stored)
					if stored.TerminalTarget != nil {
						got += " released"
						if *stored.TerminalTarget.CompletionStarted != (from != targetHeld) || stored.TerminalTarget.MigrationID != "mig-1" {
							t.Errorf("%s by %s: released %+v", from, by.MigrationID, stored.TerminalTarget)
						}
					}
					if got != want || GatePhase(returned) != GatePhase(*stored) {
						t.Errorf("%s by %s = %s, stored as %s, want %s", from, by.MigrationID, GatePhase(returned), got, want)
					}
					if stored.Role != "normal" {
						wantOwner := owner
						if state.Role == "normal" || want == "target/held/stopping" && i == 1 {
							wantOwner = by
						}
						if !sameMigration(*stored, wantOwner) {
							t.Errorf("%s by %s: the gate belongs to %s/%s, want %+v", from, by.MigrationID, stored.MigrationID, stored.Slug, wantOwner)
						}
					}
				}
			}
			g := NewGate(t.TempDir(), func(string) {})
			mine := MigrationRequest{MigrationID: "mig-1", Slug: "alice", TargetPodUID: "pod-a"}
			if _, err := tc.run(g, mine); err == nil {
				t.Error("allowed before the gate exists")
			}
			if _, err := g.Ensure("pod-old", false); err != nil {
				t.Fatal(err)
			}
			if _, err := tc.run(g, mine); err == nil || !strings.Contains(err.Error(), "belongs to pod pod-old") {
				t.Errorf("on another pod's gate: %v", err)
			}
		})
	}
}
