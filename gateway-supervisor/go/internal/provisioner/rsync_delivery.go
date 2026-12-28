package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var errUnconfirmed = errors.New("migration runtime publication requires verification")

type sharedDelivery struct {
	version int
	builder *builderAdmission
	m       *MigrationHTTPState
	scope   transferScope
	claim   transferClaim
	a       *sourcetransferstage.SharedActivation
	ops     runtimerestore.AnchorOps
	tx      *publication
	specs   []GatewayRetainedAgentSpec
}

func (m *MigrationHTTPState) openSharedDelivery(ctx context.Context, scope transferScope, ops runtimerestore.AnchorOps) (*sharedDelivery, error) {
	if scope.mode != "final" || m.RPC == nil || m.Runtime == nil || m.Lifecycle == nil || !m.Lifecycle.Isolated && m.ReadImportPermit == nil || m.LookupEnv == nil {
		return nil, errRefuseStage
	}
	return m.readDelivery(ctx, scope, false, ops)
}

func (m *MigrationHTTPState) readDelivery(ctx context.Context, scope transferScope, source bool, ops runtimerestore.AnchorOps) (*sharedDelivery, error) {
	if source {
		scope.mode = "pre"
	} // Resume reads the current assignment after the migration fence is released.
	claim, err := m.transferClaim(ctx, scope, source)
	if err != nil {
		return nil, err
	}
	if !source && !m.Lifecycle.Isolated && !m.targetTransferAllowed(ctx, scope, claim) || len(claim.roster.Anchors) == 0 || len(claim.roster.Anchors) > 32 {
		return nil, errRefuseStage
	}
	handoff, plan := m.handoff(scope, claim, m.OpenClawDir)
	if ops == nil {
		ops = handoff.Ops
	}
	a, err := sourcetransferstage.RecoverSharedActivation(ctx, plan)
	if err != nil {
		return nil, err
	}
	dirs, err := a.Roster(ctx)
	if err != nil {
		return nil, err
	}
	active, err := claim.activeRoster(dirs)
	if err != nil {
		return nil, errRefuseStage
	}
	version, err := m.imageSchema()
	if err != nil || version < 1 {
		return nil, errRefuseStage
	}
	d := &sharedDelivery{version: version, m: m, scope: scope, claim: claim, a: a, ops: ops}
	for _, anchor := range active {
		id := anchor.AgentID
		d.specs = append(d.specs, GatewayRetainedAgentSpec{AgentID: id, Name: id, Workspace: dirs[id], StoreID: anchor.StoreID, Schema: anchor.Schema})
	}
	if source && !m.Lifecycle.Isolated {
		if claim.roster.Assignment == nil {
			return nil, errRefuseStage
		}
		return d, nil
	}
	if m.Lifecycle.Isolated {
		if source {
			if claim.heldFor != "" {
				return nil, errRefuseStage
			}
			d.builder = &builderAdmission{resumeSource: true}
		} else {
			d.builder, err = m.builderAdmission(ctx, scope, claim)
			if err != nil {
				return nil, err
			}
		}
		snap, err := m.Lifecycle.Broker.UserSnapshot(ctx, claim.custody.UID)
		if err != nil || snap == nil || snap.UID != claim.custody.UID || snap.Slug != scope.slug || snap.CustomerMMUserID == nil || !mattermostIDRe.MatchString(*snap.CustomerMMUserID) {
			return nil, errRefuseStage
		}
		d.builder.owner = *snap.CustomerMMUserID
		d.builder.projectSnapshot = snap
		if source {
			return d, nil
		}
	}
	receipt, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, scope.slug)
	migration := claim.roster.Migration
	if err != nil || migration == nil || receipt.PodUID == claim.custody.PodUID || receipt.UID != claim.custody.UID || receipt.GatewayID != migration.SourceGatewayID || receipt.MigrationID != scope.migration || *receipt.Epoch != migration.SourceEpoch {
		return nil, errRefuseStage
	}
	d.tx, err = m.pendingPublication(ctx, scope, claim, d.current)
	if d.tx != nil && d.tx.Phase != "files" && d.tx.Manifest != a.Digest() {
		return nil, errRefuseStage
	}
	if err != nil {
		return nil, err
	}
	return d, nil
}

func (d *sharedDelivery) current(ctx context.Context) error {
	if d.claim.custody.Epoch != nil {
		return d.a.Current(ctx)
	}
	if d.tx != nil && d.tx.Phase != "files" {
		for _, move := range d.tx.Moves {
			key, err := dirKey(d.m.OpenClawDir, filepath.Join(d.m.OpenClawDir, move.Relative))
			if err != nil || move.After != key {
				return errRefuseStage
			}
		}
	}
	if d.builder != nil {
		b, err := d.m.builderAdmission(ctx, d.scope, d.claim)
		if err != nil || !identity.SameUserOwner(&b.claim, &d.builder.claim) || b.claim.ClaimedAt != d.builder.claim.ClaimedAt || b.held != d.builder.held {
			return errRefuseStage
		}
		return d.a.Current(ctx)
	}
	permit, err := d.m.ReadImportPermit(ctx, d.scope.slug)
	if err != nil || permit != "permitted" {
		return errRefuseStage
	}
	return d.a.Current(ctx)
}

func (d *sharedDelivery) verifyAnchors(ctx context.Context, root string, report bool) error {
	if err := d.current(ctx); err != nil {
		return err
	}
	anchors, ids, err := verifyTransferRoster(ctx, root, d.claim.roster.Anchors, d.ops, d.version)
	if err != nil {
		return err
	}
	if err := d.current(ctx); err != nil {
		return err
	}
	if !report || d.builder != nil {
		return nil
	}
	as := d.claim.roster.Assignment
	if as == nil {
		return errRefuseStage
	}
	ids = slices.DeleteFunc(ids, d.claim.unmounted)
	anchors = slices.DeleteFunc(anchors, func(a fleetbroker.AgentAnchor) bool { return d.claim.unmounted(a.AgentID) })
	if err := d.m.Lifecycle.Broker.Base.ReportAgentAnchors(ctx, fleetbroker.ReportAgentAnchorsInput{
		UID: d.claim.custody.UID, Slug: d.scope.slug, Migration: d.claim.roster.Migration, AssignmentState: as.State, AssignmentEpoch: &as.Epoch, Anchors: anchors, ConfiguredAgentIDs: ids,
	}); err != nil {
		return err
	}
	return d.current(ctx)
}

func (d *sharedDelivery) roster(cfg ConfigGetResult) ([]string, error) {
	if cfg.ConfigRevisionHash == "" || cfg.AppliedConfigHash != cfg.ConfigRevisionHash || asMap(asMap(cfg.Config)["agents"]) == nil {
		return nil, errUnconfirmed
	}
	have := map[string]bool{}
	var found []string
	for _, entry := range fullAgentListFromCurrent(cfg.Config) {
		id, _ := entry["id"].(string)
		if !sysconfig.AgentIDBelongsToConfigOwner(id, d.scope.slug) {
			continue
		}
		i := slices.IndexFunc(d.specs, func(s GatewayRetainedAgentSpec) bool { return s.AgentID == id })
		if i < 0 || have[id] || entry["workspace"] != d.specs[i].Workspace {
			return nil, errRefuseStage
		}
		if dir, ok := entry["agentDir"]; ok && dir != filepath.Join(d.m.OpenClawDir, "agents", id, "agent") {
			return nil, errRefuseStage
		}
		have[id] = true
		found = append(found, id)
	}
	return found, nil
}

func (d *sharedDelivery) live(ctx context.Context) ([]string, error) {
	if err := d.current(ctx); err != nil {
		return nil, err
	}
	cfg, err := d.m.RPC.ConfigGet(ctx)
	if err != nil {
		return nil, err
	}
	return d.roster(cfg)
}

func (d *sharedDelivery) rollback(ctx context.Context) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	tx := d.tx
	if tx == nil {
		return errRefuseStage
	}
	if tx.Phase == "restoring" {
		ids, err := d.live(recovery)
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			if err := d.verifyAnchors(recovery, d.m.OpenClawDir, false); err != nil {
				return err
			}
			for chunk := range slices.Chunk(ids, 5) {
				if err := d.current(recovery); err != nil {
					return err
				}
				if len(chunk) == 1 {
					err = d.m.RPC.AgentsDetach(recovery, chunk[0])
				} else {
					err = d.m.RPC.AgentsDetachMany(recovery, chunk)
				}
				if err != nil {
					return err
				}
			}
		}
		ids, err = d.live(recovery)
		if err != nil || len(ids) != 0 {
			return errUnconfirmed
		}
		if err := tx.mark("files"); err != nil {
			return err
		}
	}
	return tx.rollback(recovery)
}

func (d *sharedDelivery) install(ctx context.Context, landing string, expedited bool) (result error) {
	m := d.m
	phase := "admission"
	defer func() { m.syncFailure(phase, result) }()
	if d.builder != nil && d.builder.preserve && d.builder.held || !m.untouchedTarget(ctx, d.scope.slug) {
		return errRefuseStage
	}
	var live []string
	var err error
	if d.builder == nil || !d.builder.held {
		live, err = d.live(ctx)
		if err != nil || len(live) > 0 {
			return errRefuseStage
		}
		if d.builder != nil {
			cfg, e := m.RPC.ConfigGet(ctx)
			if e != nil || !d.builder.dormant(cfg.Config, false) {
				return errRefuseStage
			}
		}
	}
	if err := d.verifyAnchors(ctx, landing, false); err != nil {
		return err
	}
	phase = "" // newPublication reports its own validation stage.
	tx, err := m.newPublication(ctx, d.scope, d.claim, landing, d.current)
	if err != nil {
		return err
	}
	d.tx = tx
	tx.Manifest = d.a.Digest()
	tx.Expedited = expedited
	phase = "publish-install"
	if err := tx.install(ctx); err != nil {
		return errors.Join(err, d.rollback(ctx))
	}
	phase = "restore"
	for _, spec := range d.specs {
		if err := runtimerestore.AssertUserStorePath(m.OpenClawDir, spec.Workspace); err != nil {
			return errors.Join(err, d.rollback(ctx))
		}
		if err := os.MkdirAll(spec.Workspace, 0700); err != nil {
			return errors.Join(err, d.rollback(ctx))
		}
	}
	if d.builder != nil {
		if d.builder.attempt == "" {
			return errors.Join(errRefuseStage, d.rollback(ctx))
		}
		tx.Attempt = d.builder.attempt
		tx.Preserve = d.builder.preserve
		if d.builder.held {
			if err := tx.mark("attaching"); err != nil {
				return err
			}
			return d.releaseHeld(ctx)
		}
	}
	if err := tx.mark("restoring"); err != nil {
		return errors.Join(err, d.rollback(ctx))
	}
	if err := d.current(ctx); err != nil {
		return err
	}
	if cache := m.Lifecycle.ConfigCache; cache != nil {
		defer cache.Invalidate()
	}
	restored, err := m.RPC.AgentsRestoreMany(ctx, d.specs)
	if err != nil {
		// A lost RPC response can race a still-running admission. Keep the
		// original files and intent until the runtime has settled.
		return errors.Join(err, errUnconfirmed)
	}
	if len(restored) != len(d.specs) {
		return errUnconfirmed
	}
	live, err = d.live(ctx)
	if err != nil || len(live) != len(d.specs) {
		return errUnconfirmed
	}
	if err := d.verifyAnchors(ctx, m.OpenClawDir, true); err != nil {
		return errors.Join(err, d.rollback(ctx))
	}
	if err := d.a.Restore(ctx); err != nil {
		return errors.Join(err, d.rollback(ctx))
	}
	return tx.mark("patching")
}

func (d *sharedDelivery) prepareProfiles(ctx context.Context) error {
	// The transfer carries agent stores, not the source gateway's auth
	// profiles. Ask the runtime to ensure its own references for exactly the
	// restored agents before applying subscriptions or enabling any routes.
	// The plugin rechecks roster ownership and refuses conflicting profiles.
	ids := make([]string, len(d.specs))
	for i, spec := range d.specs {
		ids[i] = spec.AgentID
	}
	if err := d.m.RPC.BrokerProfilesMaterialize(ctx, ids); err != nil {
		return err
	}
	if sync := d.m.Lifecycle.SyncProfiles; sync != nil {
		return sync(ctx, d.scope.slug, "")
	}
	return nil
}

// A patch is the runtime commit boundary. Retry verification after an
// uncertain response, never unmount an already admitted tenant.
func (d *sharedDelivery) apply(ctx context.Context) (result error) {
	m := d.m
	phase := "restore"
	defer func() { m.syncFailure(phase, result) }()
	if err := d.current(ctx); err != nil {
		return err
	}
	if d.tx != nil && !slices.Contains([]string{"patching", "applied", "mounted"}, d.tx.Phase) {
		return errRefuseStage
	}
	if err := d.verifyAnchors(ctx, m.OpenClawDir, false); err != nil {
		return err
	}
	projection, err := d.a.Materialize(ctx, m.OpenClawDir, m.GatewayID)
	if err != nil {
		return err
	}
	d.restoreSharedOwnerLists(projection)
	phase = "projects"
	if err := d.prepareProjectWorkspaces(ctx, projection); err != nil {
		return err
	}
	phase = "profiles"
	if err := d.prepareProfiles(ctx); err != nil {
		return err
	}
	phase = "apply"
	if d.tx == nil || d.tx.Phase == "patching" {
		_, err := ApplyConfigPatch(ctx, ApplyConfigPatchArgs{
			LogPrefix: fmt.Sprintf("[import:%s]", d.scope.slug),
			BuildPatch: func(raw any) (any, error) {
				if err := d.current(ctx); err != nil {
					return nil, err
				}
				change, err := activationPatch(raw, projection, m.LookupEnv("MM_URL"), d.builder, m.LookupEnv)
				if err != nil {
					return nil, err
				}
				if d.builder == nil && d.tx != nil {
					if err := d.captureRouting(ctx, change.Routing); err != nil {
						return nil, err
					}
				}
				return change.Patch, nil
			}, BuildReplacePaths: func(raw any) []string {
				if d.builder != nil {
					return UserConfigAgentRosterReplacePaths(raw, d.scope.slug, []string{SafeDefaultAgentID})
				}
				return UserConfigAgentRosterReplacePaths(raw, d.scope.slug, nil)
			},
		}, ApplyConfigPatchOptions{RPC: m.RPC, Cache: m.Lifecycle.ConfigCache, Log: m.Log, TotalDeadline: ConfigPatchDeadline})
		if err != nil {
			return err
		}
		if d.tx != nil {
			if err := d.tx.mark("applied"); err != nil {
				return err
			}
		}
	}
	if err := d.current(ctx); err != nil {
		return err
	}
	phase = "" // verifyProjection reports a bounded failure stage.
	if err := d.verifyProjection(ctx, projection); err != nil {
		return err
	}
	phase = "verify-authority"
	if d.builder != nil && !d.builder.resumeSource {
		return d.current(ctx)
	}
	phase = "verify"
	if d.tx == nil {
		if err := m.setUserChannels(ctx, d.scope.slug, true, nil); err != nil {
			return err
		}
	}
	status, err := m.RPC.ChannelsStatus(ctx)
	if err != nil {
		return err
	}
	if d.tx != nil && len(d.tx.Routing) > 0 {
		status, err = d.confirmRouting(ctx, status, projection)
		if err != nil {
			return err
		}
	}
	for account := range projection.Accounts {
		if !mattermostAccountHealthy(status, account) {
			return errUnconfirmed
		}
	}
	return d.current(ctx)
}

// Config writes can restart the gateway. Match waitForAppliedConfigRevision:
// tolerate a transient refused socket, never a superseding revision.
func appliedImportConfig(ctx context.Context, rpc GatewayRPCClient) (ConfigGetResult, error) {
	return waitAppliedConfig(ctx, rpc, false)
}

func waitAppliedConfig(ctx context.Context, rpc GatewayRPCClient, followLatest bool) (ConfigGetResult, error) {
	ctx, cancel := context.WithTimeout(ctx, ConfigPatchDeadline)
	defer cancel()
	var revision string
	for ctx.Err() == nil {
		cfg, err := rpc.ConfigGet(ctx)
		if err == nil {
			if cfg.ConfigRevisionHash == "" || (!followLatest && revision != "" && cfg.ConfigRevisionHash != revision) {
				return ConfigGetResult{}, errUnconfirmed
			}
			revision = cfg.ConfigRevisionHash
			if cfg.AppliedConfigHash == revision && ctx.Err() == nil {
				return cfg, nil
			}
		} else {
			var wire *OpenclawWireError
			if !errors.As(err, &wire) || wire.Code != "connect-failed" && wire.Code != "timeout" {
				return ConfigGetResult{}, err
			}
		}
		if sleepCtx(ctx, 250*time.Millisecond) != nil {
			break
		}
	}
	return ConfigGetResult{}, errors.Join(errUnconfirmed, ctx.Err())
}

const importSecretAttempts = 3

func otherUsersAgent(agentID, slug string) bool {
	if slug == "" {
		return false
	}
	agent := identity.ParseAgentID(agentID)
	return agent.Kind != identity.AgentKindUnknown && agent.Username != slug
}

func otherUsersDegradedSecret(owner DegradedSecretOwner, slug string) bool {
	switch owner.OwnerKind {
	case "account":
		var id []string
		if json.Unmarshal([]byte(owner.OwnerID), &id) != nil || len(id) != 2 {
			return false
		}
		return otherUsersAgent(filepath.Base(filepath.Dir(filepath.Dir(id[0]))), slug)
	case "capability":
		var agentID, pathSuffix string
		if rest, ok := strings.CutPrefix(owner.OwnerID, "memory-provider:"); ok {
			agentID, pathSuffix = rest, ".memory.search."
		} else if rest, ok := strings.CutPrefix(owner.OwnerID, "agent-sandbox:"); ok {
			agentID, pathSuffix = rest, ".sandbox.ssh."
		} else {
			return false
		}
		if !otherUsersAgent(agentID, slug) || len(owner.Paths) == 0 {
			return false
		}
		prefix := "agents.entries." + agentID + pathSuffix
		return !slices.ContainsFunc(owner.Paths, func(path string) bool {
			return len(path) <= len(prefix) || !strings.HasPrefix(path, prefix)
		})
	default:
		return false
	}
}

// confirmSecrets reloads the gateway's secrets and proves the moved user's own
// are usable. One failed key request must not reject a finished import, so a
// Shared gateway asks again before giving up.
func (d *sharedDelivery) confirmSecrets(ctx context.Context) error {
	for attempt := 1; ; attempt++ {
		reload, err := d.m.RPC.SecretsReload(ctx)
		if err != nil || !reload.OK {
			return errUnconfirmed
		}
		if reload.WarningCount == 0 {
			return nil
		}
		if d.builder != nil {
			return errUnconfirmed
		}
		owners, err := d.m.RPC.DegradedSecretsStatus(ctx)
		if err != nil {
			return errUnconfirmed
		}
		if !slices.ContainsFunc(owners, func(owner DegradedSecretOwner) bool {
			return !otherUsersDegradedSecret(owner, d.scope.slug)
		}) {
			return nil
		}
		if attempt == importSecretAttempts || sleepCtx(ctx, time.Duration(attempt)*time.Second) != nil {
			return errUnconfirmed
		}
	}
}

func (d *sharedDelivery) verifyProjection(ctx context.Context, projection *sourcetransferstage.SharedProjection) (result error) {
	m := d.m
	phase := "verify-revision"
	defer func() { m.syncFailure(phase, result) }()
	var cfg ConfigGetResult
	var err error
	dormant := d.builder != nil && !d.builder.resumeSource
	if dormant {
		// Like settleDeferredImportVerification, verify the applied patch
		// while accounts are disabled. Inactive secret references generate
		// warnings by design. Channel activation belongs to resumeAssigned.
		cfg, err = appliedImportConfig(ctx, m.RPC)
	} else {
		phase = "verify-reload"
		if err := d.confirmSecrets(ctx); err != nil {
			return err
		}
		phase = "verify-revision"
		cfg, err = m.RPC.ConfigGet(ctx)
	}
	if err != nil {
		return err
	}
	phase = "verify-roster"
	ids, err := d.roster(cfg)
	if err != nil || len(ids) != len(d.specs) {
		return errUnconfirmed
	}
	phase = "verify-bindings"
	bindings, _ := asMap(cfg.Config)["bindings"].([]any)
	if len(accountRoutingChanges(bindings, projection.Bindings)) > 0 {
		return errUnconfirmed
	}
	if dormant {
		phase = "verify-accounts"
		accounts := mattermostAccounts(cfg.Config)
		for id := range projection.Accounts {
			if asMap(accounts[id])["enabled"] != false {
				return errUnconfirmed
			}
		}
		phase = "verify-dormant"
		if !d.builder.dormant(cfg.Config, true) {
			return errUnconfirmed
		}
	}
	return nil
}

func (d *sharedDelivery) finish(ctx context.Context, expedited bool) error {
	m := d.m
	slug := d.scope.slug
	if err := d.current(ctx); err != nil {
		return err
	}
	if d.tx.Phase != "applied" && d.tx.Phase != "mounted" {
		return errRefuseStage
	}
	fp := d.a.Fingerprint(expedited)
	if fp == "" {
		return errRefuseStage
	}
	users := filepath.Join(m.OpenClawDir, "customers")
	if d.builder != nil {
		state, err := m.ProcessGate.Read()
		if err != nil || state == nil {
			return errRefuseStage
		}
		if state.Role == "target" {
			g, err := m.freshCommand(ctx, d.builder.req, "release-target")
			if err != nil || g.Role != "normal" || g.Mode != "permitted" || g.Phase != "running" {
				return errUnconfirmed
			}
		}
		if err := d.current(ctx); err != nil {
			return err
		}
	}
	if err := d.tx.checkPreviousAgents(ctx); err != nil {
		return err
	}
	if err := WriteMountedMarker(users, slug); err != nil {
		return err
	}
	if err := d.tx.mark("mounted"); err != nil {
		return err
	}
	if d.builder != nil {
		p := transferRequest{transferScope: d.scope, attemptID: d.builder.attempt}
		if _, err := d.m.recordBuilderHandoff(ctx, p, d.claim); err != nil {
			return err
		}
	}
	if d.builder == nil {
		fp = AccountVerifyAppliedFingerprint(fp)
	}
	m.Lifecycle.recordApplied(slug, fp)
	m.Runtime.MarkMounted(slug)
	// Keep the migrating-in pin on Shared targets across VerifyTarget until
	// commitSharedCutover adds the user to assignedUsers and post-cutover
	// reconcile clears it (settleImportedAccountVerification /
	// MountOrConvergeUser / cleanupStaleMigratingInPins). Isolated Builder
	// targets are never evicted by ReconcileOnce (IsConfiguredUser guard).
	if d.builder != nil {
		if err := clearMigratingInPin(users, slug); err != nil {
			return err
		}
	}
	for _, file := range []string{"pre.json", "incoming.json"} {
		if err := os.Remove(filepath.Join(filepath.Dir(d.tx.dir), file)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if d.builder == nil {
		if err := d.recordFinishedImport(); err != nil {
			return err
		}
	}
	if err := d.tx.finishFiles(ctx); err != nil {
		return err
	}
	return d.a.Complete(ctx)
}

func (d *sharedDelivery) heldTargetTransition(expedited bool) bool {
	return d.builder != nil && d.tx != nil && !d.builder.held &&
		!d.tx.Preserve && !d.tx.Expedited && d.builder.preserve && expedited &&
		d.tx.Attempt != d.builder.attempt &&
		(d.tx.Phase == "patching" || d.tx.Phase == "applied" || d.tx.Phase == "mounted")
}

// Rebind an admitted retry attempt to an existing applied or mounted Builder
// publication (or a released held target transitioning to preserve/expedited)
// only after re-verifying custody, roster, manifest digest, and source receipt.
func (d *sharedDelivery) rebindCommittedAttempt(ctx context.Context, expedited bool) error {
	if d.builder == nil || d.builder.attempt == "" || d.m == nil || d.scope.migration == "" || d.tx == nil || d.a == nil {
		return errRefuseStage
	}
	if d.m.attemptIDFor(d.scope) != d.builder.attempt {
		return errRefuseStage
	}
	c := d.tx.Custody
	if d.tx.Slug != d.scope.slug || !c.Valid() || c.Epoch != nil || c.MigrationID != d.scope.migration ||
		c.GatewayID != d.m.GatewayID || d.m.LookupEnv == nil || c.PodUID != d.m.LookupEnv("POD_UID") ||
		!c.Equal(d.claim.custody) || d.tx.Authority == [32]byte{} || d.tx.Authority != rosterDigest(d.claim) ||
		d.tx.Manifest == [32]byte{} || d.tx.Manifest != d.a.Digest() {
		return errRefuseStage
	}
	receipt, err := sourcetransferstage.SourceReceipt(d.m.OpenClawDir, d.scope.slug)
	migration := d.claim.roster.Migration
	if err != nil || migration == nil || receipt.PodUID == c.PodUID || receipt.UID != c.UID ||
		receipt.GatewayID != migration.SourceGatewayID || receipt.MigrationID != d.scope.migration ||
		receipt.Epoch == nil || *receipt.Epoch != migration.SourceEpoch {
		return errRefuseStage
	}
	if err := d.current(ctx); err != nil {
		return err
	}
	next := d.tx.stageReceipt
	next.Attempt = d.builder.attempt
	next.Preserve = d.builder.preserve
	next.Expedited = expedited
	if err := writeReceipt(filepath.Join(d.tx.dir, "intent.json"), next); err != nil {
		return err
	}
	d.tx.stageReceipt = next
	return nil
}

func (d *sharedDelivery) publish(ctx context.Context, landing string, expedited bool) error {
	life := d.m.Lifecycle
	slug, uid := d.scope.slug, d.claim.custody.UID
	life.mu.Lock()
	if life.inFlightSlugs[slug] || life.inFlightUIDs[uid] || life.inFlightSlugs == nil || life.inFlightUIDs == nil || life.appliedFP == nil {
		life.mu.Unlock()
		return errRefuseStage
	}
	life.inFlightSlugs[slug], life.inFlightUIDs[uid] = true, true
	life.mu.Unlock()
	defer func() {
		life.mu.Lock()
		defer life.mu.Unlock()
		delete(life.inFlightSlugs, slug)
		delete(life.inFlightUIDs, uid)
	}()
	if d.tx == nil {
		if err := d.install(ctx, landing, expedited); err != nil {
			return err
		}
	} else if d.tx.Phase == "files" {
		return errors.Join(errRefuseStage, d.rollback(ctx))
	} else if d.builder == nil && d.tx.Expedited != expedited {
		return errRefuseStage
	} else if d.builder != nil && (d.builder.attempt == "" ||
		(d.tx.Expedited != expedited || d.tx.Preserve != d.builder.preserve) && !d.heldTargetTransition(expedited) ||
		d.tx.Attempt != d.builder.attempt && !slices.Contains([]string{"patching", "applied", "mounted"}, d.tx.Phase)) {
		return errRefuseStage
	} else if d.builder != nil && d.tx.Phase == "patching" && d.tx.Attempt != d.builder.attempt {
		// Pre-commit failures during patching leave files installed without a
		// config patch, mount marker, or Builder ACK; rebind to the signed retry.
		if d.heldTargetTransition(expedited) {
			if err := d.rebindCommittedAttempt(ctx, expedited); err != nil {
				return err
			}
		} else {
			d.tx.Attempt = d.builder.attempt
			if err := d.tx.mark("patching"); err != nil {
				return err
			}
		}
	} else if d.builder != nil && (d.tx.Phase == "applied" || d.tx.Phase == "mounted") && d.tx.Attempt != d.builder.attempt {
		if err := d.rebindCommittedAttempt(ctx, expedited); err != nil {
			return err
		}
	} else if d.tx.Phase == "attaching" {
		if d.builder == nil {
			return errRefuseStage
		}
		if err := d.releaseHeld(ctx); err != nil {
			return err
		}
	} else if d.tx.Phase == "restoring" {
		live, err := d.live(ctx)
		if err != nil || len(live) != len(d.specs) {
			return errUnconfirmed
		}
		if err := d.verifyAnchors(ctx, d.m.OpenClawDir, true); err != nil {
			return err
		}
		if err := d.a.Restore(ctx); err != nil {
			return err
		}
		if err := d.tx.mark("patching"); err != nil {
			return err
		}
	}
	if err := d.apply(ctx); err != nil {
		return errors.Join(errUnconfirmed, err)
	}
	err := d.finish(ctx, expedited)
	d.m.syncFailure("ack", err)
	return err
}

// A shared source never borrows the target's identity capture. Only
// restore agents removed by our detach, then reapply the original witness.
func (m *MigrationHTTPState) resumeDetached(ctx context.Context, scope transferScope, ops runtimerestore.AnchorOps, ready func()) error {
	if m.Lifecycle == nil || m.RPC == nil {
		return errRefuseStage
	}
	d, err := m.readDelivery(ctx, scope, true, ops)
	if err != nil {
		return err
	}
	if err := d.verifyAnchors(ctx, m.OpenClawDir, false); err != nil {
		return err
	}
	live, err := d.live(ctx)
	if err != nil {
		return err
	}
	var missing []GatewayRetainedAgentSpec
	for _, spec := range d.specs {
		if !slices.Contains(live, spec.AgentID) {
			missing = append(missing, spec)
		}
	}
	if len(missing) > 0 {
		if err := d.current(ctx); err != nil {
			return err
		}
		if cache := m.Lifecycle.ConfigCache; cache != nil {
			defer cache.Invalidate()
		}
		restored, err := m.RPC.AgentsRestoreMany(ctx, missing)
		if err != nil || len(restored) != len(missing) {
			return errors.Join(err, errUnconfirmed)
		}
		live, err = d.live(ctx)
		if err != nil || len(live) != len(d.specs) {
			return errUnconfirmed
		}
	}
	if err := d.a.Restore(ctx); err != nil {
		return err
	}
	if err := d.verifyAnchors(ctx, m.OpenClawDir, true); err != nil {
		return err
	}
	ready()
	if err := d.apply(ctx); err != nil {
		return err
	}
	return d.a.Complete(ctx)
}

func verifyTransferRoster(ctx context.Context, root string, roster []fleetbroker.AgentAnchor, ops runtimerestore.AnchorOps, version int) ([]fleetbroker.AgentAnchor, []string, error) {
	anchors := slices.Clone(roster)
	slices.SortFunc(anchors, func(a, b fleetbroker.AgentAnchor) int { return strings.Compare(a.AgentID, b.AgentID) })
	var ids []string
	for _, anchor := range anchors {
		file := runtimerestore.AgentStorePath(root, anchor.AgentID)
		if err := runtimerestore.AssertUserStorePath(root, file); err != nil {
			return nil, nil, err
		}
		got, err := ops.ReadPostgresAgentAnchor(ctx, file)
		if err != nil || got == nil || got.Schema != anchor.Schema || got.StoreID != anchor.StoreID {
			return nil, nil, errRefuseStage
		}
		if err := runtimerestore.VerifyAgentSchema(ctx, ops, *got, anchor.AgentID, version, true); err != nil {
			return nil, nil, err
		}
		ids = append(ids, anchor.AgentID)
	}
	return anchors, ids, nil
}
