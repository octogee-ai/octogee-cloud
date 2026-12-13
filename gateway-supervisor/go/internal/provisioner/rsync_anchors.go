package provisioner

import (
	"context"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type transferClaim struct {
	custody sourcetransferstage.IdentityCustody
	roster  fleetbroker.AgentAnchorsResponse
}

// Match the bundled provisioner's two distinct reads. Sources first
// establish their own assignment. Targets have no assignment yet and must
// discover the uid through a broker-authorized migration, never the RPC.
func (m *MigrationHTTPState) transferClaim(ctx context.Context, scope transferScope, source bool) (transferClaim, error) {
	var claim transferClaim
	if m.Lifecycle == nil || m.Lifecycle.Broker == nil || m.Lifecycle.Broker.Base == nil || m.LookupEnv == nil {
		return claim, staleSource
	}
	claim.custody = sourcetransferstage.IdentityCustody{MigrationID: scope.migration, GatewayID: m.GatewayID, PodUID: m.LookupEnv("POD_UID")}
	input := fleetbroker.ReadAgentAnchorsInput{Slug: scope.slug}
	if source {
		start, err := m.sourceCustody(ctx, scope.slug)
		if err != nil {
			return claim, err
		}
		claim.custody.UID, claim.custody.Epoch = start.uid, &start.epoch
		if claim.custody.PodUID != start.pod {
			return claim, staleSource
		}
		input.UID = start.uid
		if scope.mode == "keys" {
			return claim, nil
		}
	}
	if !source || scope.mode == "final" || m.Lifecycle.Isolated {
		input.MigrationID = scope.migration
	}
	roster, err := m.Lifecycle.Broker.Base.ReadAgentAnchors(ctx, input)
	if err != nil {
		return claim, err
	}
	claim.roster = roster
	claim.roster.Anchors = nil
	seen := map[string]bool{}
	for _, a := range roster.Anchors {
		if source && a.AgentID == "octogee-unmatched-route" {
			continue
		}
		if !sysconfig.AgentIDBelongsToConfigOwner(a.AgentID, scope.slug) || !runtimerestore.IsAgentAnchorValid(a) || seen[a.AgentID] {
			return claim, staleSource
		}
		seen[a.AgentID] = true
		claim.roster.Anchors = append(claim.roster.Anchors, a)
	}
	assignment, migration := roster.Assignment, roster.Migration
	if source {
		current, err := m.sourceCustody(ctx, scope.slug)
		if err != nil || current.uid != claim.custody.UID || current.epoch != *claim.custody.Epoch || current.pod != claim.custody.PodUID {
			return claim, staleSource
		}
		if assignment != nil && (assignment.UID != current.uid || assignment.Epoch != current.epoch || assignment.RestorePending) {
			return claim, staleSource
		}
		if migration != nil && (migration.SourceGatewayID != m.GatewayID || migration.SourceEpoch != current.epoch || migration.MigrationID != scope.migration || migration.ClaimStartedAt <= 0) {
			return claim, staleSource
		}
	} else {
		if assignment == nil || migration == nil || assignment.UID == "" || assignment.State != "quiescing" || assignment.RestorePending ||
			assignment.Epoch < 0 || assignment.Epoch != migration.SourceEpoch || migration.MigrationID != scope.migration ||
			migration.SourceGatewayID == "" || migration.ClaimStartedAt <= 0 || roster.State != nil || len(roster.Auxiliary) != 0 {
			return claim, staleSource
		}
		claim.custody.UID = assignment.UID
	}
	if !claim.custody.Valid() {
		return claim, staleSource
	}
	return claim, nil
}

func (m *MigrationHTTPState) stillCurrent(scope transferScope, source bool, previous transferClaim) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		now, err := m.transferClaim(ctx, scope, source)
		if err != nil {
			return err
		}
		if !previous.custody.Equal(now.custody) || !reflect.DeepEqual(previous.roster, now.roster) {
			return staleSource
		}
		return nil
	}
}

// Capture a single authority for the workspace witness and anchor files.
// A claim rollover, roster change or pod replacement invalidates both.
func (m *MigrationHTTPState) handoff(ctx context.Context, scope transferScope, source bool, root string, private map[string]bool) (sourcetransferstage.PostgresHandoff, sourcetransferstage.WorkspacePlan, error) {
	var handoff sourcetransferstage.PostgresHandoff
	var workspace sourcetransferstage.WorkspacePlan
	if scope.mode != "final" {
		return handoff, workspace, staleSource
	}
	claim, err := m.transferClaim(ctx, scope, source)
	if err != nil {
		return handoff, workspace, err
	}
	current := m.stillCurrent(scope, source, claim)
	handoff = sourcetransferstage.PostgresHandoff{
		Slug: scope.slug, Anchors: slices.Clone(claim.roster.Anchors), Current: current, Ops: runtimerestore.NodeAnchorOps{LookupEnv: m.LookupEnv},
	}
	workspace = sourcetransferstage.WorkspacePlan{Root: root, Slug: scope.slug, Private: private, Custody: claim.custody, Current: current}
	for _, a := range handoff.Anchors {
		workspace.Agents = append(workspace.Agents, a.AgentID)
	}
	return handoff, workspace, nil
}
