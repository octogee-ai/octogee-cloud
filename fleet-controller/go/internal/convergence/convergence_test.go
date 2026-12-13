package convergence

import (
	"context"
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

func TestDeploymentIntentAndReconcilePlan(t *testing.T) {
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

	rep1 := 1
	rep0 := 0
	desired := map[string]helm.HelmInstance{
		"gw-roll":  {Enabled: true, GatewayID: "gw-roll", Image: helm.ImageSpec{Repository: "r", Tag: "t2"}, Replicas: &rep1},
		"gw-pause": {Enabled: true, GatewayID: "gw-pause", Image: helm.ImageSpec{Repository: "r", Tag: "t1"}, Replicas: &rep0},
	}
	current := map[string]helm.HelmInstance{
		"gw-roll":   {Enabled: true, GatewayID: "gw-roll", Image: helm.ImageSpec{Repository: "r", Tag: "t1"}, Replicas: &rep1},
		"gw-pause":  {Enabled: true, GatewayID: "gw-pause", Image: helm.ImageSpec{Repository: "r", Tag: "t1"}, Replicas: &rep1},
		"gw-retire": {Enabled: true, GatewayID: "gw-retire", Image: helm.ImageSpec{Repository: "r", Tag: "t1"}, Replicas: &rep1},
	}
	plan := BuildReconcilePlan(desired, current, map[string]bool{"gw-pause": true})
	if len(plan.ImageRolls) != 1 || plan.ImageRolls[0] != "gw-roll" {
		t.Fatalf("unexpected ImageRolls: %v", plan.ImageRolls)
	}
	if len(plan.ReplicasUpdates) != 1 || plan.ReplicasUpdates[0] != "gw-pause" {
		t.Fatalf("unexpected ReplicasUpdates: %v", plan.ReplicasUpdates)
	}
	if len(plan.IdleScaleDowns) != 1 || plan.IdleScaleDowns[0] != "gw-pause" {
		t.Fatalf("unexpected IdleScaleDowns: %v", plan.IdleScaleDowns)
	}
	if len(plan.Deletes) != 1 || plan.Deletes[0] != "gw-retire" {
		t.Fatalf("unexpected Deletes: %v", plan.Deletes)
	}
}

func TestDesiredPlacementAndRetirementVerdict(t *testing.T) {
	best, err := SelectHealthiestSharedGateway([]SharedGatewayCandidate{
		{GatewayID: "shared-1", Status: "ready", DesiredStatus: "running", Ready: true, AssignedCount: 4, StartedAt: 100},
		{GatewayID: "shared-2", Status: "ready", DesiredStatus: "running", Ready: true, AssignedCount: 1, StartedAt: 200},
		{GatewayID: "shared-3", Status: "unreachable", DesiredStatus: "running", Ready: false, AssignedCount: 0, StartedAt: 300},
	}, "")
	if err != nil || best.GatewayID != "shared-2" {
		t.Fatalf("expected shared-2 as healthiest least-loaded, got %+v err=%v", best, err)
	}

	scale := PlanSharedPoolScale(25, 10, []SharedGatewayCandidate{
		{GatewayID: "shared-1", DesiredStatus: "running", AssignedCount: 10},
		{GatewayID: "shared-2", DesiredStatus: "draining", AssignedCount: 0},
	})
	if scale.TargetCount != 3 || scale.Delta != 2 || len(scale.DrainedSlots) != 1 {
		t.Fatalf("unexpected scale decision: %+v", scale)
	}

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

func TestSharedReleaseSelectionAndPrelaunchRefresh(t *testing.T) {
	okBool := true
	digest := "v1@sha256:" + strings.Repeat("a", 64)
	sel, matched, err := VerifySharedReleaseSelection(
		context.Background(),
		fakeSharedRunner{
			obs: &helm.SharedInstallationObservation{
				SoftwareMatches: &okBool,
				Instance: helm.HelmInstance{
					GatewayID:                   "shared-1",
					Image:                       helm.ImageSpec{Repository: "repo", Tag: digest},
					ChartFingerprint:            "cf-1",
					DeploymentIntentFingerprint: "dif-1",
					SharedRuntimeIntent:         &helm.SharedRuntimeIntentReceipt{Fingerprint: "v1:" + strings.Repeat("b", 64), HelmRevision: 5},
				},
			},
			match: true,
		},
		"octogee",
		"shared-1",
		helm.UpsertInstanceOpts{ChartFingerprint: "cf-1", DeploymentIntentFingerprint: "dif-1"},
		true,
	)
	if err != nil || !matched || sel.HelmRevision != 5 {
		t.Fatalf("expected verified shared release, sel=%+v matched=%v err=%v", sel, matched, err)
	}

	prelaunch := PlanPrelaunchPoolRefresh([]string{"pre-b", "pre-a"}, map[string]string{"pre-a": "tag-old", "pre-b": "tag-new"}, "tag-new")
	if len(prelaunch) != 2 || !prelaunch[0].NeedsRotate || prelaunch[1].NeedsRotate {
		t.Fatalf("unexpected prelaunch decisions: %+v", prelaunch)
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
