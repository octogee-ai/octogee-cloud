package controller

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"slices"
)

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
		agents, ok := exclusion["excludedAgentIds"].([]any)
		if exclusion["podUid"] != r.sourcePodUID || !ok || len(agents) == 0 || len(agents) > 512 {
			return errRebuildOwner
		}
		for _, id := range agents {
			agent, ok := id.(string)
			if !ok || !migration.AgentForSlug(agent, r.slug) {
				return errRebuildOwner
			}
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
	agents := append([]string{"octogee-" + r.slug + "-coach"}, r.u.Agents.AgentIDs...)
	if id := r.u.OpenClaw.AgentID; id != "" {
		agents = append(agents, id)
	}
	rows, err := tx.AgentStores.List(ctx, r.uid)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Kind == "agent" && row.AgentID != "octogee-unmatched-route" {
			agents = append(agents, row.AgentID)
		}
	}
	slices.Sort(agents)
	agents = slices.Compact(agents)
	if len(agents) > 512 {
		return nil, errRebuildOwner
	}
	for _, id := range agents {
		if !migration.AgentForSlug(id, r.slug) {
			return nil, errRebuildOwner
		}
	}
	return agents, nil
}
func (r *rebuildRun) excludeShared(ctx context.Context) ([]string, error) {
	var agents []string
	if err := r.tx(ctx, func(tx *platformstate.Store) error {
		var err error
		agents, err = r.sharedAgents(ctx, tx)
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
	if err := unmount(ctx, r.pod, r.from, r.mig, r.slug, agents); err != nil {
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
		return nil, errRebuildAck
	}
	return agents, nil
}
