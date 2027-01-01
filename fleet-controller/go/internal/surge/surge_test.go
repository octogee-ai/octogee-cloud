package surge

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testKeyPair(t *testing.T) (privPEM string, pubPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p8, _ := x509.MarshalPKCS8PrivateKey(priv)
	spki, _ := x509.MarshalPKIXPublicKey(pub)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))
}

func TestOrchestrateSurgeHandoffAndRuntimeClient(t *testing.T) {
	privPEM, pubPEM := testKeyPair(t)
	var calledPaths []string

	client := &SurgeRuntimeClient{
		PrivateKey: privPEM,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calledPaths = append(calledPaths, req.URL.Path)
			raw, _ := io.ReadAll(req.Body)
			rec := httptest.NewRecorder()
			var signed struct {
				MigrationID string `json:"migrationId"`
			}
			_ = json.Unmarshal(raw, &signed)
			if len(raw) == 0 || !heartbeat.VerifyFleetHTTPRequest(pubPEM, heartbeat.FleetHTTPRequest{Method: req.Method, Path: req.URL.Path, JobID: heartbeat.GatewayScopedJobID(signed.MigrationID, "shared-1"), RawBody: string(raw)}, req.Header.Get(heartbeat.SignatureHeader), time.Now().UnixMilli()) {
				t.Errorf("%s %s is not signed by the fleet key", req.Method, req.URL.Path)
			}
			rec.WriteHeader(200)
			if req.URL.Path == "/scheduler/shared-1" {
				var body struct {
					OperationID string `json:"migrationId"`
					Phase       string `json:"phase"`
				}
				_ = json.Unmarshal(raw, &body)
				var snapshot *SchedulerSnapshot
				if body.Phase == "export" {
					snapshot = &SchedulerSnapshot{Version: 1, OperationID: body.OperationID, AgentIDs: []string{"octogee-alice-coach"}, Jobs: []any{}, Scratch: []any{}}
				}
				_ = json.NewEncoder(rec).Encode(SchedulerMigrationResult{
					Snapshot:    snapshot,
					OperationID: body.OperationID,
					Phase:       body.Phase,
					Drained:     true,
					AgentIDs:    []string{"octogee-alice-coach"},
				})
			} else {
				_, _ = rec.Write([]byte(`{"ok":true}`))
			}
			return rec.Result(), nil
		}),
	}

	owner := "surge-shared-1-pod-new"
	var completed, transferred bool
	outcome, err := OrchestrateSurgeHandoff(context.Background(), SurgeHandoffDeps{
		ListPods: func(_ context.Context, _ string) (SurgePodSnapshot, error) {
			return SurgePodSnapshot{
				ObservedPodUIDs: []string{"pod-old", "pod-new"},
				Pods: []SurgePod{
					{UID: "pod-old", Name: "gw-old", PodIP: "10.1.0.1", Image: "repo:old", Ready: true},
					{UID: "pod-new", Name: "gw-new", PodIP: "10.1.0.2", Image: "repo:new", Ready: false},
				},
			}, nil
		},
		ReadPodHealth: func(_ context.Context, _ SurgePod, _ string) (*SurgePodHealth, error) {
			return &SurgePodHealth{
				Status:                   "ready",
				Version:                  "v2",
				FleetSignatureCapability: "gateway-scoped",
				PrelaunchState:           "none",
			}, nil
		},
		ReadAssignments: func(_ context.Context, _ string) ([]SurgeAssignment, error) {
			return []SurgeAssignment{
				{UID: "u-alice", Slug: "alice", State: "quiescing", UpdatedByOperationID: &owner, Epoch: 1, UpdatedAt: 100},
			}, nil
		},
		TransferUser: func(_ context.Context, req SurgeUserTransferReq) error {
			transferred = req.Slug == "alice" && req.MigrationID == owner
			return nil
		},
		Scheduler: client.CallSchedulerMigration,
		CompleteHandoff: func(_ context.Context, gwID string, target SurgePod, migID string) error {
			completed = true
			return client.CompleteSurgeHandoff(context.Background(), target, gwID, migID)
		},
	}, "shared-1", "repo:new")
	if err != nil {
		t.Fatalf("OrchestrateSurgeHandoff failed: %v", err)
	}
	if !transferred || !completed || outcome.TargetPodUID != "pod-new" || len(outcome.TransferredSlugs) != 1 || outcome.TransferredSlugs[0] != "alice" {
		t.Fatalf("unexpected surge handoff outcome: %+v completed=%v", outcome, completed)
	}
	if len(calledPaths) != 3 {
		t.Fatalf("expected export + stage + complete-surge-handoff calls, got %v", calledPaths)
	}
}

func TestRecoverAbandonedSurgeSchedulerSource(t *testing.T) {
	formerUID := "11111111-1111-1111-1111-111111111111"
	owner := "surge-shared-1-" + formerUID
	srcPod := SurgePod{UID: "22222222-2222-2222-2222-222222222222", Name: "pod-src", PodIP: "10.1.0.5", Ready: true}
	assignment := SurgeAssignment{
		UID:                  "u-alice",
		Slug:                 "alice",
		State:                "quiescing",
		Epoch:                3,
		UpdatedAt:            500,
		UpdatedByOperationID: &owner,
	}

	proof, err := RecoverAbandonedSurgeSchedulerSource(context.Background(), SurgeHandoffDeps{
		ReadAssignments: func(_ context.Context, _ string) ([]SurgeAssignment, error) {
			return []SurgeAssignment{assignment}, nil
		},
		ListPods: func(_ context.Context, _ string) (SurgePodSnapshot, error) {
			return SurgePodSnapshot{
				ObservedPodUIDs: []string{srcPod.UID},
				Pods:            []SurgePod{srcPod},
			}, nil
		},
		ReadPodHealth: func(_ context.Context, _ SurgePod, _ string) (*SurgePodHealth, error) {
			return &SurgePodHealth{
				Status:                   "ready",
				Version:                  "v1",
				FleetSignatureCapability: "gateway-scoped",
				HandoffReleased:          true,
				PrelaunchState:           "none",
				MountedCustomers:         []string{"alice"},
			}, nil
		},
		Scheduler: func(_ context.Context, req SchedulerMigrationReq) (*SchedulerMigrationResult, error) {
			res := &SchedulerMigrationResult{
				OperationID: req.OperationID,
				Phase:       req.Phase,
				Drained:     true,
				AgentIDs:    []string{"octogee-alice-coach"},
			}
			if req.Phase == "export" {
				res.Snapshot = &SchedulerSnapshot{
					Version:     1,
					OperationID: req.OperationID,
					AgentIDs:    []string{"octogee-alice-coach"},
				}
			}
			return res, nil
		},
	}, SurgeSchedulerSourceRecoveryInput{
		GatewayID:  "shared-1",
		Assignment: assignment,
		SourcePod:  srcPod,
	})
	if err != nil || proof.Phase != "resume" || len(proof.AgentIDs) != 1 {
		t.Fatalf("RecoverAbandonedSurgeSchedulerSource failed: proof=%+v err=%v", proof, err)
	}
}

func TestCrashLoopEvictionBudgetAndRollQualification(t *testing.T) {
	allowed, count := CrashLoopEvictionDecision(map[string]any{"imageTag": "t1", "count": float64(2)}, "t1")
	if !allowed || count != 3 {
		t.Fatalf("expected 3rd eviction allowed, got allowed=%v count=%d", allowed, count)
	}
	allowed, count = CrashLoopEvictionDecision(map[string]any{"imageTag": "t1", "count": float64(3)}, "t1")
	if allowed || count != 3 {
		t.Fatalf("expected 4th eviction denied at budget=3, got allowed=%v count=%d", allowed, count)
	}
	allowed, count = CrashLoopEvictionDecision(map[string]any{"imageTag": "t1", "count": float64(3)}, "t2")
	if !allowed || count != 1 {
		t.Fatalf("expected new imageTag to reset budget, got allowed=%v count=%d", allowed, count)
	}

	live := 1
	slug := "alice"
	opID := UserActivateOperationID("iso-1", 4)
	qual := QualifyUserActivationRollRecovery(UserActivationRollRecoveryRecords{
		Gateway: platformstate.GatewayRoot{
			GatewayID:      "iso-1",
			GatewayClass:   "isolated",
			DesiredStatus:  "running",
			LiveRelease:    &live,
			DesiredRelease: 2,
		},
		Operation: platformstate.OperationRecord{
			ID:     opID,
			Kind:   "migrate-user",
			Status: "pending",
			Input: map[string]any{
				"uid":           "u-alice",
				"userSlug":      "alice",
				"fromGatewayId": "shared-1",
				"toGatewayId":   "iso-1",
			},
			SchedulerHandoff: map[string]any{"migrationId": "mig-1"},
		},
		User: &platformstate.PlatformUserRecord{
			UID:  "u-alice",
			Slug: &slug,
			Gateway: &platformstate.IsolatedGatewayMirror{
				GatewayID: "shared-1",
			},
			ActivationLease: platformstate.UserActivationLease{
				"leaseId":    "lease-4",
				"generation": float64(4),
			},
		},
		SourceRoot: &platformstate.GatewayRoot{GatewayID: "shared-1", GatewayClass: "shared"},
		SourceAssignment: &platformstate.GatewayAssignment{
			GatewayID:            "shared-1",
			UID:                  "u-alice",
			Slug:                 "alice",
			State:                "quiescing",
			Epoch:                2,
			UpdatedByOperationID: &opID,
		},
	})
	if qual == nil || qual.Generation != 4 || qual.SourceEpoch != 2 {
		t.Fatalf("expected roll recovery qualification, got %+v", qual)
	}
}

func TestMoveDrainRequiresScopedIdleProof(t *testing.T) {
	priv, pub := testKeyPair(t)
	now := time.Now()
	at := MoveEndpoint{GatewayID: "shared-a", MigrationID: "mig-fixture", Slug: "lin", Pod: SurgePod{UID: "pod-a", PodIP: "10.0.0.1"}}
	for _, tc := range []struct {
		payload  string
		busy, ok bool
	}{
		{`"drained":true,"runningCount":0`, false, true},
		{`"drained":false,"runningCount":2`, true, false},
		{`"drained":false,"runningCount":0`, true, false},
		{`"drained":true,"runningCount":1`, false, false},
		{`"runningCount":0`, false, false},
		{`"drained":false`, false, false},
		{`"drained":false,"runningCount":-1`, false, false},
	} {
		for _, pre := range []bool{false, true} {
			client := SurgeRuntimeClient{PrivateKey: priv, Now: func() time.Time { return now }, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				proof := heartbeat.FleetHTTPRequest{Method: "POST", Path: "/quiesce/shared-a", JobID: heartbeat.GatewayScopedJobID(at.MigrationID, at.GatewayID), RawBody: string(body)}
				if err != nil || req.URL.Path != proof.Path || !heartbeat.VerifyFleetHTTPRequest(pub, proof, req.Header.Get(heartbeat.SignatureHeader), now.UnixMilli()) {
					t.Fatal("invalid signed quiesce request")
				}
				want := 90 * time.Second
				if pre {
					want = 60 * time.Second
				}
				deadline, set := req.Context().Deadline()
				if !set || time.Until(deadline) > want || time.Until(deadline) < want-time.Second {
					t.Fatal("unbounded quiesce transport")
				}
				rec := httptest.NewRecorder()
				rec.WriteString(`{"migrationId":"mig-fixture","slug":"lin",` + tc.payload + `}`)
				return rec.Result(), nil
			})}
			err := client.Drain(t.Context(), at, pre)
			if (err == nil) != tc.ok || errors.Is(err, ErrDrainPending) != tc.busy {
				t.Fatalf("unexpected decision for %s: %v", tc.payload, err)
			}
		}
	}
}

func TestSelectSurgeSourceAndTargetAndEmptyRosterHandoff(t *testing.T) {
	if _, _, err := SelectSurgeSourceAndTarget(SurgePodSnapshot{
		Pods: []SurgePod{
			{UID: "term-1", Ready: true, Terminating: true},
			{UID: "src-1", Ready: true, Image: "repo:old"},
			{UID: "dst-1", Ready: false, Image: "repo:new"},
		},
	}, "repo:new"); err == nil {
		t.Fatal("expected terminating pod in snapshot to be rejected when pod count mismatches")
	}

	src, dst, err := SelectSurgeSourceAndTarget(SurgePodSnapshot{
		Pods: []SurgePod{
			{UID: "src-1", Ready: true, Image: "repo:old"},
			{UID: "dst-1", Ready: false, Image: "repo:new"},
		},
	}, "repo:new")
	if err != nil || src == nil || src.UID != "src-1" || dst == nil || dst.UID != "dst-1" {
		t.Fatalf("unexpected selection: src=%+v dst=%+v err=%v", src, dst, err)
	}

	if _, _, err := SelectSurgeSourceAndTarget(SurgePodSnapshot{
		Pods: []SurgePod{
			{UID: "src-1", Ready: true, Image: "repo:old"},
			{UID: "dst-1", Ready: false, CrashLooping: true, Image: "repo:new"},
		},
	}, "repo:new"); err == nil {
		t.Fatal("expected crashlooping target to be rejected")
	}

	if _, _, err := SelectSurgeSourceAndTarget(SurgePodSnapshot{
		Pods: []SurgePod{
			{UID: "src-1", Ready: true, Image: "repo:old"},
			{UID: "dst-1", Ready: false, Image: "repo:wrong"},
		},
	}, "repo:new"); err == nil {
		t.Fatal("expected wrong desiredImage target to be rejected")
	}

	completed := false
	outcome, err := OrchestrateSurgeHandoff(context.Background(), SurgeHandoffDeps{
		ListPods: func(context.Context, string) (SurgePodSnapshot, error) {
			return SurgePodSnapshot{
				ObservedPodUIDs: []string{"dst-1"},
				Pods:            []SurgePod{{UID: "dst-1", Name: "gw-dst", PodIP: "10.0.0.2", Image: "repo:new", Ready: false}},
			}, nil
		},
		ReadPodHealth: func(context.Context, SurgePod, string) (*SurgePodHealth, error) {
			return &SurgePodHealth{Status: "ready", Version: "v2", FleetSignatureCapability: "gateway-scoped"}, nil
		},
		ReadAssignments: func(context.Context, string) ([]SurgeAssignment, error) {
			return nil, nil
		},
		CompleteHandoff: func(_ context.Context, gwID string, target SurgePod, migID string) error {
			completed = gwID == "shared-empty" && target.UID == "dst-1" && migID == "surge-shared-empty-dst-1"
			return nil
		},
	}, "shared-empty", "repo:new")
	if err != nil || !completed || outcome == nil || outcome.TargetPodUID != "dst-1" || len(outcome.TransferredSlugs) != 0 {
		t.Fatalf("empty-roster surge handoff failed: outcome=%+v completed=%v err=%v", outcome, completed, err)
	}

	if err := AssertSurgeAssignmentCoverage([]SurgeAssignment{
		{UID: "u1", Slug: "alice"},
		{UID: "u1", Slug: "bob"},
	}); err == nil {
		t.Fatal("expected duplicate uid rejection")
	}
	if err := AssertSurgeAssignmentCoverage([]SurgeAssignment{
		{UID: "u1", Slug: "alice"},
		{UID: "u2", Slug: "alice"},
	}); err == nil {
		t.Fatal("expected duplicate slug rejection")
	}
}

func TestRecoverAbandonedSurgeSchedulerSourceGuards(t *testing.T) {
	if !IsSurgeSchedulerAlreadyResumed(errors.New("Cron migration already resumed")) {
		t.Fatal("expected plain resumed message to match")
	}
	if !IsSurgeSchedulerAlreadyResumed(&SchedulerError{Status: 500, Code: "scheduler migration failed", Message: "Cron migration already resumed"}) {
		t.Fatal("expected structured 500 scheduler error to match")
	}
	if IsSurgeSchedulerAlreadyResumed(&SchedulerError{Status: 409, Code: "scheduler migration failed", Message: "Cron migration already resumed"}) {
		t.Fatal("unexpected match for non-500 scheduler error")
	}

	formerUID := "11111111-1111-1111-1111-111111111111"
	fwdUID := "33333333-3333-3333-3333-333333333333"
	owner := "surge-shared-1-" + formerUID
	a := SurgeAssignment{
		UID:                        "u1",
		Slug:                       "alice",
		State:                      "quiescing",
		Epoch:                      2,
		UpdatedAt:                  500,
		UpdatedByOperationID:       &owner,
		SharedSurgeForwardRecovery: map[string]any{"targetPodUid": fwdUID},
	}
	if SurgeSchedulerOperationID("shared-1", a, formerUID) != SurgeSchedulerOperationID("shared-1", SurgeAssignment{UID: "u1", Slug: "alice", Epoch: 2, UpdatedAt: 500}, fwdUID) {
		t.Fatal("expected SharedSurgeForwardRecovery.targetPodUid to determine scheduler operation ID")
	}

	srcPod := SurgePod{UID: "22222222-2222-2222-2222-222222222222", Name: "pod-src", PodIP: "10.1.0.5", Ready: true}
	standby := SurgePod{UID: "44444444-4444-4444-4444-444444444444", Name: "pod-dst", PodIP: "10.1.0.6", Ready: false}

	badOwner := "migrate-user-1"
	if _, err := RecoverAbandonedSurgeSchedulerSource(context.Background(), SurgeHandoffDeps{
		Scheduler: func(context.Context, SchedulerMigrationReq) (*SchedulerMigrationResult, error) {
			t.Fatal("scheduler must not be called with non-surge owner")
			return nil, nil
		},
	}, SurgeSchedulerSourceRecoveryInput{
		GatewayID:  "shared-1",
		Assignment: SurgeAssignment{UID: "u1", Slug: "alice", State: "quiescing", UpdatedAt: 500, UpdatedByOperationID: &badOwner},
		SourcePod:  srcPod,
	}); err == nil {
		t.Fatal("expected non-surge owner rejection")
	}

	if _, err := RecoverAbandonedSurgeSchedulerSource(context.Background(), SurgeHandoffDeps{
		ReadAssignments: func(context.Context, string) ([]SurgeAssignment, error) {
			return []SurgeAssignment{{UID: "u1", Slug: "alice", State: "quiescing", Epoch: 2, UpdatedAt: 500, UpdatedByOperationID: &owner}}, nil
		},
		ListPods: func(context.Context, string) (SurgePodSnapshot, error) {
			return SurgePodSnapshot{ObservedPodUIDs: []string{srcPod.UID, standby.UID}, Pods: []SurgePod{srcPod, standby}}, nil
		},
		ReadPodHealth: func(context.Context, SurgePod, string) (*SurgePodHealth, error) {
			return &SurgePodHealth{Status: "ready", HandoffReleased: true, FleetSignatureCapability: "gateway-scoped"}, nil
		},
		Scheduler: func(_ context.Context, req SchedulerMigrationReq) (*SchedulerMigrationResult, error) {
			return &SchedulerMigrationResult{
				OperationID: req.OperationID,
				Phase:       req.Phase,
				Drained:     true,
				AgentIDs:    []string{"octogee-bob-coach"},
				Snapshot:    &SchedulerSnapshot{Version: 1, OperationID: req.OperationID, AgentIDs: []string{"octogee-bob-coach"}},
			}, nil
		},
	}, SurgeSchedulerSourceRecoveryInput{
		GatewayID:     "shared-1",
		Assignment:    SurgeAssignment{UID: "u1", Slug: "alice", State: "quiescing", Epoch: 2, UpdatedAt: 500, UpdatedByOperationID: &owner},
		SourcePod:     srcPod,
		StandbyTarget: &standby,
	}); err == nil {
		t.Fatal("expected foreign agent scope rejection")
	}

	var calls int
	if _, err := RecoverAbandonedSurgeSchedulerSource(context.Background(), SurgeHandoffDeps{
		ReadAssignments: func(context.Context, string) ([]SurgeAssignment, error) {
			state := "quiescing"
			if calls > 0 {
				state = "serving"
			}
			return []SurgeAssignment{{UID: "u1", Slug: "alice", State: state, Epoch: 2, UpdatedAt: 500, UpdatedByOperationID: &owner}}, nil
		},
		ListPods: func(context.Context, string) (SurgePodSnapshot, error) {
			return SurgePodSnapshot{ObservedPodUIDs: []string{srcPod.UID}, Pods: []SurgePod{srcPod}}, nil
		},
		ReadPodHealth: func(context.Context, SurgePod, string) (*SurgePodHealth, error) {
			return &SurgePodHealth{Status: "ready", HandoffReleased: true, FleetSignatureCapability: "gateway-scoped"}, nil
		},
		Scheduler: func(_ context.Context, req SchedulerMigrationReq) (*SchedulerMigrationResult, error) {
			calls++
			return &SchedulerMigrationResult{
				OperationID: req.OperationID,
				Phase:       req.Phase,
				Drained:     true,
				AgentIDs:    []string{"octogee-alice-coach"},
				Snapshot:    &SchedulerSnapshot{Version: 1, OperationID: req.OperationID, AgentIDs: []string{"octogee-alice-coach"}},
			}, nil
		},
	}, SurgeSchedulerSourceRecoveryInput{
		GatewayID:  "shared-1",
		Assignment: SurgeAssignment{UID: "u1", Slug: "alice", State: "quiescing", Epoch: 2, UpdatedAt: 500, UpdatedByOperationID: &owner},
		SourcePod:  srcPod,
	}); err == nil {
		t.Fatal("expected custody drift during export to abort before resume")
	}

	sameOwner := "surge-shared-1-" + srcPod.UID
	proof, err := RecoverAbandonedSurgeSchedulerSource(context.Background(), SurgeHandoffDeps{
		ReadAssignments: func(context.Context, string) ([]SurgeAssignment, error) {
			return []SurgeAssignment{{UID: "u1", Slug: "alice", State: "quiescing", Epoch: 2, UpdatedAt: 500, UpdatedByOperationID: &sameOwner}}, nil
		},
		ListPods: func(context.Context, string) (SurgePodSnapshot, error) {
			return SurgePodSnapshot{ObservedPodUIDs: []string{srcPod.UID}, Pods: []SurgePod{srcPod}}, nil
		},
		ReadPodHealth: func(context.Context, SurgePod, string) (*SurgePodHealth, error) {
			return &SurgePodHealth{Status: "ready", HandoffReleased: true, FleetSignatureCapability: "gateway-scoped"}, nil
		},
		Scheduler: func(_ context.Context, req SchedulerMigrationReq) (*SchedulerMigrationResult, error) {
			if req.Phase != "activate" {
				t.Fatalf("expected activate phase when targetUID == SourcePod.UID, got %q", req.Phase)
			}
			return &SchedulerMigrationResult{
				OperationID: req.OperationID,
				Phase:       req.Phase,
				Drained:     true,
				AgentIDs:    []string{"octogee-alice-coach"},
			}, nil
		},
	}, SurgeSchedulerSourceRecoveryInput{
		GatewayID:  "shared-1",
		Assignment: SurgeAssignment{UID: "u1", Slug: "alice", State: "quiescing", Epoch: 2, UpdatedAt: 500, UpdatedByOperationID: &sameOwner},
		SourcePod:  srcPod,
	})
	if err != nil || proof == nil || proof.Phase != "activate" {
		t.Fatalf("expected activate recovery when source == target pod: proof=%+v err=%v", proof, err)
	}
}

func TestCrashLoopEvictionDecisionMalformed(t *testing.T) {
	if allowed, count := CrashLoopEvictionDecision(nil, "t1"); !allowed || count != 1 {
		t.Fatalf("expected nil record to allow count=1, got allowed=%v count=%d", allowed, count)
	}
	if allowed, count := CrashLoopEvictionDecision(map[string]any{"imageTag": "t1", "count": -5}, "t1"); !allowed || count != 1 {
		t.Fatalf("expected negative count to reset to 1, got allowed=%v count=%d", allowed, count)
	}
	if allowed, count := CrashLoopEvictionDecision(map[string]any{"imageTag": "t1", "count": "bad"}, "t1"); !allowed || count != 1 {
		t.Fatalf("expected non-numeric count to reset to 1, got allowed=%v count=%d", allowed, count)
	}
}
