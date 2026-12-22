package controller

import (
	"context"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"slices"
)

const maxSharedAgents = 512

func (r *rebuildRun) validateSharedSource(now int64) error {
	root, rt, u, op := r.src, r.sr, r.u, r.op
	if root.GatewayClass != "shared" || root.OwnerUID != nil || root.Allocation != nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredStatus != "running" || value(rt.Runtime) != "cluster" || op.Input["sourcePodUid"] != r.sourcePodUID || op.Input["sourceInstanceId"] != nil || op.Input["sourceConfigRevision"] != r.approval["configRevision"] || u.Fences.ComputerRecovery != nil {
		return errRebuildOwner
	}
	l := u.ActivationLease
	if op.CutoverCommittedAt == nil {
		h := u.Home
		if h.HomeDisk != nil || h.Computer != nil || h.HomeMigration != nil || h.HomeStorage != nil || h.HomeArchive != nil || len(h.HomeErasure) > 0 || l["status"] != "requested" && l["status"] != "parked" && l["status"] != "provisioning" {
			return errRebuildOwner
		}
		if wake := nestedMap(op.Input, "wakeLease"); wake != nil && (l["status"] != "requested" || wake["leaseId"] != l["leaseId"] || number(wake["generation"]) != number(l["generation"])) {
			return errRebuildOwner
		}
	}
	if op.RestoreAttempt != nil {
		exclusion := nestedMap(op.RestoreAttempt, "sharedSourceExclusion")
		if _, ok := savedAgentIDs(exclusion["excludedAgentIds"], r.slug); !ok || exclusion["podUid"] != r.sourcePodUID {
			return errRebuildOwner
		}
		return nil
	}
	k := rt.Kubernetes
	pods, _ := k["pods"].([]any)
	if !adminapi.ReadyForPlacement(root, rt, now) || number(k["totalPods"]) != 1 || number(k["readyPods"]) != 1 || len(pods) != 1 {
		return errRebuildOwner
	}
	pod, _ := pods[0].(map[string]any)
	if pod["uid"] != r.sourcePodUID {
		return errRebuildOwner
	}
	return nil
}

func savedAgentIDs(saved any, slug string) ([]string, bool) {
	raw, _ := saved.([]any)
	if len(raw) == 0 || len(raw) > maxSharedAgents {
		return nil, false
	}
	ids := make([]string, len(raw))
	for i, v := range raw {
		id, ok := v.(string)
		if !ok || !migration.AgentForSlug(id, slug) {
			return nil, false
		}
		ids[i] = id
	}
	return ids, true
}

func (r *rebuildRun) observeSource(ctx context.Context) error {
	if r.d.k8s == nil {
		return errRebuildOwner
	}
	pod, err := r.d.movePod(ctx, r.from)
	if err != nil {
		return err
	}
	if r.automatic && pod.Name != r.op.Input["sourcePodName"] || pod.UID != r.sourcePodUID || r.pod.PodIP != "" && pod.PodIP != r.pod.PodIP {
		return errRebuildOwner
	}
	root := *r.src
	if r.automatic {
		root.DesiredRelease = *root.LiveRelease
	}
	if _, err = r.d.moveBuild(ctx, root, pod); err != nil {
		return err
	}
	r.pod = pod
	return nil
}

func (r *rebuildRun) sourceWriter() map[string]any {
	if r.sourcePodUID != "" {
		return map[string]any{"podUid": r.sourcePodUID}
	}
	return rebuildWriter(r.sr)
}
func (r *rebuildRun) sharedAgents(ctx context.Context, tx *platformstate.Store) ([]string, error) {
	rows, err := tx.AgentStores.List(ctx, r.uid)
	if err != nil {
		return nil, err
	}
	return adminapi.SharedRebuildRoster(r.u, rows)
}

// withDeparted adds the deleted projects' agents saved at the checkpoint.
func (r *rebuildRun) withDeparted(roster []string) ([]string, error) {
	saved, recorded := r.op.SourceRuntimeRecovery["departedAgentIds"]
	var fingerprint any
	if r.transfer != nil {
		fingerprint = r.transfer.NativeExport["departedAgentIdsHash"]
	}
	if !recorded && fingerprint == nil {
		return roster, nil
	}
	departed, ok := savedAgentIDs(saved, r.slug)
	if !r.automatic || !ok || fingerprint != helm.CanonicalFingerprint(departed) {
		return nil, errRebuildOwner
	}
	if len(roster)+len(departed) > maxSharedAgents {
		return nil, rebuildAck("source gateway holds too many agents")
	}
	for _, id := range departed {
		if !isProjectCoach(r.slug, id) {
			return nil, errRebuildOwner
		}
	}
	held := slices.Sorted(slices.Values(slices.Concat(roster, departed)))
	if len(slices.Compact(slices.Clone(held))) != len(held) {
		return nil, fmt.Errorf("%w (deleted project agent is registered again)", errRebuildOwner)
	}
	return held, nil
}

// admitDeparted refuses to start exclusion if a deleted project exists again
// or the source still holds an agent that the unmount would now omit.
// Once exclusion starts the move must finish. The source provisions nothing for
// a quiescing tenant, so it can only hold the deleted project's agent.
func (r *rebuildRun) admitDeparted(ctx context.Context, tx *platformstate.Store, roster []string) error {
	held, err := r.withDeparted(roster)
	if err != nil {
		return err
	}
	// The transfer snapshot excludes the saved departures. Every agent in
	// it must still be registered, even if no departures were recorded.
	// Archived agents may be registered without appearing in the snapshot.
	exported, ok := savedAgentIDs(nestedMap(r.transfer.NativeExport, "snapshot")["agentIds"], r.slug)
	if !ok {
		return errRebuildOwner
	}
	for _, id := range exported {
		if _, present := slices.BinarySearch(roster, id); !present {
			return fmt.Errorf("%w (checkpoint agent %s is no longer registered)", errRebuildOwner, id)
		}
	}
	if len(held) == len(roster) {
		return nil
	}
	projects, err := tx.Workspaces.ListProjects(ctx, r.slug)
	if err != nil {
		return err
	}
	for _, project := range projects {
		id := projectCoachID(r.slug, project.ProjectSlug)
		if slices.Contains(held, id) && !slices.Contains(roster, id) {
			return fmt.Errorf("%w (project of departed agent %s exists again)", errRebuildOwner, id)
		}
	}
	return nil
}

func (r *rebuildRun) excludeShared(ctx context.Context) ([]string, error) {
	var agents, held []string
	if err := r.tx(ctx, func(tx *platformstate.Store) error {
		var err error
		if agents, err = r.sharedAgents(ctx, tx); err != nil {
			return err
		}
		held, err = r.withDeparted(agents)
		return err
	}); err != nil {
		return nil, err
	}
	if err := r.observeSource(ctx); err != nil {
		return nil, err
	}
	unmount := r.d.surge.UnmountForErasure
	if r.automatic {
		unmount = r.d.surge.UnmountDurableSource
	}
	if err := unmount(ctx, r.pod, r.from, r.mig, r.slug, held); err != nil {
		return nil, err
	}
	if err := r.observeSource(ctx); err != nil {
		return nil, err
	}
	roster, err := r.d.surge.ErasureRoster(ctx, r.pod, r.from)
	if err != nil {
		return nil, err
	}
	if slices.Contains(roster.Customers, r.slug) || slices.Contains(roster.MigratingIn, r.slug) {
		return nil, rebuildAck("source gateway still lists the tenant")
	}
	return agents, nil
}
