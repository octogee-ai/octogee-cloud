package surgeopenclaw

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const previousActivation = "mig-builder-activate-b-retained-g16"

func TestRetainedPrelaunch(t *testing.T) {
	for _, tc := range []struct {
		name                                                        string
		approved, changed, absentFlag, rolledBack, failure, rebuilt bool
	}{
		{name: "completed promoted rebuild", rebuilt: true, approved: true},
		{name: "unconfirmed rebuild", rebuilt: true},
		{name: "confirmed older activation", approved: true},
		{name: "old broker"},
		{name: "rolled-back pre-cutover activation", approved: true, rolledBack: true},
		{name: "rolled-back activation on old broker", rolledBack: true},
		{name: "absent completion flag", approved: true, absentFlag: true},
		{name: "gate changed during confirmation", approved: true, changed: true},
		{name: "broker unavailable", failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			gate := NewGate(dir, nil)
			migration := previousActivation
			if tc.rebuilt {
				migration = "mig-rebuild-" + strings.Repeat("a", 64)
			}
			receipt := &TerminalTarget{MigrationID: migration, Slug: "alice", TargetPodUID: "pod-a"}
			if !tc.absentFlag {
				receipt.CompletionStarted = boolPtr(!tc.rolledBack)
			}
			if _, err := gate.write(GateState{Version: 1, Role: "normal", PodUID: "pod-a", Mode: "held", Phase: "held", TerminalTarget: receipt}); err != nil {
				t.Fatal(err)
			}
			prepared, calls := false, 0
			s := &Supervisor{gate: gate, readiness: NewReadinessGate(dir, "pod-a"), shutdownCtx: context.Background(), serialCh: make(chan struct{}, 1)}
			s.serialCh <- struct{}{}
			s.opts = Options{
				PodUID: "pod-a", Log: func(string) {}, PrelaunchBoot: true,
				ProbeHealthz:             func(context.Context) bool { return false },
				AssertPrelaunchAuthority: func(context.Context) error { return nil },
				PreparePrelaunch:         func(_ context.Context, check func() error) error { prepared = true; return check() },
				ConfirmRetiredTarget: func(ctx context.Context, target TerminalTarget) (bool, error) {
					calls++
					if !prepared || len(s.serialCh) != 0 || target.MigrationID != migration {
						t.Fatal("confirmation outside serialized prelaunch")
					}
					held, err := gate.current("pod-a")
					if err != nil || GatePhase(held) != "normal/held/held" {
						t.Fatalf("gate not held: %+v %v", held, err)
					}
					if tc.changed {
						held.TerminalTarget.MigrationID = "replacement"
						if _, err := gate.write(held); err != nil {
							t.Fatal(err)
						}
					}
					if tc.failure {
						return false, errors.New("broker unavailable")
					}
					return tc.approved, nil
				},
			}
			_, err := initializeBootGate(s)
			if (err != nil) != (tc.changed || tc.failure) {
				t.Fatalf("prelaunch error = %v", err)
			}
			if tc.absentFlag && calls != 0 || !tc.absentFlag && calls != 1 {
				t.Fatalf("confirmation calls = %d", calls)
			}
			got, err := gate.current("pod-a")
			if err != nil {
				t.Fatal(err)
			}
			if tc.changed || tc.failure {
				if GatePhase(got) != "normal/held/held" || got.TerminalTarget == nil || tc.changed && got.TerminalTarget.MigrationID != "replacement" {
					t.Fatalf("lost held receipt: %+v", got)
				}
				return
			}
			if GatePhase(got) != "normal/permitted/starting" || got.PrelaunchPreparing || (got.TerminalTarget == nil) != (tc.approved && !tc.absentFlag) {
				t.Fatalf("unexpected gate: %+v", got)
			}
		})
	}
}

func TestParseGateStateRejectsInvalidPrelaunchPreparing(t *testing.T) {
	for _, raw := range []string{
		`{"version":1,"podUid":"pod-a","role":"normal","mode":"permitted","phase":"starting","prelaunchPreparing":true}`,
		`{"version":1,"podUid":"pod-a","role":"target","mode":"held","phase":"held","migrationId":"m","slug":"alice","targetPodUid":"pod-a","prelaunchPreparing":true}`,
		`{"version":1,"podUid":"pod-a","role":"normal","mode":"held","phase":"held","prelaunchPreparing":"yes"}`,
	} {
		if _, err := ParseGateState([]byte(raw)); err == nil {
			t.Errorf("ParseGateState(%s) succeeded, want error", raw)
		}
	}
	parsed, err := ParseGateState([]byte(`{"version":1,"podUid":"pod-a","role":"normal","mode":"held","phase":"held","prelaunchPreparing":true}`))
	if err != nil || !parsed.PrelaunchPreparing {
		t.Fatalf("ParseGateState valid prelaunchPreparing = %+v, %v", parsed, err)
	}
}

func TestRetainedPrelaunchScope(t *testing.T) {
	gen, lease := int64(17), "customer-lease"
	id := identity.UserIdentity{State: "claimed", GatewayID: "b-retained", BuilderSlug: "alice", OwnerUID: "uid-alice", Generation: &gen, LeaseID: &lease, BootMode: "prelaunch"}
	verifier := func(env string) (BootMode, error) {
		return UserBootMode(context.Background(), map[string]string{"GATEWAY_RUNTIME_KIND": env, "GATEWAY_CLASS": "isolated"}, func(context.Context) (*identity.UserIdentity, error) { return &id, nil })
	}
	got := id
	got.RetiredTargetMigrationID = previousActivation
	reads := 0
	read := func(_ context.Context, o fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error) {
		reads++
		if !o.NativeBoot || !o.DurableRebuildHeld || o.CompletedTargetMigrationID != previousActivation {
			t.Fatalf("invalid identity request: %+v", o)
		}
		return &got, nil
	}
	boot, err := verifier("gce-vm")
	if err != nil {
		t.Fatal(err)
	}
	verify := boot.retirementVerifier(read)
	for _, bad := range []TerminalTarget{
		{Slug: "bob", MigrationID: previousActivation},
		{Slug: "alice", MigrationID: "mig-rebuild-" + strings.Repeat("a", 63)},
		{Slug: "alice", MigrationID: "mig-rebuild-" + strings.Repeat("g", 64)},
		{Slug: "alice", MigrationID: "mig-builder-activate-other-g16"},
		{Slug: "alice", MigrationID: "mig-builder-activate-b-retained-g016"},
		{Slug: "alice", MigrationID: "mig-builder-activate-b-retained-g17"},
		{Slug: "alice", MigrationID: "mig-builder-activate-b-retained-g18"},
		{Slug: "alice", MigrationID: "surge-b-retained-pod-a"},
	} {
		bad.CompletionStarted = boolPtr(true)
		if ok, err := verify(context.Background(), bad); err != nil || ok || reads != 0 {
			t.Fatalf("unsupported receipt reached broker: %+v", bad)
		}
	}
	target := TerminalTarget{Slug: "alice", MigrationID: previousActivation, CompletionStarted: boolPtr(true)}
	if ok, err := verify(context.Background(), target); err != nil || !ok || reads != 1 {
		t.Fatalf("confirmed target: %v %v", ok, err)
	}
	got.RetiredTargetMigrationID = "mig-builder-activate-b-retained-g15"
	if ok, err := verify(context.Background(), target); err != nil || ok {
		t.Fatal("accepted another migration")
	}
	got.RetiredTargetMigrationID = previousActivation
	rebuild := "mig-rebuild-" + strings.Repeat("a", 64)
	checkRebuild := boot.retirementVerifier(func(_ context.Context, o fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error) {
		if !o.NativeBoot || !o.DurableRebuildHeld || o.CompletedTargetMigrationID != rebuild || o.RolledBackTargetMigrationID != "" {
			t.Fatalf("wrong rebuild proof request %+v", o)
		}
		return &got, nil
	})
	r := TerminalTarget{Slug: "alice", MigrationID: rebuild, CompletionStarted: boolPtr(true)}
	if ok, err := checkRebuild(t.Context(), r); err != nil || ok {
		t.Fatal("accepted unrelated broker receipt")
	}
	got.RetiredTargetMigrationID = rebuild
	if ok, err := checkRebuild(t.Context(), r); err != nil || !ok {
		t.Fatal("refused exact rebuild proof")
	}
	r.CompletionStarted = boolPtr(false)
	if ok, err := checkRebuild(t.Context(), r); err != nil || ok {
		t.Fatal("accepted incomplete rebuild")
	}
	got.RetiredTargetMigrationID = previousActivation
	got.OwnerUID = "uid-another"
	if ok, err := verify(context.Background(), target); err == nil || ok {
		t.Fatal("accepted another owner")
	}
	cluster, err := verifier("cluster")
	if err != nil || cluster.retirementVerifier(read) != nil {
		t.Fatal("cluster boot enabled retirement")
	}
	lease = "operator-b-retained"
	operator, err := verifier("gce-vm")
	if err != nil || operator.retirementVerifier(read) != nil {
		t.Fatal("operator boot enabled retirement")
	}
}

// The TypeScript warm unmount hydrates a held target for cleanup and
// unreserves it without ever starting target completion.
func TestRetainedReturnCleanup(t *testing.T) {
	const previousReturn = "mig-builder-return-b-retained-g16"
	dir := t.TempDir()
	gate := NewGate(dir, nil)
	if _, err := gate.Ensure("pod-a", false); err != nil {
		t.Fatal(err)
	}
	req := MigrationRequest{MigrationID: previousReturn, Slug: "alice", TargetPodUID: "pod-a"}
	if _, err := gate.HydrateTarget("pod-a", req); err != nil {
		t.Fatal(err)
	}
	held, err := gate.UnreserveTarget("pod-a", req)
	if err != nil || held.TerminalTarget == nil || held.TerminalTarget.CompletionStarted == nil || *held.TerminalTarget.CompletionStarted {
		t.Fatalf("unexpected cleanup gate: %+v %v", held, err)
	}
	gen, lease := int64(17), "customer-lease"
	id := identity.UserIdentity{State: "claimed", GatewayID: "b-retained", BuilderSlug: "alice", OwnerUID: "uid-alice", Generation: &gen, LeaseID: &lease, BootMode: "prelaunch"}
	boot := BootMode{prelaunchVM: &id, PrelaunchBoot: true, UserAuthorityKey: userAllocationKey(&id)}
	s := &Supervisor{gate: gate, shutdownCtx: context.Background()}
	s.opts.PodUID = "pod-a"
	reads := 0
	s.opts.ConfirmRetiredTarget = boot.retirementVerifier(func(_ context.Context, o fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error) {
		reads++
		if o.CompletedTargetMigrationID != previousReturn {
			t.Fatalf("unexpected proof request: %+v", o)
		}
		response := id
		response.RetiredTargetMigrationID = previousReturn
		return &response, nil
	})
	for _, bad := range []TerminalTarget{
		{Slug: "alice", MigrationID: previousReturn, TargetPodUID: "pod-a"},
		{Slug: "alice", MigrationID: previousReturn, TargetPodUID: "pod-a", CompletionStarted: boolPtr(true)},
		{Slug: "alice", MigrationID: previousReturn, TargetPodUID: "other", CompletionStarted: boolPtr(false)},
		{Slug: "alice", MigrationID: "mig-builder-return-b-retained-g17", TargetPodUID: "pod-a", CompletionStarted: boolPtr(false)},
	} {
		wrong := held
		wrong.TerminalTarget = &bad
		if _, err := gate.write(wrong); err != nil {
			t.Fatal(err)
		}
		next, err := s.permitPrelaunch(wrong)
		if err != nil || next.TerminalTarget == nil || reads != 0 {
			t.Fatalf("accepted ambiguous cleanup: %+v %v", bad, err)
		}
	}
	if _, err := gate.write(held); err != nil {
		t.Fatal(err)
	}
	next, err := s.permitPrelaunch(held)
	if err != nil || next.TerminalTarget != nil || reads != 1 {
		t.Fatalf("verified cleanup not retired: %+v %v", next, err)
	}
}

func TestRetainedRolledBackActivationRequestsDistinctProof(t *testing.T) {
	gen, lease := int64(17), "customer-lease"
	id := identity.UserIdentity{State: "claimed", GatewayID: "b-retained", BuilderSlug: "alice", OwnerUID: "uid-alice", Generation: &gen, LeaseID: &lease, BootMode: "prelaunch"}
	boot := BootMode{prelaunchVM: &id, PrelaunchBoot: true, UserAuthorityKey: userAllocationKey(&id)}
	reads := 0
	verify := boot.retirementVerifier(func(_ context.Context, o fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error) {
		reads++
		if !o.NativeBoot || !o.DurableRebuildHeld || o.CompletedTargetMigrationID != "" || o.RolledBackTargetMigrationID != previousActivation {
			t.Fatalf("unexpected rolled-back proof request: %+v", o)
		}
		response := id
		response.RetiredTargetMigrationID = previousActivation
		return &response, nil
	})
	ok, err := verify(context.Background(), TerminalTarget{Slug: "alice", MigrationID: previousActivation, TargetPodUID: "pod-a", CompletionStarted: boolPtr(false)})
	if err != nil || !ok || reads != 1 {
		t.Fatalf("rolled-back activation confirmation failed: ok=%v err=%v reads=%d", ok, err, reads)
	}
}
