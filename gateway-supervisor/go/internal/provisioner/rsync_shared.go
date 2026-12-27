package provisioner

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

const verifiedExportFile = "verified-export.json"

// Once a final export succeeds Fleet transfers SQL ownership before
// publishing on the target. Retrying that exact export can reuse the
// source's verified schema while the same pod holds custody.
type sourceExportReceipt struct {
	Custody          sourcetransferstage.IdentityCustody
	Roster, Manifest [sha256.Size]byte
	Version          int
	HeldFor          string
	Exported         map[string]retiredAgent
}

func (r sourceExportReceipt) valid() bool {
	return r.Version > 0 && r.Custody.Valid() && (r.Custody.Epoch != nil || len(r.Exported) == 0) &&
		r.Roster != [sha256.Size]byte{} && r.Manifest != [sha256.Size]byte{}
}

func (r sourceExportReceipt) clone() sourceExportReceipt {
	if r.Custody.Epoch != nil {
		epoch := *r.Custody.Epoch
		r.Custody.Epoch = &epoch
	}
	r.Exported = maps.Clone(r.Exported)
	return r
}

func (r sourceExportReceipt) matches(other sourceExportReceipt) bool {
	return r.valid() && other.valid() && r.Version == other.Version && r.Custody.Equal(other.Custody) &&
		r.HeldFor == other.HeldFor && r.Roster == other.Roster && r.Manifest == other.Manifest
}

// Readiness and the final transfer must read the same live projection.
// An isolated gateway may retain an obsolete Shared config at the root.
func (m *MigrationHTTPState) sourceActivationConfigPath() string {
	if m.Lifecycle != nil && m.Lifecycle.OpenClawConfig != "" {
		return m.Lifecycle.OpenClawConfig
	}
	return filepath.Join(m.OpenClawDir, "openclaw.json")
}

// Capture the source manifest under current broker authority before
// detaching the live agent roster or staging any files.
func (m *MigrationHTTPState) stageSharedSource(ctx context.Context, scope transferScope, stage string, receipt *sourceExportReceipt) (_ *sourcetransferstage.SharedActivation, _ []sourcetransferstage.TransferSource, result error) {
	phase := "source-authority"
	defer func() {
		if phase != "" {
			m.syncFailure(phase, result)
		}
	}()
	if m.Lifecycle == nil || m.Lifecycle.Isolated && m.finalCandidate == nil || m.RPC == nil || scope.mode != "final" {
		return nil, nil, errRefuseStage
	}
	info, err := os.ReadDir(stage)
	if err != nil || len(info) != 0 {
		return nil, nil, errRefuseStage
	}
	claim, err := m.transferClaim(ctx, scope, true)
	if err != nil {
		phase = authorityRefusal(err, "source-authority-refused")
		return nil, nil, err
	}
	handoff, workspace := m.handoff(scope, claim, m.OpenClawDir)
	sources, err := m.transferPaths(scope, claim)
	if err != nil {
		phase = inventoryRefusal(err)
		return nil, nil, err
	}
	phase = "manifest"
	if err := m.lockConfig(ctx); err != nil {
		return nil, nil, err
	}
	activation, err := sourcetransferstage.CaptureSharedSource(ctx, workspace, stage, m.sourceActivationConfigPath())
	m.unlockConfig()
	if err != nil {
		return nil, nil, err
	}
	dirs, err := activation.Roster(ctx)
	if err != nil {
		return nil, nil, err
	}
	if _, err = claim.activeRoster(dirs); err != nil {
		return nil, nil, err
	}
	phase = "" // stageSourceFiles reports a narrower failure category.
	handoff.Current = activation.Current
	// Builder authority has no Shared assignment envelope. transferClaim
	// independently checks its assignment, overlay and supervisor role. Bind
	// a stopped source to the same held target as well as the overlay timestamp.
	authorized := claim.roster.Assignment != nil && claim.roster.Migration != nil
	if m.Lifecycle.Isolated {
		authorized = claim.builderClaimedAt > 0
	}
	if receipt != nil && authorized && !claim.sameGateway && claim.assignmentState == "quiescing" {
		*receipt = sourceExportReceipt{Custody: claim.custody, Roster: rosterDigest(claim), Manifest: activation.Digest(), HeldFor: claim.heldFor}
		if !m.Lifecycle.Isolated {
			receipt.Exported = make(map[string]retiredAgent)
			for _, a := range claim.roster.Anchors {
				key, err := dirKey(m.OpenClawDir, filepath.Join(m.OpenClawDir, "agents", a.AgentID))
				if err != nil || key.Inode == 0 {
					return nil, nil, errRefuseStage
				}
				receipt.Exported[a.AgentID] = retiredAgent{Key: key, Store: a.StoreID, Schema: a.Schema}
			}
		}
	} else {
		receipt = nil
	}
	if err := m.stageSourceFiles(ctx, claim, stage, sources, handoff, receipt); err != nil {
		return nil, nil, err
	}
	return activation, append(sources, activation.TransferSource(stage)), nil
}

func (m *MigrationHTTPState) stageSourceFiles(ctx context.Context, claim transferClaim, stage string, sources []sourcetransferstage.TransferSource, handoff sourcetransferstage.PostgresHandoff, receipt *sourceExportReceipt) (result error) {
	phase := "anchor-export"
	defer func() { m.syncFailure(phase, result) }()
	detach := func(ctx context.Context, ids []string) error {
		phase = "source-schema"
		if m.finalCandidate != nil {
			// The source must also be able to resume this exact roster.
			// Refuse a skewed image before detaching the first live agent.
			version, err := m.imageSchema()
			if err != nil {
				return err
			}
			retry := false
			if receipt != nil {
				receipt.Version = version
				prev, ok, err := m.getVerifiedExport(handoff.Slug)
				if err != nil {
					return err
				}
				if ok {
					retry = receipt.matches(prev)
				}
				if !retry {
					if err := m.deleteVerifiedExport(handoff.Slug); err != nil {
						return err
					}
				}
			}
			ops := handoff.Ops
			if m.finalCandidate.ops != nil {
				ops = m.finalCandidate.ops
			}
			for _, a := range handoff.Anchors {
				if err := handoff.Current(ctx); err != nil {
					return err
				}
				// Export has already verified every local SQLite anchor against
				// the broker roster. Only the metadata read uses this proof.
				if retry {
					continue
				}
				target := runtimerestore.PostgresAnchor{StoreID: a.StoreID, Schema: a.Schema}
				if err := runtimerestore.VerifyAgentSchema(ctx, ops, target, a.AgentID, version, true); err != nil {
					return err
				}
			}
			if err := handoff.Current(ctx); err != nil {
				return err
			}
		}
		phase = "anchor-snapshot"
		if claim.heldFor != "" {
			// OpenClaw was already stopped by the supervisor. Issuing an
			// agents.detach RPC here would wait on a process that cannot reply.
			return handoff.Current(ctx)
		}
		if cache := m.Lifecycle.ConfigCache; cache != nil {
			defer cache.Invalidate()
		}
		phase = "detach"
		if err := m.lockConfig(ctx); err != nil {
			return err
		}
		defer m.unlockConfig()
		// The desired roster does not prove that a previous local activation
		// stopped. Drain inactive projects individually so an already absent
		// agent cannot prevent other agents from being detached.
		for _, id := range ids {
			if slices.Contains(claim.roster.InactiveProjectAgentIDs, id) {
				if err := m.detachTransferAgents(ctx, []string{id}, handoff.Current, time.Second); err != nil {
					return err
				}
			}
		}
		detachErr := m.detachTransferAgents(ctx, slices.DeleteFunc(ids, claim.unmounted), handoff.Current, time.Second)
		if detachErr != nil {
			return detachErr
		}
		phase = "anchor-snapshot"
		return nil
	}
	if _, err := handoff.Export(ctx, m.OpenClawDir, stage, sources, detach); err != nil {
		return err
	}
	phase = "copy"
	if err := copySharedSources(ctx, stage, sources); err != nil {
		return err
	}
	phase = "portable-export"
	if err := sourcetransferstage.ExportPortableCodex(ctx, sources, stage, m.Log); err != nil {
		return err
	}
	if err := handoff.Current(ctx); err != nil {
		return err
	}
	for i := range sources {
		sources[i].Cwd = stage
	}
	return nil
}

func copySharedSourceArgs(rulesFile, stage string) []string {
	opts := sourcetransferstage.RsyncLocalCopyOptions()
	return append(opts, "--no-owner", "--no-group", "--no-devices", "--no-specials", "--no-links",
		"--exclude=.octogee-snapshot", "--exclude=.octogee-codex-snapshots", "--exclude=/*/*/.system/.mounted",
		"--exclude=/*/*/.system/.migrating-in", "--exclude=/*/*/.mounted", "--exclude=/*/*/.migrating-in.json",
		"--recursive", "--from0", "--files-from=-", "--filter=merge "+rulesFile, "--", "./", stage+"/")
}

// Overlay regular files on the detached snapshot tree without deleting it.
// The outgoing final rsync still uses checksums and deletion at its peer.
func copySharedSources(ctx context.Context, stage string, sources []sourcetransferstage.TransferSource) error {
	root, list, rules, err := sourcetransferstage.NativeRsyncList(sources)
	if err != nil {
		return err
	}
	if !transferScratch.MatchString(stage) {
		return errRefuseStage
	}
	tmp, err := os.CreateTemp("", "migration-rules-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(rules)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	opts := copySharedSourceArgs(tmp.Name(), stage)
	cmd := rsyncCommand(ctx, opts...)
	cmd.Dir = root
	cmd.Stdin = strings.NewReader(list)
	return cmd.Run()
}

func (m *MigrationHTTPState) stageSharedTarget(ctx context.Context, scope transferScope, stage, landing string, source sourcetransferstage.IdentityCustody) (*sourcetransferstage.SharedActivation, error) {
	if !m.untouchedTarget(ctx, scope.slug) || scope.mode != "final" || source.Epoch == nil {
		return nil, errRefuseStage
	}
	claim, err := m.transferClaim(ctx, scope, false)
	if err != nil {
		return nil, err
	}
	receipt := claim.roster.Migration
	if receipt == nil || claim.custody.PodUID == source.PodUID || receipt.SourceGatewayID != source.GatewayID || receipt.SourceEpoch != *source.Epoch ||
		claim.custody.UID != source.UID || source.MigrationID != scope.migration || !m.targetTransferAllowed(ctx, scope, claim) {
		return nil, staleSource
	}
	handoff, workspace := m.handoff(scope, claim, stage)
	if err := m.stageTargetFiles(ctx, scope, stage, landing, handoff); err != nil {
		return nil, err
	}
	// Keep the activation envelope in staging, outside the portable files.
	return sourcetransferstage.CaptureSharedTarget(ctx, workspace, m.OpenClawDir, source)
}

func (m *MigrationHTTPState) stageTargetFiles(ctx context.Context, scope transferScope, stage, landing string, handoff sourcetransferstage.PostgresHandoff) (result error) {
	phase := "anchor-export"
	defer func() { m.syncFailure(phase, result) }()
	resolved, err := filepath.EvalSymlinks(landing)
	if err != nil || resolved != landing || landing == m.OpenClawDir {
		return errRefuseStage
	}
	entries, err := os.ReadDir(landing)
	if err != nil || len(entries) > 0 {
		return errRefuseStage
	}
	var sources []sourcetransferstage.TransferSource
	for _, a := range handoff.Anchors {
		sources = append(sources, sourcetransferstage.TransferSource{Cwd: stage, Path: filepath.Join("agents", a.AgentID)})
	}
	sources = append(sources, sourcetransferstage.TransferSource{Cwd: stage, Path: filepath.Join("customers", scope.slug)})
	gitDir := filepath.Join("git-metadata", scope.slug)
	if _, err := os.Lstat(filepath.Join(stage, gitDir)); err == nil {
		sources = append(sources, sourcetransferstage.TransferSource{Cwd: stage, Path: gitDir})
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, _, err := sourcetransferstage.AdmitSourceTree(stage, scope.slug, sources); err != nil {
		return err
	}
	if err := handoff.Prepare(ctx, stage, landing); err != nil {
		return err
	}
	if err := copySharedSources(ctx, landing, sources); err != nil {
		return err
	}
	if err := handoff.PreparePortableCodex(ctx, stage, landing, m.Log); err != nil {
		return err
	}
	if !m.untouchedTarget(ctx, scope.slug) {
		return errRefuseStage
	}
	return nil
}

// The snapshot has already proved the broker roster, store anchors and workspace.
// Detached agents may be absent on a retry after target publication failed.
// Recheck custody before every RPC. Only retry an explicit drain in progress.
func (m *MigrationHTTPState) detachTransferAgents(ctx context.Context, ids []string, current func(context.Context) error, delay time.Duration) error {
	for batch := range slices.Chunk(ids, maxDetachBatch) {
		for attempt := 1; ; attempt++ {
			if err := current(ctx); err != nil {
				return err
			}
			var err error
			if len(batch) == 1 {
				err = m.RPC.AgentsDetach(ctx, batch[0])
				var wire *OpenclawWireError
				if errors.As(err, &wire) && wire.Code == "rpc-error" && wire.Message == `agent "`+batch[0]+`" not found` {
					break
				}
			} else {
				err = m.RPC.AgentsDetachMany(ctx, batch)
			}
			if err == nil {
				break
			}
			if attempt >= 4 || !IsAgentDeletionDrainingRPCError(err) {
				return err
			}
			if err := sleepCtx(ctx, delay); err != nil {
				return err
			}
		}
	}
	return nil
}
