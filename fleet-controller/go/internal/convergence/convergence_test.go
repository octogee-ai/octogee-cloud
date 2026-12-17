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
