package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func (l *LifecycleService) beginEviction(slug string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlightSlugs == nil || l.inFlightSlugs[slug] {
		return false
	}
	l.inFlightSlugs[slug] = true
	return true
}
func (l *LifecycleService) endEviction(slug string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlightSlugs, slug)
}

func (l *LifecycleService) confirmedConfig(ctx context.Context) (ConfigGetResult, error) {
	cfg, err := l.RPC.ConfigGet(ctx)
	if err == nil && (cfg.ConfigRevisionHash == "" || cfg.ConfigRevisionHash != cfg.AppliedConfigHash || asMap(asMap(cfg.Config)["agents"]) == nil) {
		err = errUnconfirmed
	}
	return cfg, err
}

// The most agents that OpenClaw detaches in one config change.
const maxDetachBatch = 8

func detachAgentsBatched(ctx context.Context, rpc GatewayRPCClient, ids []string) error {
	for batch := range slices.Chunk(ids, maxDetachBatch) {
		if len(batch) == 1 {
			if err := rpc.AgentsDetach(ctx, batch[0]); err != nil && !IsAgentNotFoundRPCError(err) {
				return err
			}
			continue
		}
		if err := rpc.AgentsDetachMany(ctx, batch); err != nil {
			if !IsAgentNotFoundRPCError(err) {
				return err
			}
			for _, id := range batch {
				if err := rpc.AgentsDetach(ctx, id); err != nil && !IsAgentNotFoundRPCError(err) {
					return err
				}
			}
		}
	}
	return nil
}

// A departing agent can already be serving on the destination. Never
// delete its PostgreSQL store, even if its local anchor remains on disk.
func (l *LifecycleService) detachDepartingAgents(ctx context.Context, slug string) error {
	cfg, err := l.confirmedConfig(ctx)
	if err != nil {
		return err
	}
	var ids []string
	for _, id := range sysconfig.AgentIDsFromConfigMap(asMap(cfg.Config)) {
		if sysconfig.AgentIDBelongsToSlug(id, slug) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		if l.ConfigCache != nil && cfg.Hash != "" {
			l.ConfigCache.Seed(cfg.Config, cfg.Hash)
		}
		return nil
	}
	if l.ConfigCache != nil {
		defer l.ConfigCache.Invalidate()
	}
	return detachAgentsBatched(ctx, l.RPC, ids)
}

func (m *MigrationHTTPState) unmountSource(ctx context.Context, slug, migration string) (bool, error) {
	l := m.Lifecycle
	if l == nil || l.Broker == nil || l.Broker.Base == nil || m.LookupEnv == nil || m.Runtime == nil || m.RPC == nil || l.RPC == nil || !identity.IsValidUsername(slug) {
		return false, errRefuseStage
	}
	file, err := publicationFile(m.OpenClawDir, slug, "retired.json")
	if err != nil {
		return false, err
	}
	source, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, slug)
	replay := errors.Is(err, os.ErrNotExist)
	if replay {
		if HasMountedMarker(l.CustomersDir, slug) {
			m.syncFailure("unmount-source-mounted", staleSource)
			return false, staleSource
		}
		err = readReceipt(file, &source)
		if errors.Is(err, os.ErrNotExist) {
			if holdErr := m.holdsNothingFor(slug); holdErr != nil {
				m.syncFailure("unmount-source-holds", holdErr)
				return false, holdErr
			}
			return false, nil
		}
	}
	if err != nil || !source.Valid() || source.Epoch == nil || source.GatewayID != m.GatewayID || source.MigrationID != migration || source.PodUID != m.LookupEnv("POD_UID") {
		m.syncFailure("unmount-source-receipt", staleSource)
		return false, staleSource
	}
	if replay {
		return false, nil
	}
	current := func() error {
		got, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, slug)
		if err != nil || !source.Equal(got) {
			return staleSource
		}
		rows, err := l.Broker.Base.AssignmentRoster(ctx)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.UID == source.UID {
				return staleSource
			}
		}
		return nil
	}
	if err := current(); err != nil {
		m.syncFailure("unmount-source-current", err)
		return false, err
	}
	receipt, hasReceipt, err := m.getVerifiedExport(slug)
	if err != nil {
		m.syncFailure("unmount-source-receipt", err)
		return false, err
	}
	if l.Isolated {
		if !l.beginEviction(slug) {
			m.syncFailure("unmount-source-evict", errRefuseStage)
			return false, errRefuseStage
		}
		defer l.endEviction(slug)
		if err := m.unmountBuilderSource(ctx, slug, source, current); err != nil {
			m.syncFailure("unmount-source-evict", err)
			return false, err
		}
	} else if err := l.evictSlug(ctx, slug, current); err != nil {
		m.syncFailure("unmount-source-evict", err)
		return false, err
	}
	if _, err := m.voiceTransition(ctx, slug, migration, "resume"); err != nil {
		return false, err
	}
	if err := current(); err != nil {
		return false, err
	}
	retired := retirement{IdentityCustody: source}
	if hasReceipt && !l.Isolated && receipt.Custody.Equal(source) {
		retired.Agents = receipt.Exported
		for id, agent := range retired.Agents {
			path := filepath.Join(m.OpenClawDir, "agents", id)
			key, err := dirKey(m.OpenClawDir, path)
			if err != nil || key != agent.Key {
				delete(retired.Agents, id)
				continue
			}
			agent.Digest, err = treeDigest(ctx, m.OpenClawDir, path)
			if err != nil {
				delete(retired.Agents, id)
				continue
			}
			retired.Agents[id] = agent
		}
	}
	if err := current(); err != nil {
		return false, err
	}
	if err := writeReceipt(file, retired); err != nil {
		return false, err
	}
	return true, sourcetransferstage.RetireSource(m.OpenClawDir, slug, source)
}

func (m *MigrationHTTPState) holdsNothingFor(slug string) error {
	paths := []string{filepath.Join(m.Lifecycle.CustomersDir, slug)}
	for _, name := range []string{"incoming.json", "pre.json", "cancelled.json", "publishing"} {
		file, err := publicationFile(m.OpenClawDir, slug, name)
		if err != nil {
			return err
		}
		paths = append(paths, file)
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return staleSource
		}
	}
	_, hasReceipt, err := m.getVerifiedExport(slug)
	if err != nil {
		return err
	}
	if hasReceipt {
		return staleSource
	}
	return m.deleteVerifiedExport(slug)
}

func (m *MigrationHTTPState) unmountBuilderSource(ctx context.Context, slug string, source sourcetransferstage.IdentityCustody, current func() error) error {
	l := m.Lifecycle
	scope := transferScope{migration: source.MigrationID, slug: slug, mode: "final"}
	claim := transferClaim{custody: source, assignmentState: "quiescing"}
	if err := m.bindBuilderSource(ctx, scope, &claim); err != nil {
		return err
	}
	if claim.heldFor == "" {
		if err := m.setUserChannels(ctx, slug, false, nil); err != nil {
			return err
		}
		if err := l.detachDepartingAgents(ctx, slug); err != nil {
			return err
		}
	}
	if err := current(); err != nil {
		return err
	}
	next := transferClaim{custody: source, assignmentState: "quiescing"}
	if err := m.bindBuilderSource(ctx, scope, &next); err != nil || next.builderClaimedAt != claim.builderClaimedAt || next.heldFor != claim.heldFor {
		return staleSource
	}
	path := filepath.Join(l.CustomersDir, slug, MountedMarkerFile)
	if err := runtimerestore.AssertUserStorePath(l.OpenClawDir, path); err != nil {
		return err
	}
	if err := clearMigratingInPin(l.CustomersDir, slug); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.Runtime.UnmarkMounted(slug)
	return nil
}
