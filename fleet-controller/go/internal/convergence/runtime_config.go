package convergence

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type SharedReleaseSelection struct {
	GatewayID                   string
	Source                      string
	Payload                     ReleasePayload
	ChartFingerprint            string
	DeploymentIntentFingerprint string
	HelmRevision                int
}

// VerifyObservedSharedRelease uses the same Helm revision as the caller's software check.
func VerifyObservedSharedRelease(ctx context.Context, runner helm.Runner, gatewayID string, opts helm.UpsertInstanceOpts, verifySoftware bool, obs *helm.SharedInstallationObservation) (*SharedReleaseSelection, bool, error) {
	if obs == nil || runner == nil {
		return nil, false, nil
	}
	if verifySoftware && (obs.SoftwareMatches == nil || !*obs.SoftwareMatches) {
		return nil, false, nil
	}
	inst := obs.Instance
	if inst.SharedRuntimeIntent == nil {
		return nil, false, nil
	}
	if inst.ChartFingerprint != opts.ChartFingerprint || inst.DeploymentIntentFingerprint != opts.DeploymentIntentFingerprint {
		return nil, false, nil
	}
	matchesManifest, err := runner.MatchesDeployedManifest(ctx, opts, inst.SharedRuntimeIntent.HelmRevision)
	if err != nil || !matchesManifest {
		return nil, false, err
	}
	return &SharedReleaseSelection{
		GatewayID: gatewayID,
		Source:    "verified-shared-installation",
		Payload: ReleasePayload{
			ImageRepository: inst.Image.Repository,
			ImageTag:        inst.Image.Tag,
		},
		ChartFingerprint:            inst.ChartFingerprint,
		DeploymentIntentFingerprint: inst.DeploymentIntentFingerprint,
		HelmRevision:                inst.SharedRuntimeIntent.HelmRevision,
	}, true, nil
}
