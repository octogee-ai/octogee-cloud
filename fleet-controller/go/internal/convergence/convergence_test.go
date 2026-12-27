package convergence

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func intPtr(v int) *int       { return &v }
func strPtr(s string) *string { return &s }

func TestPlanGatewayConvergence(t *testing.T) {
	gw := platformstate.GatewayRoot{
		GatewayID:      "shared-1",
		GatewayClass:   "shared",
		DesiredStatus:  "running",
		DesiredRelease: 2,
		LiveRelease:    intPtr(1),
	}
	artifact := &ReleasePayload{
		ImageRepository: "ghcr.io/octogee-ai/gateway",
		ImageTag:        "sha-v2",
	}

	act, err := PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway:  gw,
		Artifact: nil,
	})
	if err != nil || act.Kind != ActionHoldMissingRelease {
		t.Fatalf("expected hold-missing-release, got %+v err=%v", act, err)
	}

	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway:  gw,
		Artifact: artifact,
		Helm:     &ObservedHelmInstance{ImageRepository: "ghcr.io/octogee-ai/gateway", ImageTag: "sha-v1", Replicas: intPtr(1)},
	})
	if err != nil || act.Kind != ActionUpsert || act.Replicas != 1 {
		t.Fatalf("expected upsert replicas=1 on image drift, got %+v err=%v", act, err)
	}

	gwSameRelease := gw
	gwSameRelease.LiveRelease = intPtr(2)
	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway:                 gwSameRelease,
		Artifact:                artifact,
		DesiredChartFingerprint: "chart-v2",
		Helm:                    &ObservedHelmInstance{ImageRepository: "ghcr.io/octogee-ai/gateway", ImageTag: "sha-v1", Replicas: intPtr(1), ChartFingerprint: "chart-v1"},
	})
	if err != nil || act.Kind != ActionHoldUnreleasedChart {
		t.Fatalf("expected hold-unreleased-chart when liveRelease == desiredRelease, got %+v err=%v", act, err)
	}

	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway:         gw,
		Artifact:        artifact,
		Helm:            &ObservedHelmInstance{ImageRepository: "ghcr.io/octogee-ai/gateway", ImageTag: "sha-v2", Replicas: intPtr(1)},
		DeploymentReady: true,
	})
	if err != nil || act.Kind != ActionMarkLive {
		t.Fatalf("expected mark-live when deployment is ready on new release, got %+v err=%v", act, err)
	}

	gwRetired := gw
	gwRetired.DesiredStatus = "retired"
	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway: gwRetired,
		Helm:    &ObservedHelmInstance{},
	})
	if err != nil || act.Kind != ActionUninstall {
		t.Fatalf("expected uninstall for retired gateway without blocking policy, got %+v err=%v", act, err)
	}
}

func TestDeploymentIntentFingerprintIgnoresWorkloadIdentityAnnotation(t *testing.T) {
	optsA := helm.UpsertInstanceOpts{
		Namespace:       "octogee",
		GatewayID:       "iso-1",
		ImageRepository: "ghcr.io/octogee-ai/gateway",
		ImageTag:        "sha-1",
		ServiceAccount: &kube.GatewayServiceAccountSpec{
			Create:      true,
			Name:        "octogee-gw-iso-1",
			Annotations: map[string]string{kube.WorkloadIdentityAnnotation: "sa@example.invalid"},
		},
	}
	optsB := optsA
	optsB.ServiceAccount = &kube.GatewayServiceAccountSpec{Create: true, Name: "octogee-gw-iso-1"}
	if GatewayDeploymentIntentFingerprint(optsA) != GatewayDeploymentIntentFingerprint(optsB) {
		t.Fatal("expected workload identity annotation to be sanitized from deployment intent fingerprint")
	}

}

func TestRetiredSlotVerdict(t *testing.T) {
	vRearm := classifyRetiredSlot(
		"shared-2",
		&platformstate.GatewayRoot{
			GatewayID:       "shared-2",
			GatewayClass:    "shared",
			DesiredStatus:   "retired",
			RetirementClaim: map[string]any{"version": float64(3)},
		},
		&platformstate.OperationRecord{
			Kind:   "retire-gateway",
			Status: "failed",
			Error:  strPtr("gateway workload still terminating: pod/x"),
			Input:  map[string]any{"retirementClaimVersion": float64(3)},
		},
		false,
		true,
		nil,
		nil,
	)
	if vRearm != verdictRearm {
		t.Fatalf("expected verdictRearm, got %s", vRearm)
	}

	vDel := classifyRetiredSlot(
		"shared-2",
		&platformstate.GatewayRoot{
			GatewayID:       "shared-2",
			GatewayClass:    "shared",
			DesiredStatus:   "retired",
			RetirementClaim: map[string]any{"version": float64(3)},
		},
		&platformstate.OperationRecord{
			Kind:   "retire-gateway",
			Status: "succeeded",
			Input:  map[string]any{"retirementClaimVersion": float64(3)},
		},
		false,
		true,
		nil,
		nil,
	)
	if vDel != verdictDelete {
		t.Fatalf("expected verdictDelete, got %s", vDel)
	}
}

type fakeSharedRunner struct {
	obs   *helm.SharedInstallationObservation
	match bool
}

func (f fakeSharedRunner) ReadDeployedInstances(_ context.Context, _ string) (map[string]helm.HelmInstance, error) {
	return nil, nil
}
func (f fakeSharedRunner) ReadDeployedInstance(_ context.Context, _, _ string) (*helm.HelmInstance, error) {
	return nil, nil
}
func (f fakeSharedRunner) UpsertInstance(_ context.Context, _ helm.UpsertInstanceOpts) error {
	return nil
}
func (f fakeSharedRunner) RemoveInstance(_ context.Context, _, _ string) error { return nil }
func (f fakeSharedRunner) ListPendingReleases(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (f fakeSharedRunner) RecoverRelease(_ context.Context, _, _ string) (string, error) {
	return "", nil
}
func (f fakeSharedRunner) ReadSharedInstallation(_ context.Context, _, _ string, _ bool) (*helm.SharedInstallationObservation, error) {
	return f.obs, nil
}
func (f fakeSharedRunner) MatchesDeployedManifest(_ context.Context, _ helm.UpsertInstanceOpts, _ int) (bool, error) {
	return f.match, nil
}

func TestVerifyObservedSharedRelease(t *testing.T) {
	okBool := true
	digest := "v1@sha256:" + strings.Repeat("a", 64)
	sel, matched, err := VerifyObservedSharedRelease(
		context.Background(),
		fakeSharedRunner{match: true},
		"shared-1",
		helm.UpsertInstanceOpts{ChartFingerprint: "cf-1", DeploymentIntentFingerprint: "dif-1"},
		true,
		&helm.SharedInstallationObservation{
			SoftwareMatches: &okBool,
			Instance: helm.HelmInstance{
				GatewayID:                   "shared-1",
				Image:                       helm.ImageSpec{Repository: "repo", Tag: digest},
				ChartFingerprint:            "cf-1",
				DeploymentIntentFingerprint: "dif-1",
				SharedRuntimeIntent:         &helm.SharedRuntimeIntentReceipt{Fingerprint: "v1:" + strings.Repeat("b", 64), HelmRevision: 5},
			},
		},
	)
	if err != nil || !matched || sel.HelmRevision != 5 {
		t.Fatalf("expected verified shared release, sel=%+v matched=%v err=%v", sel, matched, err)
	}
}

func TestDeploymentIntentMatchesSharedController(t *testing.T) {
	opts := helm.UpsertInstanceOpts{Namespace: "ns", GatewayID: "id", ImageRepository: "repo", ImageTag: "a", GatewayEdgeImageRepository: "edge", GatewayEdgeImageTag: "b", ServiceAccountName: "service", ChartPath: "chart", GatewayClass: "shared", ImageProfile: "standard", Replicas: intPtr(1), RollStrategy: "surge"}
	const want = "593a3781f8c7cb7bb826345f875126192d3e11034f05c4d40c580db61cc3782b"
	if got := GatewayDeploymentIntentFingerprint(opts); got != want {
		t.Fatalf("unexpected drift %s", got)
	}
	opts.ValuesFile = "changed"
	if GatewayDeploymentIntentFingerprint(opts) == want {
		t.Fatal("change not detected")
	}
}

func TestDeploymentIntentFingerprintIncludesOpenShellWhenSet(t *testing.T) {
	opts := helm.UpsertInstanceOpts{Namespace: "ns", GatewayID: "gw-alice", ImageRepository: "repo", ImageTag: "a", GatewayEdgeImageRepository: "edge", GatewayEdgeImageTag: "b", ServiceAccountName: "service", ChartPath: "chart", GatewayClass: "isolated", ImageProfile: "isolated", Replicas: intPtr(1), RollStrategy: "recreate"}
	baseline := GatewayDeploymentIntentFingerprint(opts)

	opts.OpenShell = &helm.OpenShellConfig{
		Backend:    helm.OpenShellBackend,
		Image:      "registry/openshell:v1",
		Workspace:  "octogee",
		PolicyPath: "/etc/octogee/openshell/policy.yaml",
	}
	withOS := GatewayDeploymentIntentFingerprint(opts)
	if withOS == baseline {
		t.Fatal("enabling OpenShell must change deployment intent fingerprint")
	}

	opts.OpenShell.PolicyPath = "/etc/octogee/openshell/policy-v2.yaml"
	withUpdatedOS := GatewayDeploymentIntentFingerprint(opts)
	if withUpdatedOS == withOS || withUpdatedOS == baseline {
		t.Fatal("updating OpenShell policyPath must change deployment intent fingerprint")
	}

	opts.OpenShell = nil
	if restored := GatewayDeploymentIntentFingerprint(opts); restored != baseline {
		t.Fatalf("clearing OpenShell must restore exact baseline fingerprint: got %s want %s", restored, baseline)
	}
}

func TestRequiresSurgeUserMigration(t *testing.T) {
	cases := []struct {
		name string
		gw   platformstate.GatewayRoot
		want bool
	}{
		{"running replace", platformstate.GatewayRoot{DesiredStatus: "running", LiveRelease: intPtr(1), DesiredRelease: 2}, true},
		{"draining replace", platformstate.GatewayRoot{DesiredStatus: "draining", LiveRelease: intPtr(1), DesiredRelease: 2}, true},
		{"first realization", platformstate.GatewayRoot{DesiredStatus: "running", LiveRelease: nil, DesiredRelease: 1}, false},
		{"same release", platformstate.GatewayRoot{DesiredStatus: "running", LiveRelease: intPtr(2), DesiredRelease: 2}, false},
		{"paused replace", platformstate.GatewayRoot{DesiredStatus: "paused", LiveRelease: intPtr(1), DesiredRelease: 2}, false},
	}
	for _, tc := range cases {
		if got := RequiresSurgeUserMigration(tc.gw); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestOrderGatewaysForConvergence(t *testing.T) {
	input := []platformstate.GatewayRoot{
		{GatewayID: "zeta", GatewayClass: "shared"},
		{GatewayID: "beta", GatewayClass: "isolated"},
		{GatewayID: "alpha", GatewayClass: "isolated"},
	}
	ordered := OrderGatewaysForConvergence(input)
	ids := []string{ordered[0].GatewayID, ordered[1].GatewayID, ordered[2].GatewayID}
	if !slices.Equal(ids, []string{"alpha", "beta", "zeta"}) {
		t.Fatalf("unexpected order: %v", ids)
	}
	if input[0].GatewayID != "zeta" {
		t.Fatalf("input slice mutated: %v", input[0].GatewayID)
	}
}

func TestGatewayImageForAndProfileResolution(t *testing.T) {
	payload := ReleasePayload{
		ImageRepository: "reg/octogee-gateway",
		ImageTag:        "std-tag",
		ProfileImages: map[string]GatewayImage{
			"isolated": {ImageRepository: "reg/octogee-gateway-builder", ImageTag: "iso-tag"},
		},
	}
	stdImg, err := GatewayImageFor(platformstate.GatewayRoot{GatewayID: "shared-1", GatewayClass: "shared"}, payload)
	if err != nil || stdImg.ImageRepository != "reg/octogee-gateway" || stdImg.ImageTag != "std-tag" {
		t.Fatalf("unexpected standard image: %+v err=%v", stdImg, err)
	}
	for _, gw := range []platformstate.GatewayRoot{
		{GatewayID: "iso-1", GatewayClass: "shared", ImageProfile: "isolated"},
		{GatewayID: "iso-2", GatewayClass: "shared", Profile: strPtr("isolated")},
		{GatewayID: "iso-3", GatewayClass: "isolated"},
	} {
		isoImg, err := GatewayImageFor(gw, payload)
		if err != nil || isoImg.ImageRepository != "reg/octogee-gateway-builder" || isoImg.ImageTag != "iso-tag" {
			t.Fatalf("%s: unexpected isolated image: %+v err=%v", gw.GatewayID, isoImg, err)
		}
		if _, err := GatewayImageFor(gw, ReleasePayload{ImageRepository: "reg/octogee-gateway", ImageTag: "std-tag"}); err == nil {
			t.Fatalf("%s: expected error when isolated profile image is missing", gw.GatewayID)
		}
	}
}

func TestSupersedingGatewayImageTag(t *testing.T) {
	desired := GatewayImage{ImageRepository: "reg/gw", ImageTag: "v2"}
	pendingSame := &ReleasePayload{ImageRepository: "reg/gw", ImageTag: "v2"}
	pendingNext := &ReleasePayload{ImageRepository: "reg/gw", ImageTag: "v3"}
	gwQueued := platformstate.GatewayRoot{GatewayID: "shared-1", GatewayClass: "shared", DesiredRelease: 2, LatestRelease: 3}
	gwCurrent := platformstate.GatewayRoot{GatewayID: "shared-1", GatewayClass: "shared", DesiredRelease: 2, LatestRelease: 2}

	if tag := SupersedingGatewayImageTag(gwCurrent, desired, pendingNext, nil); tag != "" {
		t.Fatalf("expected empty tag when LatestRelease == DesiredRelease, got %q", tag)
	}
	if tag := SupersedingGatewayImageTag(gwQueued, desired, pendingSame, nil); tag != "" {
		t.Fatalf("expected empty tag when pending matches desired, got %q", tag)
	}
	if tag := SupersedingGatewayImageTag(gwQueued, desired, pendingNext, &GatewayImage{ImageRepository: "reg/gw", ImageTag: "v3"}); tag != "" {
		t.Fatalf("expected empty tag when pending already observed, got %q", tag)
	}
	if tag := SupersedingGatewayImageTag(gwQueued, desired, pendingNext, &GatewayImage{ImageRepository: "reg/gw", ImageTag: "v1"}); tag != "v3" {
		t.Fatalf("expected v3 superseding tag, got %q", tag)
	}
}

func TestDiffInstancesAndRollHelpers(t *testing.T) {
	desired := map[string]helm.HelmInstance{
		"beta":  {GatewayID: "beta", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v2"}, Replicas: intPtr(1)},
		"alpha": {GatewayID: "alpha", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(1)},
		"same":  {GatewayID: "same", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(1)},
	}
	current := map[string]helm.HelmInstance{
		"beta":  {GatewayID: "beta", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(1)},
		"same":  {GatewayID: "same", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(1)},
		"gamma": {GatewayID: "gamma", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(1)},
	}
	diff := DiffInstancesMap(desired, current)
	if !slices.Equal(diff.Upserts, []string{"alpha", "beta"}) || !slices.Equal(diff.Deletes, []string{"gamma"}) {
		t.Fatalf("unexpected diff: %+v", diff)
	}
	if !IsImageRoll(desired["beta"], current["beta"]) || IsImageRoll(desired["same"], current["same"]) {
		t.Fatal("unexpected IsImageRoll verdict")
	}
	base := helm.HelmInstance{GatewayID: "g1", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}}
	rep1 := helm.HelmInstance{GatewayID: "g1", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(1)}
	rep0 := helm.HelmInstance{GatewayID: "g1", Image: helm.ImageSpec{Repository: "reg/gw", Tag: "v1"}, Replicas: intPtr(0)}
	if IsReplicasOnlyUpdate(rep1, base) {
		t.Fatal("nil and 1 replicas must be treated as equal")
	}
	if !IsReplicasOnlyUpdate(rep0, rep1) {
		t.Fatal("expected replicas 1 -> 0 to be replicas-only update")
	}
	if IsReplicasOnlyUpdate(desired["beta"], current["beta"]) {
		t.Fatal("image change must not be replicas-only update")
	}
	opts := helm.UpsertInstanceOpts{GatewayID: "g1", ImageRepository: "reg/gw", ImageTag: "v1", DeploymentIntentFingerprint: "stale"}
	if got := DeploymentIntentFingerprintForComparison(opts, "obs"); got == "stale" || got == "" {
		t.Fatalf("expected recomputed fingerprint when provided value does not match struct, got %q", got)
	}
	if got := DeploymentIntentFingerprintForComparison(opts, ""); got != "stale" {
		t.Fatalf("expected explicit fingerprint preserved when observed is empty, got %q", got)
	}
}

func TestPlanGatewayConvergenceDrainingAndChartDrift(t *testing.T) {
	artifact := &ReleasePayload{ImageRepository: "reg/gw", ImageTag: "sha-v2"}
	draining := platformstate.GatewayRoot{
		GatewayID: "shared-1", GatewayClass: "shared", DesiredStatus: "draining", DesiredRelease: 2, LiveRelease: intPtr(1),
	}
	act, err := PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway: draining, Artifact: artifact,
		Helm: &ObservedHelmInstance{ImageRepository: "reg/gw", ImageTag: "sha-v2", Replicas: intPtr(1)}, DeploymentReady: true,
	})
	if err != nil || act.Kind != ActionMarkLive {
		t.Fatalf("expected draining ready release to mark live, got %+v err=%v", act, err)
	}

	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway: draining, Artifact: artifact, DesiredChartFingerprint: "chart-v2",
		Helm: &ObservedHelmInstance{ImageRepository: "reg/gw", ImageTag: "sha-v1", Replicas: intPtr(1), ChartFingerprint: "chart-v1"},
	})
	if err != nil || act.Kind != ActionUpsert || act.Replicas != 1 {
		t.Fatalf("expected journaled release to authorize chart drift, got %+v err=%v", act, err)
	}

	isoArtifact := &ReleasePayload{
		ImageRepository: "reg/gw",
		ImageTag:        "sha-v1",
		ProfileImages: map[string]GatewayImage{
			"isolated": {ImageRepository: "reg/gw-builder", ImageTag: "sha-v1"},
		},
	}
	isoResuming := platformstate.GatewayRoot{
		GatewayID: "ada-s-1", GatewayClass: "isolated", ImageProfile: "isolated",
		DesiredStatus: "running", DesiredRelease: 1, LiveRelease: intPtr(1),
	}
	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway: isoResuming, Artifact: isoArtifact, DesiredChartFingerprint: "chart-v2",
		Helm:                    &ObservedHelmInstance{ImageRepository: "reg/gw-builder", ImageTag: "sha-v1", Replicas: intPtr(0), ChartFingerprint: "chart-v1"},
		NonReplicaIntentMatches: true,
	})
	if err != nil || act.Kind != ActionUpsert || act.Replicas != 1 {
		t.Fatalf("expected parked isolated gateway resume to proceed across chart drift, got %+v err=%v", act, err)
	}

	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway: isoResuming, Artifact: isoArtifact, DesiredChartFingerprint: "chart-v2",
		Helm:                    &ObservedHelmInstance{ImageRepository: "reg/gw-builder", ImageTag: "sha-v1", Replicas: intPtr(0), ChartFingerprint: "chart-v1"},
		NonReplicaIntentMatches: false,
	})
	if err != nil || act.Kind != ActionHoldUnreleasedChart {
		t.Fatalf("expected non-replica intent drift alongside resume to stay held, got %+v err=%v", act, err)
	}

	sharedResuming := platformstate.GatewayRoot{
		GatewayID: "shared-1", GatewayClass: "shared",
		DesiredStatus: "running", DesiredRelease: 1, LiveRelease: intPtr(1),
	}
	act, err = PlanGatewayConvergence(GatewayConvergencePlanInput{
		Gateway: sharedResuming, Artifact: isoArtifact, DesiredChartFingerprint: "chart-v2",
		Helm:                    &ObservedHelmInstance{ImageRepository: "reg/gw", ImageTag: "sha-v1", Replicas: intPtr(0), ChartFingerprint: "chart-v1"},
		NonReplicaIntentMatches: true,
	})
	if err != nil || act.Kind != ActionHoldUnreleasedChart {
		t.Fatalf("expected shared gateway replica drift across chart drift to stay held, got %+v err=%v", act, err)
	}
}

func TestDesiredReplicasAndPlanForSleepStates(t *testing.T) {
	gw := platformstate.GatewayRoot{
		GatewayID:      "gw-iso-1",
		GatewayClass:   "isolated",
		ImageProfile:   "isolated",
		DesiredStatus:  "running",
		DesiredRelease: 2,
		LiveRelease:    intPtr(2),
	}
	if got := DesiredReplicas(gw); got != 1 {
		t.Fatalf("DesiredReplicas(awake default) = %d, want 1", got)
	}
	if got := DesiredReplicas(gw, platformstate.SleepStateAwake); got != 1 {
		t.Fatalf("DesiredReplicas(awake) = %d, want 1", got)
	}
	if got := DesiredReplicas(gw, platformstate.SleepStateSleepingPrep); got != 1 {
		t.Fatalf("DesiredReplicas(sleeping_prep) = %d, want 1", got)
	}
	if got := DesiredReplicas(gw, platformstate.SleepStateSleeping); got != 0 {
		t.Fatalf("DesiredReplicas(sleeping) = %d, want 0", got)
	}
	if got := DesiredReplicas(gw, platformstate.SleepStateWaking); got != 0 {
		t.Fatalf("DesiredReplicas(waking) = %d, want 0", got)
	}

	artifact := &ReleasePayload{
		ImageRepository: "reg/gw",
		ImageTag:        "sha-v2",
		ProfileImages:   map[string]GatewayImage{"isolated": {ImageRepository: "reg/iso", ImageTag: "sha-v2"}},
	}
	for _, state := range []string{platformstate.SleepStateSleeping, platformstate.SleepStateWaking} {
		act, err := PlanGatewayConvergence(GatewayConvergencePlanInput{
			Gateway:    gw,
			SleepState: state,
			Artifact:   artifact,
			Helm:       &ObservedHelmInstance{ImageRepository: "reg/iso", ImageTag: "sha-v2", Replicas: intPtr(1)},
		})
		if err != nil || act.Kind != ActionSteady {
			t.Fatalf("PlanGatewayConvergence(sleepState=%s) = %+v err=%v, want ActionSteady (skip upsert)", state, act, err)
		}
	}
}
