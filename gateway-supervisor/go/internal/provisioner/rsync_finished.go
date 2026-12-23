package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

const (
	finishedImportFile     = "finished.json"
	finishedImportMarginMs = 5 * 60 * 1000
)

type finishedImport struct {
	Custody   sourcetransferstage.IdentityCustody
	Authority [32]byte
}

func (d *sharedDelivery) recordFinishedImport() error {
	file, err := publicationFile(d.m.OpenClawDir, d.scope.slug, finishedImportFile)
	if err != nil {
		return err
	}
	return writeReceipt(file, finishedImport{Custody: d.tx.Custody, Authority: d.tx.Authority})
}

func (m *MigrationHTTPState) importFinished(ctx context.Context, p transferRequest) bool {
	if p.mode != "final" || m.configuredSurgeRequest(p) || m.finalCandidate == nil || m.Lifecycle == nil || m.Lifecycle.Isolated || m.Runtime == nil || m.ReadImportPermit == nil {
		return false
	}
	users := filepath.Join(m.OpenClawDir, "customers")
	if !HasMountedMarker(users, p.slug) || !IsMigratingInPinned(users, p.slug, MigratingInPinTTLMs-finishedImportMarginMs, time.Now().UnixMilli()) || m.Runtime.ActiveProvisioningFor(p.slug) != 0 {
		return false
	}
	if permit, err := m.ReadImportPermit(ctx, p.slug); err != nil || permit != "permitted" {
		return false
	}
	file, err := publicationFile(m.OpenClawDir, p.slug, finishedImportFile)
	if err != nil {
		return false
	}
	var done finishedImport
	if readReceipt(file, &done) != nil || !done.Custody.Valid() || done.Authority == [32]byte{} {
		return false
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(file), "publishing")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if _, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, p.slug); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	claim, err := m.transferClaim(ctx, p.transferScope, false)
	return err == nil && !claim.sameGateway && m.targetTransferAllowed(ctx, p.transferScope, claim) &&
		done.Custody.Equal(claim.custody) && done.Authority == rosterDigest(claim) && ctx.Err() == nil
}
