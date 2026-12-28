package provisioner

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type transferClaim struct {
	operatorRebind   operatorRebind
	preSource        string
	sameGateway      bool
	heldFor          string
	assignmentState  string
	builderClaimedAt int64
	custody          sourcetransferstage.IdentityCustody
	roster           fleetbroker.AgentAnchorsResponse
}

const (
	platformReadLimit   = 10 * time.Second
	platformRetryPause  = time.Second
	platformRetryWindow = 30 * time.Second
)

// awaitClaim serves the keys and pre handlers of a move, whose owner still
// works, so waiting costs them nothing. A surge pauses its owners before keys.
// Only an answer decides whether the source changed; a missing one is read again.
func (m *MigrationHTTPState) awaitClaim(ctx context.Context, scope transferScope, source bool) (transferClaim, error) {
	if scope.mode != "keys" && scope.mode != "pre" || strings.HasPrefix(scope.migration, "surge-") {
		return m.transferClaim(ctx, scope, source)
	}
	window, cancel := context.WithTimeout(ctx, platformRetryWindow)
	defer cancel()
	for first := true; ; first = false {
		attempt, done := context.WithTimeout(window, platformReadLimit)
		claim, err := m.transferClaim(attempt, scope, source)
		done()
		if !platformUnavailable(err) {
			return claim, err
		}
		if first && m.Log != nil {
			m.Log("[native-sync] waiting for the platform")
		}
		if sleepCtx(window, platformRetryPause) != nil {
			return claim, err
		}
	}
}

func platformUnavailable(err error) bool {
	var answer *fleetbroker.HTTPError
	if errors.As(err, &answer) {
		return answer.Status >= http.StatusInternalServerError
	}
	var transport net.Error
	return errors.As(err, &transport) || errors.Is(err, io.ErrUnexpectedEOF)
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
	// Keys and the initial copy precede source quiescence. The broker
	// authorizes the retained Builder overlay at this stage, not an anchor
	// handoff. Final publication always needs the quiescing migration below.
	if !source && m.Lifecycle.Isolated {
		owner, err := m.freshClaim(scope.slug)
		if err != nil || owner.OverlayAppliedAt == nil {
			return claim, staleSource
		}
		claim.builderClaimedAt = owner.ClaimedAt
		if scope.mode == "keys" || scope.mode == "pre" {
			snap, err := m.Lifecycle.Broker.UserSnapshot(ctx, owner.OwnerUID)
			if err != nil {
				return claim, err
			}
			if snap == nil || snap.UID != owner.OwnerUID || snap.Slug != scope.slug || snap.GatewayID == m.GatewayID || snap.Status != "complete" {
				return claim, staleSource
			}
			claim.preSource = snap.GatewayID
			claim.custody.UID = owner.OwnerUID
			if !claim.custody.Valid() {
				return claim, staleSource
			}
			return claim, nil
		}
	}
	input := fleetbroker.ReadAgentAnchorsInput{Slug: scope.slug}
	var assigned transferCustody
	if source {
		start, err := m.sourceCustody(ctx, scope.slug)
		if err != nil {
			return claim, err
		}
		claim.custody.UID, claim.custody.Epoch = start.uid, &start.epoch
		if claim.custody.PodUID != start.pod {
			return claim, staleSource
		}
		claim.assignmentState = start.state
		assigned = start
		if m.Lifecycle.Isolated {
			if err := m.bindBuilderSource(ctx, scope, &claim); err != nil {
				return claim, err
			}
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
	if source && input.MigrationID == "" && roster.Migration == nil && (len(roster.ArchivedAgentIDs)+len(roster.InactiveProjectAgentIDs)) == 0 {
		assigned.retainUnmounted(&roster)
	}
	claim.roster = roster
	if source {
		// A resumed source reads ordinary anchors. Its authenticated
		// assignment snapshot, not the staged account, identifies its owner.
		claim.roster.MattermostUserID = ""
		if !m.Lifecycle.Isolated && assigned.snapshot.CustomerMMUserID != nil {
			claim.roster.MattermostUserID = *assigned.snapshot.CustomerMMUserID
		}
	}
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
	for _, id := range slices.Concat(roster.ArchivedAgentIDs, roster.InactiveProjectAgentIDs) {
		if !seen[id] || identity.ParseAgentID(id).Kind != identity.AgentKindProject {
			return claim, staleSource
		}
		delete(seen, id)
	}
	assignment, migration := roster.Assignment, roster.Migration
	if source {
		// A Shared rollout returns only assignment proof to its sender.
		// A migration envelope here would identify the receiving pod.
		if strings.HasPrefix(scope.migration, "surge-") && migration != nil {
			return claim, staleSource
		}
		if scope.mode == "final" && !m.Lifecycle.Isolated && (assignment == nil || assignment.State != "quiescing" ||
			migration == nil && !strings.HasPrefix(scope.migration, "surge-")) {
			return claim, staleSource
		}
		if assignment != nil && (assignment.UID != claim.custody.UID || assignment.Epoch != *claim.custody.Epoch || assignment.RestorePending) {
			return claim, staleSource
		}
		if migration != nil && (migration.SourceGatewayID != m.GatewayID || migration.SourceEpoch != *claim.custody.Epoch || migration.MigrationID != scope.migration || migration.ClaimStartedAt <= 0) {
			return claim, staleSource
		}
	} else {
		if assignment == nil || migration == nil || assignment.UID == "" || assignment.State != "quiescing" || assignment.RestorePending ||
			assignment.Epoch < 0 || assignment.Epoch != migration.SourceEpoch || migration.MigrationID != scope.migration ||
			migration.SourceGatewayID == "" || migration.ClaimStartedAt <= 0 || roster.State != nil || len(roster.Auxiliary) != 0 {
			return claim, staleSource
		}
		if migration.SourceGatewayID == m.GatewayID {
			// The broker binds a replacement receiver to the original
			// operation ID. Its pod UID can differ from the logical target.
			prefix := "surge-" + m.GatewayID + "-"
			if m.Lifecycle.Isolated || !strings.HasPrefix(scope.migration, prefix) || len(scope.migration) == len(prefix) || roster.SharedToShared || roster.BuilderToShared {
				return claim, staleSource
			}
			claim.sameGateway = true
		} else if strings.HasPrefix(scope.migration, "surge-") {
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
		return previous.unchanged(now)
	}
}

func (previous transferClaim) unchanged(now transferClaim) error {
	if previous.preSource != now.preSource || previous.heldFor != now.heldFor || previous.assignmentState != now.assignmentState || previous.builderClaimedAt != now.builderClaimedAt || !previous.custody.Equal(now.custody) || !reflect.DeepEqual(previous.roster, now.roster) {
		return staleSource
	}
	return nil
}

// Capture a single authority for the workspace witness and anchor files.
// A claim rollover, roster change or pod replacement invalidates both.
func (m *MigrationHTTPState) handoff(scope transferScope, claim transferClaim, root string) (sourcetransferstage.PostgresHandoff, sourcetransferstage.WorkspacePlan) {
	source := claim.custody.Epoch != nil
	current := m.stillCurrent(scope, source, claim)
	handoff := sourcetransferstage.PostgresHandoff{
		Slug: scope.slug, Anchors: slices.Clone(claim.roster.Anchors), Current: current, Ops: runtimerestore.NodeAnchorOps{LookupEnv: m.LookupEnv},
	}
	workspace := sourcetransferstage.WorkspacePlan{Root: root, Slug: scope.slug, Custody: claim.custody, Current: current}
	for _, a := range handoff.Anchors {
		workspace.Agents = append(workspace.Agents, a.AgentID)
	}
	return handoff, workspace
}

// Stores always travel under the same custody and schema checks.
// Only the broker can authorize omission from the running configuration.
func (c transferClaim) unmounted(id string) bool {
	return slices.Contains(c.roster.ArchivedAgentIDs, id) || slices.Contains(c.roster.InactiveProjectAgentIDs, id)
}
func (c transferClaim) activeRoster(dirs map[string]string) ([]fleetbroker.AgentAnchor, error) {
	var active []fleetbroker.AgentAnchor
	for _, a := range c.roster.Anchors {
		if c.unmounted(a.AgentID) {
			continue
		}
		if dirs[a.AgentID] == "" {
			return nil, errRefuseStage
		}
		active = append(active, a)
	}
	if len(active) == 0 || len(active) != len(dirs) {
		return nil, errRefuseStage
	}
	return active, nil
}

func (s transferCustody) retainUnmounted(roster *fleetbroker.AgentAnchorsResponse) {
	serving := map[string]bool{}
	if s.snapshot != nil {
		for _, agent := range s.snapshot.ProjectAgents {
			if agent.Active() && identity.IsValidProjectID(agent.ProjectID) {
				serving["octogee-"+s.snapshot.Slug+"-proj-"+agent.ProjectID+"-coach"] = true
			}
		}
	}
	for _, anchor := range roster.Anchors {
		id := anchor.AgentID
		if s.archived[id] {
			roster.ArchivedAgentIDs = append(roster.ArchivedAgentIDs, id)
		} else if s.snapshot != nil && identity.ParseAgentID(id).Kind == identity.AgentKindProject && sysconfig.AgentIDBelongsToConfigOwner(id, s.snapshot.Slug) && !serving[id] {
			// A detached agent can disappear entirely from the snapshot.
			roster.InactiveProjectAgentIDs = append(roster.InactiveProjectAgentIDs, id)
		}
	}
	slices.Sort(roster.InactiveProjectAgentIDs)
	slices.Sort(roster.ArchivedAgentIDs)
}
