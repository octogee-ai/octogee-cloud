package migration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestProgressReporterForwardingAndCircuitBreaker(t *testing.T) {
	var sent []ProgressEvent
	var journaled []ProgressJournalEvent
	nowMs := int64(1000)

	rep := NewProgressReporter(
		func(_ context.Context, evt ProgressEvent) error {
			sent = append(sent, evt)
			if len(sent) == 2 {
				return errors.New("edge unreachable")
			}
			return nil
		},
		func(_ context.Context, evt ProgressJournalEvent) error {
			journaled = append(journaled, evt)
			return nil
		},
		nil,
		func() time.Time { return time.UnixMilli(nowMs) },
	)

	if err := rep.Report(context.Background(), "transfer", "running", 1000); err != nil {
		t.Fatal(err)
	}
	nowMs = 3500
	if err := rep.Report(context.Background(), "transfer", "done", 3500); err != nil {
		t.Fatal(err)
	}
	if err := rep.Report(context.Background(), "cutover", "running", 4000); err != nil {
		t.Fatal(err)
	}
	if len(journaled) != 3 || len(sent) != 2 {
		t.Fatalf("expected 3 journal events and forwarding stopped after 2nd error, got journal=%d sent=%d", len(journaled), len(sent))
	}
	if journaled[1].ElapsedMs == nil || *journaled[1].ElapsedMs != 2500 {
		t.Fatalf("expected elapsedMs=2500, got %+v", journaled[1].ElapsedMs)
	}
}

func TestPlanAndObserveSourceTransfer(t *testing.T) {
	auth := SourceTransferAuthority{
		OperationID:     "op-mig-1",
		ClaimStartedAt:  1000,
		MigrationID:     "mig-1",
		UID:             "u-alice",
		Slug:            "alice",
		SourceGatewayID: "shared-1",
		AssignmentEpoch: 2,
		Namespace:       "octogee",
		PodName:         "octogee-gateway-shared-1-abc",
		PodUID:          "pod-uid-1",
		Image:           "ghcr.io/octogee-ai/transfer@sha256:" + strings.Repeat("a", 64),
		TargetGatewayID: "shared-2",
		TargetName:      "octogee-gateway-shared-2-def",
		TargetIP:        "10.0.1.5",
		TargetIdentity:  "pod-uid-2",
	}
	var pod SourceTransferPod
	pod.Metadata.Name = auth.PodName
	pod.Metadata.Namespace = auth.Namespace
	pod.Metadata.UID = auth.PodUID
	pod.Metadata.ResourceVersion = "42"
	pod.Spec.Volumes = append(pod.Spec.Volumes, struct {
		Name     string `json:"name"`
		EmptyDir any    `json:"emptyDir,omitempty"`
	}{Name: "data", EmptyDir: map[string]any{}})
	pod.Spec.Containers = append(pod.Spec.Containers, struct {
		Name         string `json:"name"`
		VolumeMounts []struct {
			Name      string `json:"name"`
			MountPath string `json:"mountPath"`
		} `json:"volumeMounts,omitempty"`
	}{
		Name: "gateway",
		VolumeMounts: []struct {
			Name      string `json:"name"`
			MountPath string `json:"mountPath"`
		}{{Name: "data", MountPath: "/home/node"}},
	})

	plan, err := PlanSourceTransfer(auth, pod)
	if err != nil {
		t.Fatalf("PlanSourceTransfer failed: %v", err)
	}
	if len(plan.Patch) != 3 || !SourceTransferBlocksRelease(&plan.Record) {
		t.Fatalf("unexpected source transfer plan: %+v", plan)
	}

	receipt := `{"version":1,"executionId":"` + plan.Record.ExecutionID + `","migrationId":"mig-1","sourcePodUid":"pod-uid-1","status":"transferred"}`
	pod.Status = &struct {
		EphemeralContainerStatuses []struct {
			Name  string `json:"name"`
			State *struct {
				Terminated *struct {
					ExitCode int    `json:"exitCode"`
					Message  string `json:"message,omitempty"`
				} `json:"terminated,omitempty"`
				Running map[string]any `json:"running,omitempty"`
			} `json:"state,omitempty"`
		} `json:"ephemeralContainerStatuses,omitempty"`
	}{
		EphemeralContainerStatuses: []struct {
			Name  string `json:"name"`
			State *struct {
				Terminated *struct {
					ExitCode int    `json:"exitCode"`
					Message  string `json:"message,omitempty"`
				} `json:"terminated,omitempty"`
				Running map[string]any `json:"running,omitempty"`
			} `json:"state,omitempty"`
		}{
			{
				Name: plan.Record.ExecutionID,
				State: &struct {
					Terminated *struct {
						ExitCode int    `json:"exitCode"`
						Message  string `json:"message,omitempty"`
					} `json:"terminated,omitempty"`
					Running map[string]any `json:"running,omitempty"`
				}{
					Terminated: &struct {
						ExitCode int    `json:"exitCode"`
						Message  string `json:"message,omitempty"`
					}{ExitCode: 0, Message: receipt},
				},
			},
		},
	}

	obs := ObserveSourceTransfer(plan.Record, pod)
	if obs.Status != "transferred" || SourceTransferBlocksRelease(&obs) {
		t.Fatalf("expected transferred non-blocking observation, got %+v", obs)
	}
}

func TestUserHomeMigrationStateMachineAndNativeReturn(t *testing.T) {
	state := &UserHomeMigrationState{
		OperationID:     "op-1",
		MigrationID:     "mig-1",
		UID:             "u-alice",
		Slug:            "alice",
		SourceGatewayID: "shared-1",
		TargetGatewayID: "shared-2",
	}
	var phases []string
	err := RunUserHomeMigration(context.Background(), state, UserHomeMigrationHandlers{
		QuiesceSource: func(_ context.Context, _ *UserHomeMigrationState) error {
			phases = append(phases, "quiesce")
			return nil
		},
		PrepareTarget: func(_ context.Context, _ *UserHomeMigrationState) error {
			phases = append(phases, "prepare")
			return nil
		},
		TransferState: func(_ context.Context, _ *UserHomeMigrationState) error {
			phases = append(phases, "transfer")
			return nil
		},
		CommitCutover: func(_ context.Context, _ *UserHomeMigrationState) error {
			phases = append(phases, "cutover")
			return nil
		},
		VerifyTarget: func(_ context.Context, _ *UserHomeMigrationState) error {
			phases = append(phases, "verify")
			return nil
		},
		UnmountSource: func(_ context.Context, _ *UserHomeMigrationState) error {
			phases = append(phases, "unmount")
			return nil
		},
	})
	if err != nil || state.Phase != PhaseDone || len(phases) != 6 {
		t.Fatalf("unexpected migration result: phase=%s phases=%v err=%v", state.Phase, phases, err)
	}
	if err := AssertValidTransition(PhaseInit, PhaseCutover); err == nil {
		t.Fatal("expected invalid transition init -> cutover to fail")
	}

	slug := "alice"
	plan, err := PlanNativeVMReturn("op-ret", &platformstate.PlatformUserRecord{
		UID:  "u-alice",
		Slug: &slug,
	}, &platformstate.GatewayRoot{
		GatewayID:    "iso-1",
		GatewayClass: "isolated",
	}, "shared-1")
	if err != nil || !plan.ParkVM || plan.CheckpointHold {
		t.Fatalf("unexpected native return plan: %+v err=%v", plan, err)
	}
	if err := VerifyNativeReturnSourceRecoveryProof(NativeSchedulerRetirementReceipt{
		OperationID: "op-ret",
		GatewayID:   "iso-1",
		Slug:        "alice",
		AgentIDs:    []string{"octogee-alice-coach"},
		Drained:     true,
	}, "op-ret", "iso-1", "alice"); err != nil {
		t.Fatalf("VerifyNativeReturnSourceRecoveryProof failed: %v", err)
	}

	targets, err := BuildPostgresAgentStoreTargets([]platformstate.AgentStoreRecord{
		{Kind: "gateway-state", StoreID: "s1", Schema: "agent_s1"},
		{Kind: "agent", StoreID: "s2", AgentID: "octogee-alice-coach", Schema: "agent_s2"},
	}, "agent_store_01")
	if err != nil || len(targets) != 2 || targets[0].Key != "_gateway-state" {
		t.Fatalf("unexpected agent store targets: %+v err=%v", targets, err)
	}
}

func TestOnlyAutomaticBuilderMayDeferReturnCleanup(t *testing.T) {
	var m moveSession
	m.Request.ReturnLease = "builder-lease"
	m.Operation.ID = "return"
	m.Operation.Input = map[string]any{"source": "builder-activation-lease"}
	m.User.ActivationLease = platformstate.UserActivationLease{"status": "returning", "returnOperationId": "return"}
	if !m.CanStopReturn() {
		t.Fatal("automatic Builder return declined")
	}
	for _, change := range []func(*moveSession){
		func(s *moveSession) { s.User.OpenClaw.ManagedBy = "operator" },
		func(s *moveSession) { s.Request.ReturnLease = "operator-reuse" },
		func(s *moveSession) { s.Operation.Input = nil },
		func(s *moveSession) { s.Operation.ID = "other" },
	} {
		candidate := m
		change(&candidate)
		if candidate.CanStopReturn() {
			t.Fatal("admitted an operator move or mismatched return")
		}
	}
}
