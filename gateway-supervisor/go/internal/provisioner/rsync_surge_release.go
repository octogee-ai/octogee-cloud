package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

// A fresh pod has already restored anchors before the provisioner starts.
// Accept only that exact bootstrap tree. Rollback keeps its original inode,
// and no journal, session, or other user data may be replaced as a placeholder.
func (m *MigrationHTTPState) bootstrapAgent(ctx context.Context, claim transferClaim, rel string) error {
	if !claim.sameGateway || m.finalCandidate == nil {
		return errRefuseStage
	}
	id := filepath.Base(rel)
	dir := filepath.Join(m.OpenClawDir, rel)
	file := runtimerestore.AgentStorePath(m.OpenClawDir, id)
	if err := runtimerestore.AssertUserStorePath(m.OpenClawDir, file); err != nil {
		return err
	}
	if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (path == dir || path == filepath.Dir(file)) {
			return nil
		}
		if path == file && entry.Type().IsRegular() {
			return nil
		}
		return errRefuseStage
	}); err != nil {
		return err
	}
	ops := m.finalCandidate.ops
	if ops == nil {
		ops = runtimerestore.NodeAnchorOps{LookupEnv: m.LookupEnv}
	}
	got, err := ops.ReadPostgresAgentAnchor(ctx, file)
	if err != nil || got == nil || !slices.Contains(claim.roster.Anchors, fleetbroker.AgentAnchor{AgentID: id, StoreID: got.StoreID, Schema: got.Schema}) {
		return errRefuseStage
	}
	return nil
}

func (d *configuredSurge) verifyPublished(ctx context.Context, tx *publication) error {
	if tx == nil || tx.Phase != "surge" || tx.Manifest != d.digest() || !d.m.Lifecycle.hasCanonicalWorkspace(ctx, d.scope.slug) {
		return errRefuseStage
	}
	for _, move := range tx.Moves {
		key, err := dirKey(tx.root, filepath.Join(tx.root, move.Relative))
		if err != nil || key != move.After {
			return errRefuseStage
		}
	}
	if err := d.verifyConfig(); err != nil {
		return err
	}
	return d.verifyStores(ctx, d.m.OpenClawDir)
}

// Before completion starts fleet may abandon a held target and resume its
// source. Once the child has been permitted, only a forward retry is safe.
func (m *MigrationHTTPState) undoConfiguredSurge(ctx context.Context, req surgeopenclaw.MigrationRequest) error {
	file, err := publicationFile(m.OpenClawDir, req.Slug, "publishing")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(file); os.IsNotExist(err) {
		return nil
	}
	scope := transferScope{req.MigrationID, req.Slug, "final"}
	d, err := m.surgeAuthority(ctx, scope, false, true)
	if err != nil {
		return err
	}
	tx, err := m.pendingPublication(ctx, scope, d.claim, d.current)
	if err != nil || tx == nil || (tx.Phase != "files" && (tx.Phase != "surge" || tx.Manifest != d.digest())) {
		return errRefuseStage
	}
	if err := tx.mark("files"); err != nil {
		return err
	}
	return tx.rollback(ctx)
}

// A pod recreated on its own retained home has no rsync source. Bind
// the local claim to the live allocation, including its lease and generation.
func (d *configuredSurge) retainedOwner(ctx context.Context, a transferCustody, owner *identity.UserClaimRecord) error {
	m, slug, u := d.m, d.scope.slug, a.snapshot
	if owner.Generation == nil || owner.LeaseID == nil || *owner.Generation <= 0 || *owner.LeaseID == "" || !a.sole {
		return staleSource
	}
	if validateMount(u, a.uid, slug, m.GatewayID) != nil || u.RuntimeMutationFenced == nil || u.RuntimeReset != nil || len(ListMigratingInSlugs(m.Lifecycle.CustomersDir, time.Now().UnixMilli())) != 0 {
		return staleSource
	}
	slot, err := publicationFile(m.OpenClawDir, slug, "publishing")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(slot); !os.IsNotExist(err) {
		return errRefuseStage
	}
	id, err := m.Lifecycle.Broker.Base.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{NativeBoot: true})
	if err != nil || id == nil || id.State != "claimed" || id.BootMode != "normal" || id.OwnerUID != a.uid || id.BuilderSlug != slug {
		return staleSource
	}
	if id.Generation == nil || id.LeaseID == nil || *owner.Generation != *id.Generation || *owner.LeaseID != *id.LeaseID {
		return staleSource
	}
	d.generation, d.lease = *id.Generation, *id.LeaseID
	d.retained = u
	return nil
}

func (d *configuredSurge) verifyRelease(ctx context.Context, tx *publication) error {
	if d.retained == nil {
		return d.verifyPublished(ctx, tx)
	}
	if !d.m.Lifecycle.hasCanonicalWorkspace(ctx, d.scope.slug) {
		return errRefuseStage
	}
	if err := d.verifyConfig(); err != nil {
		return err
	}
	return d.verifyStores(ctx, d.m.OpenClawDir)
}

func (m *MigrationHTTPState) completeConfiguredSurge(ctx context.Context, migration, pod string) (result error) {
	scope := transferScope{migration, m.Lifecycle.BuilderSlug, "release"}
	d, err := m.surgeAuthority(ctx, scope, false, false)
	if err != nil || pod != d.proof.Pod {
		return errRefuseStage
	}
	users := filepath.Join(m.OpenClawDir, "customers")
	if d.state.Role == "normal" {
		// A lost reply after release must not restart the child.
		ok, err := m.ReadinessGate.Released()
		if err != nil || !ok || d.state.Mode != "permitted" || d.state.Phase != "running" || !HasMountedMarker(users, scope.slug) {
			return errRefuseStage
		}
		m.Runtime.MarkMounted(scope.slug)
		return nil
	}
	var tx *publication
	if d.retained == nil {
		if d.claim.assignmentState != "quiescing" {
			return errRefuseStage
		}
		scope.mode = "final"
		tx, err = m.pendingPublication(ctx, scope, d.claim, d.current)
		if err != nil {
			return err
		}
	}
	if err := d.verifyRelease(ctx, tx); err != nil {
		return err
	}
	req := d.request()
	defer func() {
		if result == nil {
			return
		}
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		state, err := m.freshCommand(recovery, req, "status")
		if err == nil && state.Role == "target" && state.Phase != "held" {
			state, err = m.freshCommand(recovery, req, "rehold")
			if err == nil && state.Phase == "cancelling" {
				state, err = m.freshCommand(recovery, req, "finalize-cancellation")
				// A terminal hold is visible to fleet only after the writer has
				// stopped. Preserve its files for a forward recovery decision.
				if err == nil && state.Role == "normal" && state.Mode == "held" && state.Phase == "held" {
					ClearMountedMarker(users, scope.slug)
					m.Runtime.UnmarkMounted(scope.slug)
					err = clearMigratingInPin(users, scope.slug)
				}
			}
		}
		result = errors.Join(result, err)
	}()
	if d.state.Mode == "held" {
		if _, err := m.freshCommand(ctx, req, "claim"); err != nil {
			return err
		}
		if d.retained != nil {
			if err := m.Lifecycle.attachConfiguredUserCheckouts(ctx, d.retained); err != nil {
				return err
			}
			if err := WriteMountedMarker(users, scope.slug); err != nil {
				return err
			}
		}
		if err := d.current(ctx); err != nil {
			return err
		}
		if _, err := m.freshCommand(ctx, req, "permit"); err != nil {
			return err
		}
	}
	cfg, err := m.readyFresh(ctx, req)
	if err != nil || cfg.ConfigRevisionHash == "" || cfg.AppliedConfigHash != cfg.ConfigRevisionHash || d.configMatches(asMap(cfg.Config)) != nil {
		return errUnconfirmed
	}
	if err := d.verifyRelease(ctx, tx); err != nil {
		return err
	}
	if d.retained != nil {
		if !HasMountedMarker(users, scope.slug) {
			return errRefuseStage
		}
		// Project changes while parked need a full attach after startup.
		m.Lifecycle.replaceApplied(scope.slug, "")
	} else if err := WriteMountedMarker(users, scope.slug); err != nil {
		return err
	}
	if err := d.current(ctx); err != nil {
		return err
	}
	if tx != nil {
		if err := clearMigratingInPin(users, scope.slug); err != nil {
			return err
		}
	}
	state, err := m.freshCommand(ctx, req, "release-target")
	if err != nil || state.Role != "normal" || state.Mode != "permitted" || state.Phase != "running" {
		return errUnconfirmed
	}
	m.Runtime.MarkMounted(scope.slug)
	if tx == nil {
		return nil
	}
	return os.RemoveAll(tx.dir)
}
