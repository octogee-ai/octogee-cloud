package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// A retained pod must prove its stores against a prior report, never against
// values it publishes itself during recovery. Report only after cutover.
func (l *LifecycleService) reportServingAnchors(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	slug := l.BuilderSlug
	l.mu.Lock()
	desired, snapshot := l.desiredUsers[slug], l.snapshotsBySlug[slug]
	l.mu.Unlock()
	if !l.IsConfiguredUser(slug) || !desired.EnsureAllowed || validateMount(snapshot, desired.UID, slug, l.GatewayID) != nil ||
		snapshot.Status != "complete" || snapshot.RuntimeMutationFenced == nil || snapshot.RuntimeReset != nil {
		return nil
	}
	owner, err := identity.ReadUserClaim(l.OpenClawDir, l.GatewayID)
	if err != nil || owner == nil || owner.OwnerUID != desired.UID || owner.BuilderSlug != slug || owner.OverlayAppliedAt == nil {
		return staleSource
	}
	if owner.LeaseID == nil || owner.Generation == nil || *owner.Generation <= 0 || *owner.LeaseID == "" {
		return staleSource
	}
	root, ops := runtimerestore.OpenClawStateRoot(l.LookupEnv), l.mountAnchorOps
	raw, err := os.ReadFile(l.OpenClawConfig)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		return err
	}
	ids := runtimerestore.AgentIDsFromConfig(config)
	if !slices.Contains(ids, "octogee-"+slug+"-coach") {
		return errRefuseStage
	}
	for _, id := range ids {
		if id != SafeDefaultAgentID && !sysconfig.AgentIDBelongsToConfigOwner(id, slug) {
			return errRefuseStage
		}
		if err := runtimerestore.AssertUserStorePath(root, runtimerestore.AgentStorePath(root, id)); err != nil {
			return err
		}
	}
	if err := runtimerestore.AssertUserStorePath(root, runtimerestore.LocalStateStorePath(root)); err != nil {
		return err
	}
	agents, err := runtimerestore.ReadLocalAgentAnchors(ctx, ops, root, ids)
	if err != nil {
		return err
	}
	// The safe router may not have opened an agent store yet.
	if len(agents) != len(ids) && (len(agents) != len(ids)-1 || !slices.Contains(ids, SafeDefaultAgentID) || slices.ContainsFunc(agents, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == SafeDefaultAgentID })) {
		return errRefuseStage
	}
	state, err := runtimerestore.ReadLocalGatewayStateAnchor(ctx, ops, root)
	if err != nil || state == nil {
		return errRefuseStage
	}
	aux, err := runtimerestore.ReadLocalAuxiliaryAnchors(ctx, ops, root)
	if err != nil {
		return err
	}
	input := fleetbroker.ReportAgentAnchorsInput{UID: desired.UID, Slug: slug, ConfiguredAgentIDs: ids, Anchors: agents, State: state, Auxiliary: aux}
	roster, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil {
		return err
	}
	if len(roster) != 1 || roster[0].UID != desired.UID || roster[0].State != "serving" || roster[0].RestorePending {
		return staleSource
	}
	input.AssignmentEpoch, input.AssignmentState = &roster[0].Epoch, roster[0].State
	wire, err := json.Marshal(input)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(wire)
	l.mu.Lock()
	reported := digest == l.reportedAnchors
	l.mu.Unlock()
	if reported {
		return nil
	}

	if err := runtimerestore.VerifyGatewayStateAnchorInPostgres(ctx, ops, *state); err != nil {
		return err
	}
	for _, a := range agents {
		if err := runtimerestore.VerifyAgentAnchorInPostgres(ctx, ops, a); err != nil {
			return err
		}
	}
	for _, a := range aux {
		if err := runtimerestore.VerifyAuxiliaryAnchorInPostgres(ctx, ops, a); err != nil {
			return err
		}
	}
	id, err := l.Broker.Base.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{NativeBoot: true})
	if err != nil || id == nil || id.State != "claimed" || id.BootMode != "normal" || id.OwnerUID != owner.OwnerUID || id.BuilderSlug != slug ||
		id.Generation == nil || id.LeaseID == nil || *owner.Generation != *id.Generation || *owner.LeaseID != *id.LeaseID {
		return staleSource
	}
	// An ordinary report retires absent active agent records. A stale or
	// partially written local roster must never authorize such a deletion.
	recorded, err := l.Broker.Base.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{UID: desired.UID, Slug: slug})
	if err != nil {
		return err
	}
	for _, a := range recorded.Anchors {
		if !slices.Contains(ids, a.AgentID) {
			parsed := identity.ParseAgentID(a.AgentID)
			if parsed.Kind != identity.AgentKindProject || parsed.Username != slug || !slices.Contains(snapshot.ArchivedProjectIDs, parsed.Project) {
				return errRefuseStage
			}
		}
	}
	gate, err := l.ProcessGate.Read()
	if err != nil || gate == nil || gate.PodUID == "" || gate.PodUID != l.LookupEnv("POD_UID") || gate.Role != "normal" || gate.Phase != "running" || gate.Mode != "permitted" || !HasMountedMarker(l.CustomersDir, slug) {
		return staleSource
	}
	if err := l.Broker.Base.ReportAgentAnchors(ctx, input); err != nil {
		return err
	}
	l.mu.Lock()
	l.reportedAnchors = digest
	l.mu.Unlock()
	return nil
}
