package controller

import (
	"context"
	"maps"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type writerObserver interface {
	ObserveWriter(context.Context, string, string, string, int64, int64, bool) (kube.WriterObservation, error)
}

type writerCompute interface {
	WriterNodeGone(context.Context, string, string, int64, int64) (bool, error)
}

type writerRoots interface {
	PatchRoot(context.Context, string, map[string]any, *platformstate.GatewayRootFence) error
}

func isSleepingForWriter(sleepState string) bool {
	return sleepState == platformstate.SleepStateSleeping ||
		sleepState == platformstate.SleepStateWaking ||
		sleepState == platformstate.SleepStateSleepingPrep
}

// Only the root revision that identifies this writer can acquire the evidence.
// No operation, assignment or ownership state is changed here.
func observeWriter(ctx context.Context, root platformstate.GatewayRoot, pods []kube.K8sObject, now int64, project string, api writerObserver, gce writerCompute, roots writerRoots, sleepState ...string) (bool, error) {
	if len(sleepState) > 0 && isSleepingForWriter(sleepState[0]) {
		return false, nil
	}
	w, a := root.EphemeralWriter, root.Allocation
	name, uid := textField(w, "podName"), textField(w, "podUid")
	ephemeralHome := (a != nil && a.EphemeralHomeGiB != nil && *a.EphemeralHomeGiB > 0) || strings.HasPrefix(name, sleepdriver.WarmSlotPodPrefix)
	if name == "" || uid == "" || w["exclusion"] != nil || root.Revision == "" || root.GatewayID == "" || root.GatewayClass != "isolated" || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.CreatedAt <= 0 || root.CreatedAt > now ||
		a == nil || a.Kind != "disposable-builder" || a.Generation < 1 || a.LeaseID == "" || a.ClaimedByUID == "" || a.ClaimedByUID != value(root.OwnerUID) || !ephemeralHome {
		return false, nil
	}
	// Once bound, the informer only suppresses redundant API calls. No
	// positive evidence of loss can be produced by a stale cache.
	if w["node"] != nil {
		for _, p := range pods {
			if p.Metadata.UID == uid && p.Metadata.Name == name && p.Status["phase"] == "Running" {
				return false, nil
			}
		}
	}
	obs, err := api.ObserveWriter(ctx, root.GatewayID, name, uid, root.CreatedAt, now, w["node"] == nil)
	if err != nil {
		return false, err
	}
	next := maps.Clone(w)
	switch {
	case obs.Terminal:
		next["exclusion"] = map[string]any{"at": now, "method": "terminal-pod"}
	case obs.Missing:
		node := nestedMap(w, "node")
		provider, id := textField(node, "providerId"), textField(node, "instanceId")
		if gce == nil || !compute.ValidWriterNode(project, provider, id) {
			return false, nil
		}
		confirmed, err := gce.WriterNodeGone(ctx, provider, id, root.CreatedAt, now)
		if err != nil || !confirmed {
			return false, err
		}
		next["exclusion"] = map[string]any{"at": now, "method": "compute-instance-gone"}
	case w["node"] == nil && compute.ValidWriterNode(project, obs.ProviderID, obs.InstanceID):
		next["node"] = map[string]any{"providerId": obs.ProviderID, "instanceId": obs.InstanceID}
	default:
		return false, nil
	}
	fence := &platformstate.GatewayRootFence{Revision: root.Revision, HasAllocGeneration: true, AllocationGeneration: &a.Generation}
	err = roots.PatchRoot(ctx, root.GatewayID, map[string]any{"ephemeralWriter": next}, fence)
	return err == nil, err
}

func observeAndReloadWriter(
	ctx context.Context,
	root platformstate.GatewayRoot,
	pods []kube.K8sObject,
	now int64,
	project string,
	api writerObserver,
	gce writerCompute,
	roots writerRoots,
	reload func(context.Context, string) (*platformstate.GatewayRoot, error),
	sleepState ...string,
) (platformstate.GatewayRoot, bool, error) {
	changed, observeErr := observeWriter(ctx, root, pods, now, project, api, gce, roots, sleepState...)
	if !changed {
		return root, true, observeErr
	}
	updated, err := reload(ctx, root.GatewayID)
	if err != nil {
		return root, false, err
	}
	if updated == nil || updated.EphemeralWriter == nil || updated.EphemeralWriter["exclusion"] != nil ||
		updated.DesiredRelease != root.DesiredRelease || updated.DesiredStatus == "retired" ||
		updated.RetirementClaim != nil || updated.RuntimeRestartFence != nil {
		return root, false, nil
	}
	return *updated, true, nil
}
