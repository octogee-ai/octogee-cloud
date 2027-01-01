package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type stubWarmPoolDriver struct {
	name          string
	lastTarget    sleepdriver.GatewaySleepTarget
	lastRef       sleepdriver.SnapshotRef
	restoreResult sleepdriver.WakeResult
	restoreErr    error
	verifyErr     error
	restoreCalls  int
}

func (d *stubWarmPoolDriver) Name() string {
	if d.name != "" {
		return d.name
	}
	return sleepdriver.WarmPoolGCSDriverName
}

func (d *stubWarmPoolDriver) Freeze(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
	return sleepdriver.SnapshotRef{Driver: d.Name()}, nil
}

func (d *stubWarmPoolDriver) Restore(_ context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
	d.restoreCalls++
	d.lastTarget = target
	d.lastRef = ref
	if d.restoreErr != nil {
		return sleepdriver.WakeResult{}, d.restoreErr
	}
	return d.restoreResult, nil
}

func (d *stubWarmPoolDriver) VerifyWarmWriter(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.WakeResult) error {
	return d.verifyErr
}

func (d *stubWarmPoolDriver) DeleteSnapshot(_ context.Context, _ sleepdriver.GatewaySleepTarget, _ sleepdriver.SnapshotRef) error {
	return nil
}

func TestWarmPoolGCSWakePreservesSnapshotOnColdUpgrade(t *testing.T) {
	owner, slug := "uid-alice", "alice"
	snapURI := "gs://octogee-homes/homes/gw-alice/sleep-e5.tar.zst"
	relNum := int64(1)
	liveRel := 2

	payload := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        "sha-v2",
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        "sha-iso-v2",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "sha-edge-v2",
		},
	}

	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{
			Root: platformstate.GatewayRoot{
				GatewayID:      "gw-alice",
				GatewayClass:   "isolated",
				DesiredStatus:  "running",
				DesiredRelease: 2,
				LiveRelease:    &liveRel,
				OwnerUID:       &owner,
				BuilderSlug:    &slug,
			},
			Release: &platformstate.GatewayRelease{
				GatewayID:   "gw-alice",
				Release:     2,
				Payload:     payload,
				PayloadHash: helm.CanonicalFingerprint(payload),
			},
		},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID:       "gw-alice",
			SleepState:      platformstate.SleepStateSleeping,
			SleepDriver:     platformstate.SleepDriverWarmPoolGCS,
			SleepEpoch:      5,
			WakeMode:        platformstate.WakeModeColdUpgrade,
			SnapshotRef:     &snapURI,
			SnapshotRelease: &relNum,
			LastSeenPosts:   map[string]string{},
		},
	}

	drv := &stubWarmPoolDriver{
		name: sleepdriver.WarmPoolGCSDriverName,
		restoreResult: sleepdriver.WakeResult{
			Origin:    "http://10.4.0.99:3001",
			PodName:   "octogee-warm-slot99",
			PodUID:    "pod-uid-99",
			CacheTier: "warm",
		},
	}

	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:     store,
		Driver:    drv,
		Namespace: "gw-ns",
		Now:       func() time.Time { return time.UnixMilli(1798220001000) },
	})

	resp, status, err := orch.Wake(context.Background(), "gw-alice", WakeRequest{Reason: "http"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("Wake failed: status=%d err=%v", status, err)
	}
	if resp.Origin != "http://10.4.0.99:3001" {
		t.Fatalf("unexpected wake origin: %+v", resp)
	}
	if drv.lastRef.ID != snapURI {
		t.Fatalf("warm-pool-gcs cold_upgrade must preserve SnapshotRef.ID %q, got %q", snapURI, drv.lastRef.ID)
	}
	if drv.lastTarget.OwnerUID != owner || drv.lastTarget.BuilderSlug != slug ||
		drv.lastTarget.GatewayImage != "us-docker.pkg.dev/proj/repo/octogee-gateway:sha-iso-v2" ||
		drv.lastTarget.EdgeImage != "us-docker.pkg.dev/proj/repo/gateway-edge:sha-edge-v2" {
		t.Fatalf("unexpected warm target metadata: %+v", drv.lastTarget)
	}
}

func TestClaimDirectWarmPodAndAllocationTrigger(t *testing.T) {
	store := &fakeSleepWakeStore{}
	drv := &stubWarmPoolDriver{
		name: sleepdriver.WarmPoolGCSDriverName,
		restoreResult: sleepdriver.WakeResult{
			Origin:    "http://10.4.0.77:3001",
			PodName:   "octogee-warm-slot77",
			PodUID:    "pod-uid-77",
			CacheTier: "warm",
		},
	}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:     store,
		Driver:    drv,
		Namespace: "gw-ns",
		Now:       func() time.Time { return time.UnixMilli(1798220005000) },
	})
	var provisionedAuthGW string
	deps := &ServerDeps{
		SleepDriver:       drv,
		SleepOrchestrator: orch,
		Now:               func() time.Time { return time.UnixMilli(1798220005000) },
		ProvisionGatewayAuthSecret: func(_ context.Context, gwID, _ string) error {
			provisionedAuthGW = gwID
			return nil
		},
	}
	payload := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        "sha-v1",
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        "sha-iso-v1",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "sha-edge-v1",
		},
	}

	result := map[string]any{"uid": "uid-bob", "gatewayId": "bob-s-12345678", "outcome": "allocated", "direct": true}
	deps.claimDirectWarmPodForAllocation(context.Background(), "uid-bob", "bob-s-12345678", "lease-1", 1, "bob", 3, payload, result)

	if provisionedAuthGW != "bob-s-12345678" {
		t.Fatalf("expected auth secret provisioned before warm claim, got %q", provisionedAuthGW)
	}
	if drv.restoreCalls != 1 || drv.lastTarget.WakeMode != platformstate.WakeModeColdBoot || drv.lastTarget.BuilderSlug != "bob" || drv.lastTarget.Release != 3 {
		t.Fatalf("unexpected direct warm claim call: calls=%d target=%+v", drv.restoreCalls, drv.lastTarget)
	}
	if result["warmClaimed"] != true || result["origin"] != "http://10.4.0.77:3001" || result["podName"] != "octogee-warm-slot77" {
		t.Fatalf("unexpected allocation result after warm claim: %+v", result)
	}
	if store.ensureAwakeCalls != 1 {
		t.Fatalf("expected EnsureAwake called once, got %d", store.ensureAwakeCalls)
	}

	// Replaying ClaimDirectWarmPod when already awake under warm-pool-gcs reuses existing origin without claiming a second pod.
	origin := "http://10.4.0.77:3001"
	store.sleepState = &platformstate.GatewaySleepState{
		GatewayID:            "bob-s-12345678",
		SleepState:           platformstate.SleepStateAwake,
		SleepDriver:          platformstate.SleepDriverWarmPoolGCS,
		ActiveEndpointOrigin: &origin,
	}
	reused, err := orch.ClaimDirectWarmPod(context.Background(), platformstate.GatewayRoot{
		GatewayID:       "bob-s-12345678",
		DesiredRelease:  3,
		EphemeralWriter: map[string]any{"podName": "octogee-warm-slot77", "podUid": "pod-uid-77"},
	}, payload)
	if err != nil {
		t.Fatalf("ClaimDirectWarmPod replay: %v", err)
	}
	if drv.restoreCalls != 1 || reused.Origin != origin || reused.PodName != "octogee-warm-slot77" {
		t.Fatalf("expected replay to reuse already-awake warm pod without second Restore, calls=%d res=%+v", drv.restoreCalls, reused)
	}
}

func TestReleaseImagesFromPayloadDigestPinned(t *testing.T) {
	payload := map[string]any{
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        "sha256:aaaa1111",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "sha256:bbbb2222",
		},
	}
	gw, edge := releaseImagesFromPayload(payload)
	if gw != "us-docker.pkg.dev/proj/repo/octogee-gateway@sha256:aaaa1111" {
		t.Fatalf("gateway image = %q, want digest ref with @", gw)
	}
	if edge != "us-docker.pkg.dev/proj/repo/gateway-edge@sha256:bbbb2222" {
		t.Fatalf("edge image = %q, want digest ref with @", edge)
	}
}

func TestWarmPoolGCSWakeDoesNotPreserveNonWarmDriverSnapshotOnColdUpgrade(t *testing.T) {
	owner, slug := "uid-alice", "alice"
	snapURI := "projects/p/locations/z/snapshots/s1"
	relNum := int64(1)
	liveRel := 2
	payload := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        "sha-v2",
	}
	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{
			Root: platformstate.GatewayRoot{
				GatewayID:      "gw-alice",
				GatewayClass:   "isolated",
				DesiredStatus:  "running",
				DesiredRelease: 2,
				LiveRelease:    &liveRel,
				OwnerUID:       &owner,
				BuilderSlug:    &slug,
			},
			Release: &platformstate.GatewayRelease{
				GatewayID:   "gw-alice",
				Release:     2,
				Payload:     payload,
				PayloadHash: helm.CanonicalFingerprint(payload),
			},
		},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID:       "gw-alice",
			SleepState:      platformstate.SleepStateSleeping,
			SleepDriver:     platformstate.SleepDriverGKEPodSnapshot,
			SleepEpoch:      5,
			WakeMode:        platformstate.WakeModeColdUpgrade,
			SnapshotRef:     &snapURI,
			SnapshotRelease: &relNum,
			LastSeenPosts:   map[string]string{},
		},
	}
	drv := &stubWarmPoolDriver{
		name: sleepdriver.WarmPoolGCSDriverName,
		restoreResult: sleepdriver.WakeResult{
			Origin:    "http://10.4.0.88:3001",
			PodName:   "octogee-warm-slot88",
			PodUID:    "pod-uid-88",
			CacheTier: "warm",
		},
	}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:     store,
		Driver:    drv,
		Namespace: "gw-ns",
		Now:       func() time.Time { return time.UnixMilli(1798220001000) },
	})
	if _, status, err := orch.Wake(context.Background(), "gw-alice", WakeRequest{Reason: "http"}); err != nil || status != http.StatusOK {
		t.Fatalf("Wake failed: status=%d err=%v", status, err)
	}
	if drv.lastRef.ID != "" {
		t.Fatalf("non-warm-pool-gcs snapshot ref must be invalidated on cold_upgrade, got %q", drv.lastRef.ID)
	}
}

// TestPostgresDirectInitialIsolatedBuilderAllocation accepts the same request with tier s and no refreshOnly.
func TestHandleAllocateDirectValidationRules(t *testing.T) {
	h := handleAllocate(&ServerDeps{Now: func() time.Time { return time.UnixMilli(1798220000000) }})
	for name, body := range map[string]string{
		"tier m":       `{"leaseId":"l1","generation":1,"sizingKey":"builder-m","sizingTier":"m"}`,
		"refresh only": `{"leaseId":"l1","generation":1,"sizingKey":"builder-s","sizingTier":"s","refreshOnly":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/users/u1/isolated-gateway/allocate", strings.NewReader(body))
			req.SetPathValue("uid", "u1")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Expected leaseId, generation, sourceGatewayId") {
				t.Fatalf("status %d, want 400 naming the expected fields: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPostgresDirectInitialIsolatedBuilderAllocation(t *testing.T) {
	db := postgresAdminFixture(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	check(db.Config.PatchOrchestrator(ctx, map[string]any{
		"sizingProfiles": map[string]any{
			"builder-s": map[string]any{
				"isolation":  "isolated",
				"sizingTier": "s",
				"computer": map[string]any{
					"runtime":     "cluster",
					"homeStorage": "emptyDir",
					"homeSizeGiB": 4,
				},
			},
		},
	}, ""))

	// Brand-new admitted user with u.Gateway == nil and requested direct lease.
	uid := "uid-direct-builder"
	slug := "direct-bob"
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1000, ProvisioningStartedAt: 1000}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{
		"leaseId":         "lease-direct-1",
		"generation":      1,
		"status":          "requested",
		"entitlementTier": "builder-s",
		"sizingTier":      "s",
		"builderSlug":     slug,
		"requestedAt":     1005,
	}, platformstate.ActivationLeaseFence{}))

	payload := map[string]any{
		"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
		"imageTag":        "sha-v1",
		"profileImages": map[string]any{
			"isolated": map[string]any{
				"imageRepository": "us-docker.pkg.dev/proj/repo/octogee-gateway",
				"imageTag":        "sha-iso-v1",
			},
		},
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-docker.pkg.dev/proj/repo/gateway-edge",
			"imageTag":        "sha-edge-v1",
		},
	}

	drv := &stubWarmPoolDriver{
		name: sleepdriver.WarmPoolGCSDriverName,
		restoreResult: sleepdriver.WakeResult{
			Origin:    "http://10.4.0.88:3001",
			PodName:   "octogee-warm-slot88",
			PodUID:    "pod-uid-88",
			CacheTier: "warm",
		},
	}
	srv := NewServer(ServerDeps{
		Store:            db,
		PlatformArtifact: payload,
		SleepDriver:      drv,
		Identity: IdentityProviderFunc{Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
			if token == "k-int" {
				return VerifiedIdentity{OwnerID: "operator", Email: "operator@example.com", Operator: true, OperatorOnly: true}, nil
			}
			return VerifiedIdentity{}, errors.New("unauthorized")
		}},
		Namespace: "gw-ns",
		ReadSizingKey: func(context.Context, string) (string, error) {
			return "builder-s", nil
		},
		ProvisionGatewayAuthSecret: func(context.Context, string, string) error {
			return nil
		},
		Now: func() time.Time { return time.UnixMilli(1798220010000) },
	})

	req := httptest.NewRequest(http.MethodPost, "/api/admin/users/"+uid+"/isolated-gateway/allocate", strings.NewReader(`{"leaseId":"lease-direct-1","generation":1,"sizingKey":"builder-s","sizingTier":"s"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer k-int")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("direct allocate status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	check(json.Unmarshal(rec.Body.Bytes(), &body))
	gwID := asString(body["gatewayId"])
	if gwID == "" || body["outcome"] != "allocated" || body["direct"] != true || body["warmClaimed"] != true || body["origin"] != "http://10.4.0.88:3001" || body["activationPending"] != nil {
		t.Fatalf("unexpected direct allocate body: %+v", body)
	}

	u, err := db.Users.Get(ctx, uid)
	check(err)
	if u.Gateway == nil || u.Gateway.GatewayID != gwID || u.Gateway.GatewayProfile != "isolated" {
		t.Fatalf("expected user.gateway directly bound to %s, got %+v", gwID, u.Gateway)
	}
	if u.ActivationLease == nil || u.ActivationLease["status"] != "active" {
		t.Fatalf("expected activationLease immediately active after direct warm claim, got %+v", u.ActivationLease)
	}
	root, err := db.Gateways.GetRoot(ctx, gwID)
	check(err)
	if root == nil || root.LiveRelease == nil || *root.LiveRelease != 1 {
		t.Fatalf("expected liveRelease=1 after direct warm claim, got %+v", root)
	}
	a, err := db.Gateways.GetAssignment(ctx, gwID, uid)
	check(err)
	if a == nil || a.State != "serving" || a.Source != "onboarding" || a.Slug != slug {
		t.Fatalf("expected direct serving onboarding assignment, got %+v", a)
	}
	ss, err := db.SleepState.Get(ctx, gwID)
	check(err)
	if ss == nil || ss.SleepState != platformstate.SleepStateAwake || ss.SleepDriver != platformstate.SleepDriverWarmPoolGCS {
		t.Fatalf("expected awake warm-pool-gcs sleep state, got %+v", ss)
	}
}

func TestWarmWakeAdmissionRequiresArchiveAndDriver(t *testing.T) {
	const id = "gw-a"
	ref := "gs://homes/homes/gw-a/sleep-e2.tar.zst"
	for _, tc := range []struct {
		name   string
		ref    *string
		driver *stubWarmPoolDriver
	}{
		{"missing archive", nil, &stubWarmPoolDriver{}},
		{"blank archive", new("  "), &stubWarmPoolDriver{}},
		{"missing driver", &ref, nil},
		{"other driver", &ref, &stubWarmPoolDriver{name: platformstate.SleepDriverGKEPodSnapshot}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := &platformstate.GatewaySleepState{GatewayID: id, SleepState: platformstate.SleepStateSleeping, SleepDriver: platformstate.SleepDriverWarmPoolGCS, SleepEpoch: 2, SnapshotRef: tc.ref, WakeMode: platformstate.WakeModeSnapshot}
			store := &fakeSleepWakeStore{precondition: &WakePreconditionState{Root: isolatedRootFixture(id, "running")}, sleepState: row}
			wake := func(d sleepdriver.SandboxSleepDriver) (int, error) {
				o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: d})
				_, status, err := o.Wake(t.Context(), id, WakeRequest{Reason: "admin"})
				return status, err
			}
			var d sleepdriver.SandboxSleepDriver
			if tc.driver != nil {
				d = tc.driver
			}
			if status, err := wake(d); status != http.StatusConflict || err == nil || row.SleepState != platformstate.SleepStateSleeping || row.SleepEpoch != 2 || row.SnapshotRef != tc.ref || store.beginWakeCalls != 0 || tc.driver != nil && tc.driver.restoreCalls != 0 {
				t.Fatalf("expected refusal before wake: status=%d err=%v row=%+v", status, err, row)
			}
			row.SnapshotRef = &ref
			warm := &stubWarmPoolDriver{restoreResult: sleepdriver.WakeResult{Origin: "http://10.0.0.55:3001", PodName: "octogee-warm-slot2", PodUID: "uid-2"}}
			if status, err := wake(warm); status != http.StatusOK || err != nil || warm.lastRef.ID != ref || row.SleepState != platformstate.SleepStateAwake || store.commitAwakeCalls != 1 {
				t.Fatalf("valid wake status=%d err=%v row=%+v", status, err, row)
			}
		})
	}
}
