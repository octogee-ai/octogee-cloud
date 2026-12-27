package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/agentruntimedirs"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// Both pods of a rolling upgrade have the same gateway ID. Unlike a
// cross-gateway import the target is already assigned, and it may never
// import an activation manifest or issue a Builder handoff receipt.
func (m *MigrationHTTPState) configuredSurgeRequest(p transferRequest) bool {
	if m.finalCandidate == nil || m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(p.slug) || p.attemptID != "" {
		return false
	}
	for _, k := range []string{"transferAttempt", "preserveSource", "anchorOnly", "includeActivationManifest", "workspaceAnchorCommit", "workspaceAnchorProjectCommits", "readBuilderHandoffOnly", "acknowledgeBuilderHandoff"} {
		if _, found := p.body[k]; found {
			return false
		}
	}
	if v, ok := p.body["loadStrategy"]; ok && v != "standard" && v != "expedited" {
		return false
	}
	return p.mode == "keys" || p.mode == "final" && p.body["configTransferMode"] == UserSystemConfigTransfer
}

type surgeProof struct {
	Gateway, Pod, Slug, UID, Migration, Commit string
	Epoch, ClaimedAt                           int64
}
type configuredSurge struct {
	m            *MigrationHTTPState
	scope        transferScope
	proof        surgeProof
	claim        transferClaim
	source, held bool
	state        surgeopenclaw.GateState
	retained     *BrokerUserSnapshot
	lease        string
	generation   int64
}

func (m *MigrationHTTPState) surgeAuthority(ctx context.Context, scope transferScope, source, held bool) (*configuredSurge, error) {
	d := &configuredSurge{m: m, scope: scope, source: source, held: held}
	if ctx.Err() != nil || m.finalCandidate == nil || m.ProcessGate == nil || m.ReadinessGate == nil || m.Runtime == nil || m.Runtime.ActiveProvisioning() != 0 || m.Lifecycle == nil || m.Lifecycle.Broker == nil || m.Lifecycle.Broker.Base == nil || m.RPC == nil || m.heldFresh(scope.slug) {
		return d, errRefuseStage
	}
	owner, err := m.freshClaim(scope.slug)
	if err != nil || owner.OverlayAppliedAt == nil {
		return d, errRefuseStage
	}
	a, err := m.sourceCustody(ctx, scope.slug)
	if err != nil || a.uid != owner.OwnerUID || a.epoch < 0 {
		return d, staleSource
	}
	d.proof = surgeProof{Gateway: m.GatewayID, Pod: a.pod, Slug: scope.slug, UID: a.uid, Migration: scope.migration, Epoch: a.epoch, ClaimedAt: owner.ClaimedAt}
	c := &d.claim
	c.sameGateway = true
	c.custody = sourcetransferstage.IdentityCustody{GatewayID: m.GatewayID, UID: a.uid, MigrationID: scope.migration, PodUID: a.pod}
	c.builderClaimedAt = owner.ClaimedAt
	c.assignmentState = a.state
	if !c.custody.Valid() {
		return d, errRefuseStage
	}
	if source {
		c.custody.Epoch = &a.epoch
		if m.bindBuilderSource(ctx, scope, c) != nil || c.heldFor == "" {
			return d, staleSource
		}
	} else {
		d.state, err = m.freshCommand(ctx, d.request(), "status")
		if err != nil || held && (d.state.Role != "target" || d.state.Mode != "held" || d.state.Phase != "held" || d.state.CompletionStarted != nil && *d.state.CompletionStarted) {
			return d, errRefuseStage
		}
		if held {
			released, err := m.ReadinessGate.Released()
			if err != nil || released {
				return d, errRefuseStage
			}
		}
	}
	target := a.pod
	if source {
		target = c.heldFor
	}
	if scope.migration != "surge-"+m.GatewayID+"-"+target {
		return d, staleSource
	}
	// Only the signed completion handler can ask to release a retained
	// serving home. A quiescing transfer still requires the source's exact
	// convergence receipt and publication journal.
	if scope.mode == "release" && !source && !held && a.state == "serving" {
		if err := d.retainedOwner(ctx, a, owner); err != nil {
			return d, err
		}
	} else if scope.mode != "final" && scope.mode != "release" {
		return d, nil
	}
	if !source && d.retained == nil {
		var proof surgeProof
		file, e := publicationFile(m.OpenClawDir, scope.slug, "converged.json")
		if e != nil || readReceipt(file, &proof) != nil || !commitSHA.MatchString(proof.Commit) {
			return d, errRefuseStage
		}
		d.proof.Commit = proof.Commit
		if d.proof != proof || d.gitHead(ctx) != proof.Commit {
			return d, errRefuseStage
		}
	}
	roster, err := m.Lifecycle.Broker.Base.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{UID: a.uid, Slug: scope.slug})
	if err != nil || roster.Assignment != nil || roster.Migration != nil || roster.FreshRuntimeStoreState != "" || roster.State == nil || roster.SharedToShared || roster.BuilderToShared {
		return d, staleSource
	}
	roster.Anchors = slices.DeleteFunc(roster.Anchors, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == SafeDefaultAgentID })
	if len(roster.Anchors) == 0 || (len(roster.ArchivedAgentIDs)+len(roster.InactiveProjectAgentIDs)) != 0 {
		return d, staleSource
	}
	for _, anchor := range roster.Anchors {
		if !runtimerestore.IsAgentAnchorValid(anchor) || !sysconfig.AgentIDBelongsToConfigOwner(anchor.AgentID, scope.slug) {
			return d, staleSource
		}
	}
	if d.retained != nil {
		// A parked home has no exporting source. Missing agents in an
		// ordinary snapshot cannot prove an unmount. Require an explicit
		// archive before omitting any store from retained activation.
		for _, anchor := range roster.Anchors {
			if a.archived[anchor.AgentID] {
				roster.ArchivedAgentIDs = append(roster.ArchivedAgentIDs, anchor.AgentID)
			}
		}
	} else {
		a.retainUnmounted(&roster)
	}
	c.roster = roster
	if _, err := publishDirs(scope, *c); err != nil {
		return d, err
	}
	return d, nil
}

func (d *configuredSurge) request() surgeopenclaw.MigrationRequest {
	return surgeopenclaw.MigrationRequest{MigrationID: d.scope.migration, Slug: d.scope.slug, TargetPodUID: d.proof.Pod}
}

func (d *configuredSurge) current(ctx context.Context) error {
	next, err := d.m.surgeAuthority(ctx, d.scope, d.source, d.held)
	if err != nil || next.proof != d.proof || next.lease != d.lease || next.generation != d.generation || next.claim.heldFor != d.claim.heldFor || next.claim.assignmentState != d.claim.assignmentState || rosterDigest(next.claim) != rosterDigest(d.claim) {
		return staleSource
	}
	return nil
}

func (d *configuredSurge) gitHead(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "git", "-C", sysconfig.SystemConfigDir(d.m.OpenClawDir), "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (d *configuredSurge) acceptCommit(ctx context.Context, commit string) error {
	if !commitSHA.MatchString(commit) || d.gitHead(ctx) != commit || d.current(ctx) != nil {
		return errRefuseStage
	}
	file, err := publicationFile(d.m.OpenClawDir, d.scope.slug, "converged.json")
	if err != nil {
		return err
	}
	proof := d.proof
	proof.Commit = commit
	return writeReceipt(file, proof)
}

func (d *configuredSurge) digest() [sha256.Size]byte {
	data, _ := json.Marshal(d.proof)
	return sha256.Sum256(data)
}

func (d *configuredSurge) verifyStores(ctx context.Context, root string) error {
	version, err := d.m.imageSchema()
	if err != nil {
		return err
	}
	ops := d.m.finalCandidate.ops
	if ops == nil {
		ops = runtimerestore.NodeAnchorOps{LookupEnv: d.m.LookupEnv}
	}
	roster := d.claim.roster
	_, _, err = verifyTransferRoster(ctx, root, roster.Anchors, ops, version)
	if err != nil {
		return err
	}
	// State and auxiliary anchors are hydrated by prelaunch. They do not
	// travel in the customer tree and must still identify the same stores.
	base := d.m.OpenClawDir
	if err := runtimerestore.AssertUserStorePath(base, runtimerestore.LocalStateStorePath(base)); err != nil {
		return err
	}
	state, err := runtimerestore.ReadLocalGatewayStateAnchor(ctx, ops, base)
	if err != nil || state == nil || *state != *roster.State {
		return errRefuseStage
	}
	if err := runtimerestore.VerifyGatewayStateAnchorInPostgres(ctx, ops, *state); err != nil {
		return err
	}
	aux, err := runtimerestore.ReadLocalAuxiliaryAnchors(ctx, ops, base)
	if err != nil || len(aux) != len(roster.Auxiliary) {
		return errRefuseStage
	}
	for _, a := range aux {
		if !slices.Contains(roster.Auxiliary, a) {
			return errRefuseStage
		}
		if err := runtimerestore.VerifyAuxiliaryAnchorInPostgres(ctx, ops, a); err != nil {
			return err
		}
	}
	return d.current(ctx)
}

func (d *configuredSurge) configMatches(config map[string]any) error {
	root := d.m.OpenClawDir
	plan, err := agentruntimedirs.ConfiguredUserPortableStatePlanFromConfig(config, root)
	if err != nil {
		return err
	}
	if err = agentruntimedirs.AssertConfiguredUserPortableStatePlanOnDisk(root, plan); err != nil {
		return err
	}
	ids := slices.DeleteFunc(plan.AgentIDs, func(id string) bool { return id == SafeDefaultAgentID })
	dirs := make(map[string]string, len(ids))
	for _, id := range ids {
		// A retained config may predate the archive. Permit this entry
		// only when both its own store and the broker archive agree. The
		// full attach after restart removes it from the running roster.
		if d.retained != nil && d.claim.unmounted(id) {
			if !slices.Contains(plan.AgentDirs, "agents/"+id+"/agent") {
				return errRefuseStage
			}
			continue
		}
		dirs[id] = "agents/" + id + "/agent"
	}
	active, err := d.claim.activeRoster(dirs)
	if err != nil {
		return err
	}
	for _, a := range active {
		if !slices.Contains(plan.AgentDirs, dirs[a.AgentID]) {
			return errRefuseStage
		}
	}
	for _, item := range plan.Paths {
		rel := item.RelativePath
		if d.retained != nil && rel == "workspace-"+SafeDefaultAgentID {
			continue
		}
		if strings.HasPrefix(rel, "agents/") || rel == "customers/"+d.scope.slug || strings.HasPrefix(rel, "customers/"+d.scope.slug+"/") {
			continue
		}
		// Never silently skip existing portable state outside the transfer set.
		if _, err := os.Lstat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			return errRefuseStage
		}
	}
	return nil
}

func (d *configuredSurge) verifyConfig() error {
	path := d.m.LookupEnv("OPENCLAW_CONFIG_PATH")
	if path == "" {
		path = filepath.Join(d.m.OpenClawDir, "openclaw.json")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var config map[string]any
	if json.Unmarshal(raw, &config) != nil {
		return errRefuseStage
	}
	if err := d.configMatches(config); err != nil {
		return err
	}
	if d.source || d.retained != nil {
		return nil
	}
	// The runtime projection may differ from the tracked config. Its
	// tenant roster must still match the specifically accepted commit.
	data, ok := sysconfig.DefaultReadSystemConfigCommitBlob(sysconfig.SystemConfigDir(d.m.OpenClawDir), d.proof.Commit, sysconfig.OpenClawConfigFilename)
	if !ok {
		return errRefuseStage
	}
	var desired map[string]any
	if json.Unmarshal(data, &desired) != nil {
		return errRefuseStage
	}
	return d.configMatches(desired)
}

func (m *MigrationHTTPState) pushConfiguredSurge(ctx context.Context, p transferRequest, dest transferDestination) error {
	d, err := m.surgeAuthority(ctx, p.transferScope, true, true)
	if err != nil {
		return err
	}
	if err := d.verifyConfig(); err != nil {
		return err
	}
	sources, err := m.transferPaths(p.transferScope, d.claim)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp("", "migration-source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	handoff, _ := m.handoff(p.transferScope, d.claim, m.OpenClawDir)
	handoff.Current = d.current
	if err := m.stageSourceFiles(ctx, d.claim, stage, sources, handoff, nil); err != nil {
		return err
	}
	if err := d.verifyStores(ctx, m.OpenClawDir); err != nil {
		return err
	}
	if err := dest.push(ctx, p.mode, sources); err != nil {
		return err
	}
	return d.current(ctx)
}

func (m *MigrationHTTPState) finishConfiguredSurge(ctx context.Context, s *rsyncImportSession) error {
	d := s.surge
	tx, err := m.pendingPublication(ctx, s.transferScope, d.claim, d.current)
	if err != nil {
		return err
	}
	if tx != nil {
		// A retry before completion may replace only its own private landing.
		if tx.Phase != "files" && (tx.Phase != "surge" || tx.Manifest != d.digest()) {
			return errRefuseStage
		}
		if err := tx.mark("files"); err != nil {
			return err
		}
		if err := tx.rollback(ctx); err != nil {
			return err
		}
	}
	landing, err := os.MkdirTemp(m.OpenClawDir, ".migration-landing-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(landing)
	handoff, _ := m.handoff(s.transferScope, d.claim, s.stage)
	handoff.Current = d.current
	if err := m.stageTargetFiles(ctx, s.transferScope, s.stage, landing, handoff); err != nil {
		return err
	}
	if err := d.verifyStores(ctx, landing); err != nil {
		return err
	}
	tx, err = m.newPublication(ctx, s.transferScope, d.claim, landing, d.current)
	if err != nil {
		return err
	}
	tx.Manifest = d.digest()
	if err = tx.install(ctx); err == nil {
		err = d.verifyConfig()
	}
	if err == nil && !m.Lifecycle.hasCanonicalWorkspace(ctx, s.slug) {
		err = errRefuseStage
	}
	if err == nil {
		err = d.verifyStores(ctx, m.OpenClawDir)
	}
	if err == nil {
		err = tx.mark("surge")
	}
	if err != nil {
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return errors.Join(err, tx.rollback(recovery))
	}
	return nil
}
