package provisioner

import (
	"context"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// Keyed config patches are additive. Detach only confirmed archived coaches,
// retaining their stores and anchors for a later return to Shared.
func (l *LifecycleService) detachArchivedProjects(ctx context.Context, snap *BrokerUserSnapshot) error {
	cfg, err := l.confirmedConfig(ctx)
	if err != nil {
		return err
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
	return l.authorizeAgentDetach(ctx, snap.UID, snap.Slug, func(live *BrokerUserSnapshot) bool {
		return slices.Contains(live.ArchivedProjectIDs, project) &&
			!slices.ContainsFunc(live.ProjectAgents, func(a BrokerProjectAgent) bool { return a.ProjectID == project && a.Enabled })
	})
}

func (l *LifecycleService) authorizeAgentDetach(ctx context.Context, uid, slug string, retired func(*BrokerUserSnapshot) bool) (detachClaim, error) {
	var claim detachClaim
	if l.Isolated {
		owner, err := l.isolatedServingClaim(uid, slug)
		if err != nil {
			return detachClaim{}, err
		}
		if err := l.confirmServingClaim(ctx, owner); err != nil {
			return detachClaim{}, err
		}
		claim.lease, claim.generation = *owner.LeaseID, *owner.Generation
	}
	live, err := l.Broker.UserSnapshot(ctx, uid)
	if err != nil || validateMount(live, uid, slug, l.GatewayID) != nil || live.Status != "complete" || live.RuntimeMutationFenced == nil || live.RuntimeReset != nil || !retired(live) {
		return detachClaim{}, staleSource
	}
	roster, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil || l.Isolated && len(roster) != 1 {
		return detachClaim{}, staleSource
	}
	row := slices.IndexFunc(roster, func(r fleetbroker.AssignmentRosterEntry) bool { return r.UID == uid })
	if row < 0 || roster[row].State != "serving" || roster[row].RestorePending {
		return detachClaim{}, staleSource
	}
	claim.epoch = roster[row].Epoch
	if l.Isolated {
		return claim, l.checkServingProcess(slug)
	}
	return claim, nil
}
