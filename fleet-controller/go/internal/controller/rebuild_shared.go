package controller

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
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

// A pre-upgrade checkpoint may name a hyphenated project. This proof lasts
// for one replay of an already detached source. Never persist it as a valid
// fingerprint or admit such an ID for a new unmount.
type legacyReplay struct {
	revision       string
	departed, held []string
}

var legacyProjectID = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)+$`)

// bindLegacyDepartures re-exports the pinned scheduler hold for this migration.
// Never authorize an unmount from the journal alone, even on replay.
func (r *rebuildRun) bindLegacyDepartures(ctx context.Context) (*legacyReplay, error) {
	if r.transfer == nil {
		return nil, errRebuildOwner
	}
	saved, recorded := r.op.SourceRuntimeRecovery["departedAgentIds"]
	if !recorded {
		return nil, nil
	}
	departed, ok := savedAgentIDs(saved, r.slug)
	if !ok {
		return nil, errRebuildOwner
	}
	if _, bound := r.transfer.NativeExport["departedAgentIdsHash"]; bound {
		return nil, nil
	}
	revision := r.transfer.Revision
	var replay *legacyReplay
	for _, id := range departed {
		if isProjectCoach(r.slug, id) {
			continue
		}
		project := strings.TrimSuffix(strings.TrimPrefix(id, projectCoachPrefix(r.slug)), "-coach")
		if r.phase != "excluding" || len(project) > 16 || !legacyProjectID.MatchString(project) || strings.Contains(project, "-proj-") || id != projectCoachID(r.slug, project) {
			return nil, errRebuildOwner
		}
		replay = &legacyReplay{revision: revision, departed: departed}
	}
	out, err := r.call(ctx, true, "scheduler", map[string]any{"phase": "export", "retainNonportable": true})
	if err != nil {
		return nil, err
	}
	snap := nestedMap(out, "snapshot")
	listed, ok := savedAgentIDs(snap["agentIds"], r.slug)
	if !ok || snap["operationId"] != r.mig || !reflect.DeepEqual(out["agentIds"], snap["agentIds"]) {
		return nil, errRebuildOwner
	}
	if err := r.checkProjectOwners(ctx, listed, replay != nil); err != nil {
		return nil, err
	}
	slices.Sort(listed)
	err = r.tx(ctx, func(tx *platformstate.Store) error {
		if r.transfer.Revision != revision || !reflect.DeepEqual(saved, r.op.SourceRuntimeRecovery["departedAgentIds"]) {
			return errRebuildOwner
		}
		export := maps.Clone(r.transfer.NativeExport)
		kept, ok := savedAgentIDs(export["agentIds"], r.slug)
		if !ok || !reflect.DeepEqual(export["agentIds"], nestedMap(export, "snapshot")["agentIds"]) {
			return errRebuildOwner
		}
		expected, err := joinDepartures(kept, departed)
		if err != nil {
			return err
		}
		if !slices.Equal(expected, listed) {
			return errRebuildOwner
		}
		if replay != nil {
			// The original request also covers registered archives absent
			// from the scheduler export. Use the exact exclusion checkpoint.
			frozen, ok := savedAgentIDs(nestedMap(r.op.SourceRuntimeRecovery, "sharedSourceExclusionStarted")["excludedAgentIds"], r.slug)
			if !ok {
				return errRebuildOwner
			}
			for _, id := range kept {
				if !slices.Contains(frozen, id) {
					return errRebuildOwner
				}
			}
			replay.held, err = joinDepartures(frozen, departed)
			return err
		}
		export["departedAgentIdsHash"] = helm.CanonicalFingerprint(departed)
		return tx.ScheduleTransfers.Patch(ctx, r.uid, r.mig, map[string]any{"nativeExport": export}, revision)
	})
	if err != nil {
		return nil, err
	}
	return replay, nil
}

// withDeparted adds the deleted projects' agents saved at the checkpoint.
func (r *rebuildRun) withDeparted(roster []string) ([]string, error) {
	if r.transfer == nil {
		return nil, errRebuildOwner
	}
	saved, recorded := r.op.SourceRuntimeRecovery["departedAgentIds"]
	fingerprint, bound := r.transfer.NativeExport["departedAgentIdsHash"]
	if !recorded && !bound {
		return roster, nil
	}
	departed, ok := savedAgentIDs(saved, r.slug)
	if !r.automatic || !ok || fingerprint != helm.CanonicalFingerprint(departed) {
		return nil, errRebuildOwner
	}
	for _, id := range departed {
		if !isProjectCoach(r.slug, id) {
			return nil, errRebuildOwner
		}
	}
	return joinDepartures(roster, departed)
}

func joinDepartures(roster, departed []string) ([]string, error) {
	if len(roster)+len(departed) > maxSharedAgents {
		return nil, rebuildAck("source gateway holds too many agents")
	}
	held := slices.Sorted(slices.Values(slices.Concat(roster, departed)))
	if len(slices.Compact(slices.Clone(held))) != len(held) {
		return nil, fmt.Errorf("%w (deleted project agent is registered again)", errRebuildOwner)
	}
	return held, nil
}

// admitExclusion refuses to start exclusion if the agents changed since the
// checkpoint: the source rejects an unmount that omits an agent it still holds,
// and a deleted project must not exist again. Once exclusion starts the move
// must finish. The source provisions nothing for a quiescing tenant, so it can
// only hold the deleted project's agent.
func (r *rebuildRun) admitExclusion(ctx context.Context, tx *platformstate.Store, roster, checked []string) error {
	held, err := r.withDeparted(roster)
	if err != nil {
		return err
	}
	if !slices.Equal(held, checked) {
		return errRebuildOwner
	}
	exported, ok := savedAgentIDs(r.transfer.NativeExport["agentIds"], r.slug)
	if !ok || !reflect.DeepEqual(r.transfer.NativeExport["agentIds"], nestedMap(r.transfer.NativeExport, "snapshot")["agentIds"]) {
		return rebuildAck("saved schedule export has an invalid agent list")
	}
	for _, id := range exported {
		if !slices.Contains(roster, id) {
			return fmt.Errorf("%w (agent %s was removed after the checkpoint)", errRebuildOwner, id)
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

func (r *rebuildRun) excludeShared(ctx context.Context, replay *legacyReplay) ([]string, error) {
	var agents, held []string
	if err := r.tx(ctx, func(tx *platformstate.Store) error {
		var err error
		if agents, err = r.sharedAgents(ctx, tx); err != nil {
			return err
		}
		if replay != nil {
			saved, ok := savedAgentIDs(r.op.SourceRuntimeRecovery["departedAgentIds"], r.slug)
			if !ok || !r.automatic || r.phase != "excluding" || r.transfer == nil || r.transfer.Revision != replay.revision || !slices.Equal(saved, replay.departed) {
				return errRebuildOwner
			}
			current, err := joinDepartures(agents, saved)
			if err != nil || !slices.Equal(current, replay.held) {
				return errRebuildOwner
			}
			held = replay.held
		} else {
			held, err = r.withDeparted(agents)
		}
		return err
	}); err != nil {
		return nil, err
	}
	if err := r.observeSource(ctx); err != nil {
		return nil, err
	}
	if err := r.checkProjectOwners(ctx, held, replay != nil); err != nil {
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
	if err := r.checkProjectOwners(ctx, held, true); err != nil {
		return nil, err
	}
	return agents, nil
}

// Even a valid project ID can equal a different workspace's primary coach.
// Reject both mounted and incoming owners on the pinned source pod.
func (r *rebuildRun) checkProjectOwners(ctx context.Context, ids []string, detached bool) error {
	// Every ambiguous ID contains the project separator, even when
	// it is the only primary coach in a workspace named like a project.
	if !detached && !slices.ContainsFunc(ids, func(id string) bool { return strings.Contains(id, "-proj-") }) {
		return nil
	}
	roster, err := r.d.surge.ErasureRoster(ctx, r.pod, r.from)
	if err != nil {
		return err
	}
	for _, owner := range slices.Concat(roster.Customers, roster.MigratingIn) {
		if owner == r.slug {
			if detached {
				return fmt.Errorf("%w: %w", errRebuildOwner, rebuildAck("source gateway still lists the tenant"))
			}
			continue
		}
		for _, id := range ids {
			if migration.AgentForSlug(id, owner) {
				return fmt.Errorf("%w (agent %s overlaps another tenant)", errRebuildOwner, id)
			}
		}
	}
	return nil
}
