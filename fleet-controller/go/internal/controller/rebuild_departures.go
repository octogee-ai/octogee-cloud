package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

// The isolated scheduler holds directories left behind by deleted projects.
// Its periodic checkpoint covers configured agents only. Allow just that
// difference, then verify the live jobs, scratch and commits against the
// original approval again. The entire source VM stays fenced as one writer.
func (r *rebuildRun) isolatedDeparturePlan(ctx context.Context, tx *platformstate.Store, snap map[string]any) (*adminapi.RebuildPlan, []string, error) {
	held, ok := savedAgentIDs(snap["agentIds"], r.slug)
	retained, known := snap["retainedJobIds"].([]any)
	if !ok || !known || len(retained) != 0 || snap["operationId"] != r.mig {
		return nil, nil, errRebuildApproval
	}
	approved, err := adminapi.ReadRebuildPlan(ctx, tx, r.u, r.from, r.epoch, textField(r.approval, "configRevision"))
	if err != nil {
		return nil, nil, err
	}
	if approved == nil || !approved.Approved(r.approval) {
		return nil, nil, errRebuildApproval
	}
	kept, ok := savedAgentIDs(approved.Snapshot["agentIds"], r.slug)
	if !ok || len(held) <= len(kept) {
		return nil, nil, errRebuildApproval
	}
	slices.Sort(held)
	departed := slices.DeleteFunc(slices.Clone(held), func(id string) bool { return slices.Contains(kept, id) })
	all, err := joinDepartures(kept, departed)
	if err != nil || !slices.Equal(held, all) {
		return nil, nil, errRebuildApproval
	}
	if err := r.checkRemovedProjects(ctx, tx, departed); err != nil {
		return nil, nil, err
	}
	plan, err := r.plan(ctx, tx, withoutAgents(snap, departed))
	return plan, departed, err
}

func (r *rebuildRun) checkRemovedProjects(ctx context.Context, tx *platformstate.Store, departed []string) error {
	registered, err := r.sharedAgents(ctx, tx)
	if err != nil {
		var refusal *adminapi.HTTPRefusalError
		if errors.As(err, &refusal) {
			return errRebuildApproval
		}
		return err
	}
	projects, err := tx.Workspaces.ListProjects(ctx, r.slug)
	if err != nil {
		return err
	}
	for _, id := range departed {
		if !isProjectCoach(r.slug, id) || slices.Contains(registered, id) {
			return errRebuildApproval
		}
		for _, project := range projects {
			if projectCoachID(r.slug, project.ProjectSlug) == id {
				return errRebuildApproval
			}
		}
	}
	removed, err := tx.AgentStores.RemovedProjectAgents(ctx, r.uid, departed)
	if err != nil {
		return err
	}
	for _, id := range departed {
		if !removed[id] {
			return errRebuildApproval
		}
		user, err := tx.Users.FindByAgent(ctx, id, "")
		if err != nil {
			return err
		}
		if user != nil {
			return errRebuildApproval
		}
		// Another workspace's primary coach can have the same spelling.
		slug := strings.TrimSuffix(strings.TrimPrefix(id, "octogee-"), "-coach")
		owner, err := tx.Users.FindBySlug(ctx, slug)
		if err != nil {
			return err
		}
		if owner != nil {
			return errRebuildApproval
		}
	}
	return nil
}

// Keep source-only identities bound to the saved transfer across restarts.
// Recheck project ownership before stopping the VM and committing cutover.
func (r *rebuildRun) checkIsolatedDepartures(ctx context.Context, tx *platformstate.Store) error {
	raw, recorded := r.op.SourceRuntimeRecovery["departedAgentIds"]
	export := r.transfer.NativeExport
	hash, bound := export["departedAgentIdsHash"]
	if !recorded && !bound {
		return nil
	}
	departed, ok := savedAgentIDs(raw, r.slug)
	kept, valid := savedAgentIDs(export["agentIds"], r.slug)
	if !ok || !valid || hash != helm.CanonicalFingerprint(departed) || !reflect.DeepEqual(export["agentIds"], nestedMap(export, "snapshot")["agentIds"]) {
		return errRebuildOwner
	}
	if _, err := joinDepartures(kept, departed); err != nil {
		return errRebuildOwner
	}
	if r.phase == "saved" || r.phase == "staged" {
		return r.checkRemovedProjects(ctx, tx, departed)
	}
	return nil
}
