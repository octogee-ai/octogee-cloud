package provisioner

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

// A failed final import can outlive the pre-copy pin. While the source still
// owns the assignment, ordinary reconciliation sees an unassigned directory.
// Preserve only the workspace installed by a live incoming publication.
func (l *LifecycleService) holdSharedPublication(ctx context.Context, slug string) bool {
	if l.Isolated || l.LookupEnv == nil {
		return false
	}
	slot, err := publicationFile(l.OpenClawDir, slug, "publishing")
	var intent stageReceipt
	if err != nil || readReceipt(filepath.Join(slot, "intent.json"), &intent) != nil {
		return false
	}
	c := intent.Custody
	if intent.Manifest == [32]byte{} || intent.Authority == [32]byte{} || !c.Valid() || c.Epoch != nil || c.GatewayID != l.GatewayID || c.PodUID != l.LookupEnv("POD_UID") || intent.Slug != slug {
		return false
	}
	switch intent.Phase {
	case "restoring", "patching", "applied", "mounted":
	default:
		return false
	}
	key, err := dirKey(l.OpenClawDir, filepath.Join(l.CustomersDir, slug))
	if err != nil || key.Inode == 0 || len(intent.Moves) < 3 || intent.Moves[1].After != key || intent.Moves[1].Relative != filepath.Join("customers", slug) {
		return false
	}
	m := MigrationHTTPState{OpenClawDir: l.OpenClawDir, GatewayID: l.GatewayID, Lifecycle: l, LookupEnv: l.LookupEnv}
	scope := transferScope{migration: c.MigrationID, slug: slug, mode: "final"}
	claim, err := m.transferClaim(ctx, scope, false)
	if err != nil {
		// A revoked claim releases the hold. On a broker outage, leave the
		// directory untouched until the next reconcile can check it again.
		var reply *fleetbroker.HTTPError
		if errors.As(err, &reply) && (reply.Status == http.StatusForbidden || reply.Status == http.StatusNotFound || reply.Status == http.StatusBadRequest) {
			return false
		}
		return !errors.Is(err, staleSource)
	}
	if !(claim.roster.SharedToShared || claim.roster.BuilderToShared) || !claim.custody.Equal(c) || intent.Authority != rosterDigest(claim) {
		return false
	}
	dirs, err := publishDirs(scope, claim)
	if err != nil || len(dirs) != len(intent.Moves) {
		return false
	}
	for i, dir := range dirs {
		if intent.Moves[i].Relative != dir || i > 0 && intent.Moves[i].After.Inode == 0 {
			return false
		}
	}
	return true
}
