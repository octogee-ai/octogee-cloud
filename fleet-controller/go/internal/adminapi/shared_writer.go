package adminapi

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

// ReadSharedWriter verifies the pinned pod and release against the current single writer.
func ReadSharedWriter(ctx context.Context, tx *platformstate.Store, id, pod, name string, pin map[string]any, source bool, now int64) (*platformstate.GatewayRoot, *platformstate.FleetRegistryRecord, *platformstate.GatewayRelease, error) {
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	if root == nil || root.GatewayClass != "shared" || root.OwnerUID != nil || root.BuilderSlug != nil || root.Allocation != nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredStatus != "running" && !(source && root.DesiredStatus == "draining") || root.LiveRelease == nil || int64(*root.LiveRelease) != rollbackNumber(pin["release"]) || !source && root.DesiredRelease != *root.LiveRelease {
		return nil, nil, nil, rebuildConflict("Shared writer selection changed")
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	if rt == nil || ptrStringValue(rt.Runtime) != "cluster" || rt.Release != *root.LiveRelease || rt.OpenClawHealthyBuild != pin["openclawSourceSha"] || name == "" || pod == "" {
		return nil, nil, nil, rebuildConflict("Shared writer selection changed")
	}
	if writer := root.EphemeralWriter; writer != nil && (writer["exclusion"] != nil || writer["podUid"] != pod || writer["podName"] != name) {
		return nil, nil, nil, rebuildConflict("Shared writer selection changed")
	}
	k := rt.Kubernetes
	pods, _ := k["pods"].([]any)
	seen := rollbackNumber(k["observedAt"])
	if len(pods) != 1 || k["status"] != "ready" || rollbackNumber(k["totalPods"]) != 1 || rollbackNumber(k["readyPods"]) != 1 || seen > now || now-seen > 180000 {
		return nil, nil, nil, rebuildConflict("Shared writer selection changed")
	}
	current, _ := pods[0].(map[string]any)
	if current["uid"] != pod || current["name"] != name {
		return nil, nil, nil, rebuildConflict("Shared writer selection changed")
	}
	release, err := tx.Gateways.GetRelease(ctx, id, rt.Release)
	if err != nil {
		return nil, nil, nil, err
	}
	if release == nil || release.PayloadHash != pin["payloadHash"] || release.PayloadHash != helm.CanonicalFingerprint(release.Payload) || release.Payload["openclawSourceSha"] != pin["openclawSourceSha"] {
		return nil, nil, nil, rebuildConflict("Shared writer selection changed")
	}
	return root, rt, release, nil
}
