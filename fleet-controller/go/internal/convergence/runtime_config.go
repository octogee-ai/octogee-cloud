package convergence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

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

func VerifySharedReleaseSelection(
	ctx context.Context,
	runner helm.Runner,
	namespace string,
	gatewayID string,
	opts helm.UpsertInstanceOpts,
	verifySoftware bool,
) (*SharedReleaseSelection, bool, error) {
	if runner == nil {
		return nil, false, errors.New("helm runner is required")
	}
	obs, err := runner.ReadSharedInstallation(ctx, namespace, gatewayID, verifySoftware)
	if err != nil || obs == nil {
		return nil, false, err
	}
	return VerifyObservedSharedRelease(ctx, runner, gatewayID, opts, verifySoftware, obs)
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

type PrelaunchRefreshDecision struct {
	GatewayID   string
	NeedsRotate bool
	Reason      string
}

func PlanPrelaunchPoolRefresh(
	prelaunchIDs []string,
	activeTagByGateway map[string]string,
	targetImageTag string,
) []PrelaunchRefreshDecision {
	var out []PrelaunchRefreshDecision
	sorted := slices.Clone(prelaunchIDs)
	slices.Sort(sorted)
	for _, id := range sorted {
		curTag := activeTagByGateway[id]
		if curTag == "" || curTag != targetImageTag {
			out = append(out, PrelaunchRefreshDecision{
				GatewayID:   id,
				NeedsRotate: true,
				Reason:      fmt.Sprintf("prelaunch tag %q differs from desired %q", curTag, targetImageTag),
			})
		} else {
			out = append(out, PrelaunchRefreshDecision{
				GatewayID:   id,
				NeedsRotate: false,
			})
		}
	}
	return out
}

func ComputeRuntimeConfigDigest(runtimeEnv map[string]string) string {
	keys := make([]string, 0, len(runtimeEnv))
	for k := range runtimeEnv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(runtimeEnv[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
