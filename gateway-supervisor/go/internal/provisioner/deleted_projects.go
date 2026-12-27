package provisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// Keyed config patches are additive, so a deleted project's agent stays loaded
// and slows every later config change until it is detached. Its store and files
// are kept. A failed detach is repeated by the next reconcile.
func (l *LifecycleService) detachDeletedProjects(ctx context.Context) {
	due := l.shrunkRosters()
	if len(due) == 0 || l.RPC == nil || ctx.Err() != nil || !l.configLock.tryLock() {
		return
	}
	defer l.configLock.unlock()
	cfg, err := l.confirmedConfig(ctx)
	if err != nil {
		l.Log(fmt.Sprintf("[reconcile] %s: check for deleted projects failed: %v", l.GatewayID, err))
		return
	}
	for _, snap := range due {
		if err := l.detachUnlistedAgents(ctx, snap, cfg.Config); err != nil {
			l.Log(fmt.Sprintf("[reconcile] %s: detach deleted projects of %s failed: %v", l.GatewayID, snap.Slug, err))
			continue
		}
		l.mu.Lock()
		l.agentRosters[snap.Slug] = snap.AgentIDs
		l.mu.Unlock()
	}
}

// shrunkRosters returns the users this process has not checked yet and those
// who lost an agent since their last check.
func (l *LifecycleService) shrunkRosters() []*BrokerUserSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	var due []*BrokerUserSnapshot
	for slug, desired := range l.desiredUsers {
		snap := l.snapshotsBySlug[slug]
		if snap == nil || snap.UID != desired.UID || !desired.EnsureAllowed || !slices.Contains(snap.AgentIDs, identity.AgentIDPrefix+slug+identity.AgentIDSuffix) {
			continue
		}
		checked, ok := l.agentRosters[slug]
		if !ok || slices.ContainsFunc(checked, func(id string) bool { return !slices.Contains(snap.AgentIDs, id) }) {
			due = append(due, snap)
		} else {
			l.agentRosters[slug] = snap.AgentIDs
		}
	}
	return due
}

func unlistedProjectAgents(config any, snap *BrokerUserSnapshot) []string {
	var ids []string
	for _, id := range sysconfig.AgentIDsFromConfigMap(asMap(config)) {
		p := identity.ParseAgentID(id)
		if p.Kind == identity.AgentKindProject && p.Username == snap.Slug &&
			!slices.Contains(snap.AgentIDs, id) && !slices.Contains(snap.ArchivedProjectIDs, p.Project) &&
			!slices.ContainsFunc(snap.ProjectAgents, func(a BrokerProjectAgent) bool { return a.ProjectID == p.Project }) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (l *LifecycleService) detachUnlistedAgents(ctx context.Context, snap *BrokerUserSnapshot, config any) error {
	ids := unlistedProjectAgents(config, snap)
	if len(ids) == 0 {
		return nil
	}
	if !l.beginEviction(snap.Slug) {
		return errors.New("another change to this user is running")
	}
	defer l.endEviction(snap.Slug)
	if _, err := l.authorizeAgentDetach(ctx, snap.UID, snap.Slug, func(live *BrokerUserSnapshot) bool {
		return slices.Equal(unlistedProjectAgents(config, live), ids)
	}); err != nil {
		return err
	}
	defer l.ConfigCache.Invalidate()
	return detachAgentsBatched(ctx, l.RPC, ids)
}
