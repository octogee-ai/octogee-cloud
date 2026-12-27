package controller

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var initialConfigSharedSlot = regexp.MustCompile("^shared-[a-f0-9]{12}$")

func compensatedSharedRetryChain(
	current platformstate.OperationRecord,
	history []platformstate.OperationRecord,
	verifyParent func(child, parent platformstate.OperationRecord) (bool, error),
) (map[string]bool, bool, error) {
	byID := make(map[string]platformstate.OperationRecord, len(history))
	for _, op := range history {
		byID[op.ID] = op
	}
	compensated := map[string]bool{}
	child := current
	for child.Input["sharedRebuildRetryOf"] != nil {
		parentID := textField(child.Input, "sharedRebuildRetryOf")
		if parentID == "" || parentID == current.ID || compensated[parentID] {
			return nil, false, nil
		}
		parent, ok := byID[parentID]
		if !ok {
			return nil, false, nil
		}
		valid, err := verifyParent(child, parent)
		if err != nil {
			return nil, false, err
		}
		if !valid || parent.RestoreAttempt != nil || parent.Status != "failed" || parent.CutoverCommittedAt != nil || len(parent.SourceRuntimeRecovery) != 1 || parent.SourceRuntimeRecovery["sharedSourceRollback"] != "complete" {
			return nil, false, nil
		}
		compensated[parentID] = true
		child = parent
	}
	return compensated, true, nil
}

func (r *rebuildRun) initialConfig(ctx context.Context) ([2]int64, error) {
	var proof [2]int64
	err := r.tx(ctx, func(tx *platformstate.Store) error {
		u := r.u
		if !u.Admitted || u.CreatedAt == nil || u.Provisioning.StartedAt == nil || u.Provisioning.GitCreatedAt == nil || *u.CreatedAt <= 0 || *u.CreatedAt > *u.Provisioning.StartedAt || *u.Provisioning.StartedAt > *u.Provisioning.GitCreatedAt || u.ActivationLease["targetGatewayId"] != nil || u.ActivationLease["status"] != nil && u.ActivationLease["status"] != "parked" || u.Fences.PendingNativeSchedulerRetirement != nil || !initialConfigSharedSlot.MatchString(r.from) {
			return nil
		}
		h := u.Home
		if h.HomeDisk != nil || h.HomeCheckpoint != nil || h.Computer != nil || h.HomeArchive != nil || h.HomeMigration != nil || h.HomeStorage != nil || h.HomeCapacity != nil || len(h.HomeErasure) > 0 || h.ProjectStorageNativeBoot != nil {
			return nil
		}
		history, err := tx.Journal.ListOperationsForUID(ctx, r.uid, "migrate-user", nil)
		if err != nil {
			return err
		}
		compensated, ok, err := compensatedSharedRetryChain(*r.op, history, func(child, parent platformstate.OperationRecord) (bool, error) {
			return adminapi.IsSharedRetryParent(ctx, tx, child, parent)
		})
		if err != nil || !ok {
			return err
		}
		var moves []platformstate.OperationRecord
		for _, op := range history {
			if op.ID == r.id {
				continue
			}
			if op.RestoreAttempt != nil || op.SourceRuntimeRecovery != nil && !compensated[op.ID] {
				return nil
			}
			if op.CutoverCommittedAt != nil {
				moves = append(moves, op)
			}
		}
		if len(moves) != r.epoch {
			return nil
		}
		slices.SortFunc(moves, func(a, b platformstate.OperationRecord) int {
			if *a.CutoverCommittedAt < *b.CutoverCommittedAt {
				return -1
			}
			if *a.CutoverCommittedAt == *b.CutoverCommittedAt {
				return 0
			}
			return 1
		})
		var prev int64
		var current string
		for _, op := range moves {
			from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
			if op.Status != "succeeded" || !initialConfigSharedSlot.MatchString(from) || !initialConfigSharedSlot.MatchString(to) || from == to || current != "" && current != from || *op.CutoverCommittedAt <= prev {
				return nil
			}
			current, prev = to, *op.CutoverCommittedAt
		}
		if current == "" || current == r.from {
			proof = [2]int64{*u.Provisioning.StartedAt, *u.Provisioning.GitCreatedAt}
		}
		return nil
	})
	return proof, err
}
func (r *rebuildRun) initializeShared(ctx context.Context) (string, error) {
	if r.d.initializeSharedConfig == nil {
		return "", nil
	}
	before, err := r.initialConfig(ctx)
	if err != nil || before[0] == 0 {
		return "", err
	}
	commit, err := r.d.initializeSharedConfig(ctx, r.uid, r.slug, before[0], before[1])
	if err != nil {
		return "", err
	}
	after, err := r.initialConfig(ctx)
	if err != nil {
		return "", err
	}
	if before != after {
		return "", errRebuildOwner
	}
	return commit, nil
}

// autoSourceReceipts checks the source export against the registered agents. It
// returns the agents of deleted projects that the source gateway still holds,
// and those that only a leftover store record still names.
func (r *rebuildRun) autoSourceReceipts(ctx context.Context, tx *platformstate.Store, snap map[string]any, started, now int64) (departed, forgotten []string, err error) {
	switch {
	case started < r.prior.UpdatedAt:
		return nil, nil, rebuildAck("schedule export is older than the source assignment")
	case number(r.u.WorkspaceCheckpoint["observedAt"]) > now:
		return nil, nil, rebuildAck("workspace checkpoint time is in the future")
	case snap["operationId"] != r.mig:
		return nil, nil, rebuildAck("schedule export belongs to another operation")
	}
	roster, err := r.sharedAgents(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	projects, err := tx.Workspaces.ListProjects(ctx, r.slug)
	if err != nil {
		return nil, nil, err
	}
	listed, _ := snap["agentIds"].([]any)
	if len(listed) > maxSharedAgents {
		return nil, nil, rebuildAck("source gateway holds too many agents")
	}
	unregistered := make(map[string]bool, len(listed))
	for _, v := range listed {
		id, ok := v.(string)
		if !ok || unregistered[id] {
			return nil, nil, rebuildAck("schedule export has an invalid agent list")
		}
		unregistered[id] = true
	}
	existing := map[string]bool{}
	for _, project := range projects {
		id := projectCoachID(r.slug, project.ProjectSlug)
		existing[id] = true
		if project.OwnerUID == r.uid && migration.ArchivedProject(project) && !unregistered[id] {
			roster = slices.DeleteFunc(roster, func(v string) bool { return v == id })
		}
	}
	for _, id := range roster {
		held, deleted := unregistered[id], isProjectCoach(r.slug, id) && !existing[id]
		known := r.u.OpenClaw.AgentID == id || slices.Contains(r.u.Agents.AgentIDs, id)
		switch {
		case held && deleted:
			return nil, nil, rebuildAck("source gateway still holds registered agent " + id + " of a deleted project")
		case deleted && !known:
			forgotten = append(forgotten, id)
			continue
		case !held:
			return nil, nil, rebuildAck("source gateway does not hold registered agent " + id)
		}
		delete(unregistered, id)
	}
	departed = slices.Sorted(maps.Keys(unregistered))
	if len(departed) == 0 {
		return nil, forgotten, nil
	}
	jobs, ok := snap["jobs"].([]any)
	if !ok {
		return nil, nil, rebuildAck("schedule export has no job list")
	}
	owners := map[string]bool{}
	for _, v := range jobs {
		job, _ := v.(map[string]any)
		owner := textField(job, "agentId")
		if owner == "" {
			return nil, nil, rebuildAck("schedule export has a job without an agent")
		}
		owners[owner] = true
	}
	for _, id := range departed {
		if !isProjectCoach(r.slug, id) {
			return nil, nil, rebuildAck("source gateway holds unknown agent " + id)
		}
		if existing[id] {
			return nil, nil, rebuildAck("agent " + id + " of an existing project is not registered")
		}
		if owners[id] {
			return nil, nil, rebuildAck("agent " + id + " of a deleted project still has scheduled jobs")
		}
	}
	retained, ok := snap["retainedJobIds"].([]any)
	if !ok {
		return nil, nil, rebuildAck("schedule export does not say which jobs cannot move")
	}
	if len(retained) > 0 {
		return nil, nil, rebuildAck("scheduled jobs that cannot move may belong to deleted project agents " + strings.Join(departed, ", "))
	}
	return departed, forgotten, nil
}

func projectCoachID(slug, project string) string {
	return projectCoachPrefix(slug) + project + "-coach"
}

func projectCoachPrefix(slug string) string { return "octogee-" + slug + "-proj-" }

// Match the broker's project IDs. A workspace slug can contain hyphens,
// so an owner prefix alone cannot establish a deleted project's identity.
var departedProjectID = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

func isProjectCoach(slug, id string) bool {
	project := strings.TrimSuffix(strings.TrimPrefix(id, projectCoachPrefix(slug)), "-coach")
	return departedProjectID.MatchString(project) && id == projectCoachID(slug, project) && migration.AgentForSlug(id, slug)
}
