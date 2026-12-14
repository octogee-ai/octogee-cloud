package provisioner

import (
	"context"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// Keyed config patches are additive. Detach only confirmed archived coaches,
// retaining their stores and anchors for a later return to Shared.
func (l *LifecycleService) detachArchivedProjects(ctx context.Context, snap *BrokerUserSnapshot) error {
	cfg, err := l.RPC.ConfigGet(ctx)
	if err != nil {
		return err
	}
	if cfg.ConfigRevisionHash == "" || cfg.ConfigRevisionHash != cfg.AppliedConfigHash || asMap(asMap(cfg.Config)["agents"]) == nil {
		return errUnconfirmed
	}
	slug := snap.Slug
	for _, agent := range sysconfig.AgentIDsFromConfigMap(asMap(cfg.Config)) {
		p := identity.ParseAgentID(agent)
		if p.Kind != identity.AgentKindProject || p.Username != slug || !slices.Contains(snap.ArchivedProjectIDs, p.Project) {
			continue
		}
		account := slug + "-proj-" + p.Project
		if asMap(asMap(asMap(asMap(cfg.Config)["channels"])["mattermost"])["accounts"])[account] != nil {
			return errUnconfirmed
		}
		claim, err := l.authorizeProjectDetach(ctx, snap, p.Project)
		if err != nil {
			return err
		}
		if err := l.RPC.ChannelsStop(ctx, "mattermost", account); err != nil {
			return err
		}
		// The stop can wait for a busy channel. Recheck before detaching.
		if current, err := l.authorizeProjectDetach(ctx, snap, p.Project); err != nil || current != claim {
			return staleSource
		}
		l.ConfigCache.Invalidate()
		if err := l.RPC.AgentsDetach(ctx, agent); err != nil && !IsAgentNotFoundRPCError(err) {
			return err
		}
	}
	return nil
}

type detachClaim struct {
	lease             string
	generation, epoch int64
}

func (l *LifecycleService) authorizeProjectDetach(ctx context.Context, snap *BrokerUserSnapshot, project string) (detachClaim, error) {
	uid, slug := snap.UID, snap.Slug
	owner, err := l.isolatedServingClaim(uid, slug)
	if err != nil {
		return detachClaim{}, err
	}
	if err := l.confirmServingClaim(ctx, owner); err != nil {
		return detachClaim{}, err
	}
	live, err := l.Broker.UserSnapshot(ctx, uid)
	if err != nil || validateMount(live, uid, slug, l.GatewayID) != nil || live.Status != "complete" || live.RuntimeMutationFenced == nil || live.RuntimeReset != nil ||
		!slices.Contains(live.ArchivedProjectIDs, project) || slices.ContainsFunc(live.ProjectAgents, func(a BrokerProjectAgent) bool { return a.ProjectID == project && a.Enabled }) {
		return detachClaim{}, staleSource
	}
	roster, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil || len(roster) != 1 || roster[0].UID != uid || roster[0].State != "serving" || roster[0].RestorePending {
		return detachClaim{}, staleSource
	}
	return detachClaim{lease: *owner.LeaseID, generation: *owner.Generation, epoch: roster[0].Epoch}, l.checkServingProcess(slug)
}
