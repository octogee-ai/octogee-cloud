package provisioner

import (
	"context"
	"errors"
	"os"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type finalTransferCandidate struct {
	schemaVersion func() (int, error)
	ops           runtimerestore.AnchorOps
	git           sysconfig.GitExecFn
	cli           func(context.Context, ...string) ([]byte, error)
}

// Keep the wire errors opaque and never log migration arguments, subprocess
// output, RPC messages, or user data. The Kind smoke aggregates these stages.
func (m *MigrationHTTPState) syncFailure(stage string, err error) {
	if err == nil || m.Log == nil {
		return
	}
	switch stage {
	case "prepare", "prepare-prelaunch-preparing", "prepare-gate-starting", "prepare-hydrate-unavailable", "prepare-not-released",
		"source-authority", "source-authority-refused", "source-authority-unavailable", "source-authority-busy", "source-authority-changed",
		"source-inventory-path", "source-inventory-type", "source-inventory-limit", "source-inventory-missing", "source-inventory-unreadable",
		"manifest", "detach", "send", "receive",
		"anchor-export", "source-schema", "anchor-snapshot", "copy", "portable-export",
		"stage", "admission", "publish", "publish-precopy", "publish-retained",
		"precopy-receipt", "precopy-tree", "precopy-claim", "precopy-identity", "precopy-owner", "precopy-baseline",
		"precopy-roots", "precopy-retained", "precopy-existing", "precopy-copy", "precopy-proof", "precopy-authority", "precopy-install",
		"publish-agent-claim", "publish-agent-layout", "publish-agent-anchor", "publish-agent-catalog",
		"publish-agent-retained-first-store", "publish-agent-retained-first-sessions", "publish-agent-retained-digest",
		"publish-agent-retained-roster", "publish-agent-retained-source-tree", "publish-agent-retained-landing-anchor",
		"publish-agent-retained-stores", "publish-agent-retained-store-verify", "publish-agent-retained-detached-agent-dir",
		"publish-agent-retained-detached-sqlite", "publish-agent-retained-detached-dir", "publish-agent-retained-detached-file",
		"publish-agent-retained-unrecognized-store", "publish-agent-retained-unrecognized-auth",
		"publish-agent-retained-unrecognized-models", "publish-agent-retained-unrecognized-other",
		"publish-agent-retained-detached-meta", "publish-agent-retained-held-dir", "publish-agent-retained-held-dir-missing", "publish-agent-retained-held-mismatch",
		"publish-agent-retained-held-missing", "publish-agent-retained-held-invalid",
		"publish-install", "restore", "projects", "profiles",
		"apply", "verify", "verify-revision", "verify-roster", "verify-bindings",
		"verify-accounts", "verify-dormant", "verify-authority", "verify-reload", "commit", "ack",
		"unmount-lock", "unmount-receiving", "unmount-config-lock", "unmount-no-final-candidate",
		"rollback-publishing", "rollback-incoming-read", "rollback-cancelled-read", "rollback-scope",
		"rollback-eviction-lock", "rollback-untouched", "rollback-pod-mismatch", "rollback-source-receipt",
		"rollback-transfer-claim", "rollback-claim-mismatch", "rollback-gate-read", "rollback-gate-terminal",
		"rollback-gate-roster", "rollback-builder-admission", "rollback-verify", "rollback-move",
		"rollback-unreserve", "rollback-finalize",
		"unmount-source-mounted", "unmount-source-holds", "unmount-source-receipt", "unmount-source-current", "unmount-source-evict":
		m.Log("[native-sync] " + stage + " failed")
	}
}

func (m *MigrationHTTPState) sharedCandidate(p transferRequest) bool {
	if m.finalCandidate == nil || m.Lifecycle == nil || m.RPC == nil {
		return false
	}
	if v, ok := p.body["configTransferMode"]; ok && v != ActivationManifestTransfer {
		return m.configuredSurgeRequest(p)
	}
	if v, ok := p.body["loadStrategy"]; ok && v != "standard" && v != "expedited" {
		return false
	}
	if m.Lifecycle.Isolated {
		if v, seen := p.body["preserveSource"]; seen && v != true {
			return false
		}
		if p.body["rpcPhase"] == "push-rsync-state" {
			return m.Lifecycle.IsConfiguredUser(p.slug) && p.body["includeActivationManifest"] == true && p.body["anchorOnly"] == nil && p.body["workspaceAnchorCommit"] == nil && p.body["workspaceAnchorProjectCommits"] == nil
		}
		if !m.Lifecycle.IsConfiguredUser(p.slug) || p.attemptID == "" || p.body["anchorOnly"] != nil || p.body["workspaceAnchorCommit"] != nil || p.body["workspaceAnchorProjectCommits"] != nil {
			return false
		}
		return p.body["rpcPhase"] == "prepare-rsync-import" || p.body["acknowledgeBuilderHandoff"] == true
	}
	for _, key := range []string{"readBuilderHandoffOnly", "acknowledgeBuilderHandoff", "preserveSource", "anchorOnly", "workspaceAnchorCommit", "workspaceAnchorProjectCommits"} {
		if _, ok := p.body[key]; ok {
			return false
		}
	}
	return true
}

func (m *MigrationHTTPState) pushShared(ctx context.Context, p transferRequest, d transferDestination) (result error) {
	stage, err := os.MkdirTemp("", "migration-source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	var receipt sourceExportReceipt
	a, sources, err := m.stageSharedSource(ctx, p.transferScope, stage, &receipt)
	if err != nil {
		return err
	}
	defer func() { m.syncFailure("send", result) }()
	if err := a.Current(ctx); err != nil {
		return err
	}
	if err := d.push(ctx, "final", sources); err != nil {
		return err
	}
	if err := a.Current(ctx); err != nil {
		return err
	}
	if receipt.Version > 0 {
		if err := m.setVerifiedExport(p.slug, receipt); err != nil {
			return err
		}
	}
	return nil
}

func (m *MigrationHTTPState) finishShared(ctx context.Context, p transferRequest, s *rsyncImportSession) (result error) {
	phase := "receive"
	defer func() { m.syncFailure(phase, result) }()
	if s.finalClaim == nil {
		return errRefuseStage
	}
	current := m.stillCurrent(p.transferScope, false, *s.finalClaim)
	if err := current(ctx); err != nil {
		return err
	}
	source, err := sourcetransferstage.SourceReceipt(s.stage, p.slug)
	if err != nil {
		return err
	}
	slot, err := publicationFile(m.OpenClawDir, p.slug, "publishing")
	if err != nil {
		return err
	}
	phase = "stage"
	landing := ""
	if _, err := os.Lstat(slot); errors.Is(err, os.ErrNotExist) {
		landing, err = os.MkdirTemp(m.OpenClawDir, ".migration-landing-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(landing)
		if _, err := m.stageSharedTarget(ctx, p.transferScope, s.stage, landing, source); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		previous, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, p.slug)
		if err != nil || !previous.Equal(source) {
			return errRefuseStage
		}
	}
	if err := current(ctx); err != nil {
		return err
	}
	phase = "admission"
	if err := m.lockConfig(ctx); err != nil {
		return err
	}
	defer m.unlockConfig()
	d, err := m.openSharedDelivery(ctx, p.transferScope, m.finalCandidate.ops)
	if err != nil {
		return err
	}
	if d.builder != nil {
		d.claim.operatorRebind = s.finalClaim.operatorRebind
		d.builder.attempt = p.attemptID
		d.builder.preserve = p.body["preserveSource"] == true
	}
	if landing == "" && d.tx == nil {
		return errRefuseStage
	}
	phase = ""
	return d.publishImport(ctx, landing, p.body["loadStrategy"] == "expedited")
}

func (m *MigrationHTTPState) targetTransferAllowed(ctx context.Context, scope transferScope, claim transferClaim) bool {
	if m.Lifecycle.Isolated {
		_, err := m.builderAdmission(ctx, scope, claim)
		return err == nil
	}
	return claim.sameGateway || claim.roster.SharedToShared || claim.roster.BuilderToShared
}

func (m *MigrationHTTPState) imageSchema() (int, error) {
	if m.finalCandidate != nil && m.finalCandidate.schemaVersion != nil {
		return m.finalCandidate.schemaVersion()
	}
	return runtimerestore.ImageAgentSchemaVersion()
}
