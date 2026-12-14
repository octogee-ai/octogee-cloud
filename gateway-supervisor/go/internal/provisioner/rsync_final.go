package provisioner

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"os"
)

type finalTransferCandidate struct{ ops runtimerestore.AnchorOps }

func (m *MigrationHTTPState) sharedCandidate(p transferRequest) bool {
	if m.finalCandidate == nil || m.Lifecycle == nil || m.Lifecycle.Isolated || m.RPC == nil {
		return false
	}
	if v, ok := p.body["configTransferMode"]; ok && v != ActivationManifestTransfer {
		return false
	}
	if v, ok := p.body["loadStrategy"]; ok && v != "standard" && v != "expedited" {
		return false
	}
	for _, key := range []string{"readBuilderHandoffOnly", "acknowledgeBuilderHandoff", "preserveSource", "anchorOnly", "workspaceAnchorCommit", "workspaceAnchorProjectCommits"} {
		if _, ok := p.body[key]; ok {
			return false
		}
	}
	return true
}

func (m *MigrationHTTPState) pushShared(ctx context.Context, p transferRequest, d transferDestination) error {
	stage, err := os.MkdirTemp("", "migration-source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	a, sources, err := m.stageSharedSource(ctx, p.transferScope, stage)
	if err != nil {
		return err
	}
	if err := a.Current(ctx); err != nil {
		return err
	}
	if err := d.push(ctx, "final", sources); err != nil {
		return err
	}
	return a.Current(ctx)
}

func (m *MigrationHTTPState) finishShared(ctx context.Context, p transferRequest, s *rsyncImportSession) error {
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
	d, err := m.openSharedDelivery(ctx, p.transferScope, m.finalCandidate.ops)
	if err != nil {
		return err
	}
	if landing == "" && d.tx == nil {
		return errRefuseStage
	}
	return d.publish(ctx, landing, p.body["loadStrategy"] == "expedited")
}
