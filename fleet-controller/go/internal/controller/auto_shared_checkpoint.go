package controller

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"regexp"
	"slices"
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
func (r *rebuildRun) autoSourceReceipts(ctx context.Context, tx *platformstate.Store, snap map[string]any, started, now int64) error {
	if started < r.prior.UpdatedAt || number(r.u.WorkspaceCheckpoint["observedAt"]) > now || snap["operationId"] != r.mig {
		return errRebuildAck
	}
	roster, err := r.sharedAgents(ctx, tx)
	if err != nil {
		return err
	}
	projects, err := tx.Workspaces.ListProjects(ctx, r.slug)
	if err != nil {
		return err
	}
	scheduled, _ := snap["agentIds"].([]any)
	for _, project := range projects {
		if project.OwnerUID != r.uid || value(project.Status) != "archived" && value(project.CommercialLifecycleStatus) != "archived" {
			continue
		}
		id := "octogee-" + r.slug + "-proj-" + project.ProjectSlug + "-coach"
		if !slices.Contains(scheduled, any(id)) {
			roster = slices.DeleteFunc(roster, func(v string) bool { return v == id })
		}
	}
	ids := make([]any, len(roster))
	for i, v := range roster {
		ids[i] = v
	}
	if !sameAgentSet(ids, scheduled) {
		return errRebuildAck
	}
	return nil
}
