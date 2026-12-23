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

func readFinishedImport(openClawDir, slug string) (finishedImport, bool) {
	if !HasMountedMarker(filepath.Join(openClawDir, "customers"), slug) {
		return finishedImport{}, false
	}
	slot, err := publicationFile(openClawDir, slug, "publishing")
	if err != nil {
		return finishedImport{}, false
	}
	if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
		return finishedImport{}, false
	}
	if _, err := sourcetransferstage.SourceReceipt(openClawDir, slug); !errors.Is(err, os.ErrNotExist) {
		return finishedImport{}, false
	}
	file, err := publicationFile(openClawDir, slug, finishedImportFile)
	if err != nil {
		return finishedImport{}, false
	}
	var done finishedImport
	if err := readReceipt(file, &done); err != nil {
		return finishedImport{}, false
	}
	return done, done.Custody.Valid() && done.Authority != [32]byte{}
}

func finishedImports(openClawDir string, pinned []string) map[string]string {
	out := map[string]string{}
	for _, slug := range pinned {
		if done, ok := readFinishedImport(openClawDir, slug); ok {
			out[slug] = done.Custody.MigrationID
		}
	}
	return out
}

func (m *MigrationHTTPState) importFinished(ctx context.Context, p transferRequest) bool {
	if p.mode != "final" || m.configuredSurgeRequest(p) || m.finalCandidate == nil || m.Lifecycle == nil || m.Lifecycle.Isolated || m.Runtime == nil || m.ReadImportPermit == nil {
		return false
	}
	users := filepath.Join(m.OpenClawDir, "customers")
	if !IsMigratingInPinned(users, p.slug, MigratingInPinTTLMs-finishedImportMarginMs, time.Now().UnixMilli()) || m.Runtime.ActiveProvisioningFor(p.slug) != 0 {
		return false
	}
	if permit, err := m.ReadImportPermit(ctx, p.slug); err != nil || permit != "permitted" {
		return false
	}
	done, ok := readFinishedImport(m.OpenClawDir, p.slug)
	if !ok {
		return false
	}
	claim, err := m.transferClaim(ctx, p.transferScope, false)
	return err == nil && !claim.sameGateway && m.targetTransferAllowed(ctx, p.transferScope, claim) &&
		done.Custody.Equal(claim.custody) && done.Authority == rosterDigest(claim) && ctx.Err() == nil
}
