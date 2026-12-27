package fleetbroker

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"regexp"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var sharedTarget = regexp.MustCompile("^shared-[a-z0-9]+$")
var fingerprint = regexp.MustCompile("^[a-f0-9]{16}$")

func handleMigrationTargetImportPermit(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	slug, _ := body["slug"].(string)
	if !isValidSlug(slug) {
		server.WriteError(w, 400, "invalid_slug")
		return
	}
	var held bool
	err := deps.Store.ReadTransaction(r.Context(), "fleet-broker.target-import-hold", func(tx FleetBrokerStore) error {
		owner, err := tx.FindUserBySlug(r.Context(), slug)
		if err != nil {
			return err
		}
		held, err = importHeld(r.Context(), tx, b.GatewayID, owner)
		return err
	})
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if held {
		server.WriteError(w, 409, "held_native_return_target_excluded")
		return
	}
	w.WriteHeader(204)
}

func importHeld(ctx context.Context, tx FleetBrokerStore, gw string, u *platformstate.PlatformUserRecord) (bool, error) {
	if u == nil {
		return false, nil
	}
	const kind = "native-return-target-exclusion"
	audit, err := tx.GetAudit(ctx, fmt.Sprintf("audit-%x", sha256.Sum256([]byte(kind+":"+u.UID))))
	if err != nil {
		return true, err
	}
	if audit != nil {
		target := asObject(audit["target"])
		old := stringField(target, "targetGatewayId")
		if asObject(audit["mutation"])["kind"] != kind || target["uid"] != u.UID || old == "" || old == gw {
			return true, nil
		}
		root, err := tx.GetGatewayRoot(ctx, gw)
		if err != nil || root == nil {
			return true, err
		}
		if root.GatewayClass != "isolated" {
			ok, err := retirementCurrent(ctx, tx, old, audit, asObject(target["sharedHandoffRelease"]))
			if !ok || err != nil {
				return true, err
			}
		}
	}
	id := stringField(u.Fences.Migration, "operationId")
	if id == "" {
		return false, nil
	}
	op, err := tx.GetOperation(ctx, id)
	if op == nil || err != nil {
		return false, err
	}
	handoff := op.SchedulerHandoff
	if op.Input["toGatewayId"] != gw && handoff["toGatewayId"] != gw {
		return false, nil
	}
	f := asObject(handoff["forwardRecovery"])
	if asObject(f["sharedTargetImportHold"])["gatewayId"] == gw || f["offlineSourceRecovery"] != nil {
		return true, nil
	}
	rec := asObject(f["sourceReconcile"])
	if rec == nil {
		return false, nil
	}
	receipt := asObject(rec["receipt"])
	verified, vok := integer(receipt["verifiedAt"])
	requested, rok := integer(rec["requestedAt"])
	return !vok || !rok || verified < requested || !fingerprint.MatchString(stringField(receipt, "appliedFingerprint")) || !tokenHashRE.MatchString(stringField(receipt, "activationManifestSha256")), nil
}

func retirementCurrent(ctx context.Context, tx FleetBrokerStore, gw string, audit, release map[string]any) (bool, error) {
	proof := asObject(release["retirement"])
	verified, ok := integer(release["verifiedAt"])
	id := "shared-pool-retire-" + gw
	if !sharedTarget.MatchString(gw) || audit["status"] != "completed" || audit["outcome"] != "completed" || stringField(release, "actor") == "" || !ok || len(proof) != 4 || proof["operationId"] != id {
		return false, nil
	}
	op, err := tx.GetOperation(ctx, id)
	if err != nil || op == nil {
		return false, err
	}
	version, ok := integer(op.Input["retirementClaimVersion"])
	if !ok || version <= 0 || !sameInt(proof["version"], version) || op.CompletedAt == nil || *op.CompletedAt < op.CreatedAt || verified < *op.CompletedAt || !sameInt(proof["completedAt"], *op.CompletedAt) || !sameInt(proof["createdAt"], op.CreatedAt) {
		return false, nil
	}
	if op.Kind != "retire-gateway" || op.Status != "succeeded" || str(op.GatewayID) != gw || op.Input["gatewayId"] != gw || op.Input["source"] != "shared-pool-scaler" || op.Input["retainData"] == true || op.Input["retainServiceAccount"] == true {
		return false, nil
	}
	done := map[string]bool{}
	for _, s := range op.Steps {
		step := asObject(s)
		if step["status"] == "done" {
			done[stringField(step, "name")] = true
		}
	}
	if !done["helm-uninstall"] || !done["revoke-agent-store-credentials"] {
		return false, nil
	}
	root, err := tx.GetGatewayRoot(ctx, gw)
	if err != nil {
		return false, err
	}
	if root != nil && (root.GatewayClass != "shared" || root.OwnerUID != nil || root.DesiredStatus != "retired" || root.RetirementVersion == nil || int64(*root.RetirementVersion) != version || !sameInt(root.RetirementClaim["version"], version) || root.RetirementClaim["operationId"] != id || root.RetirementClaim["phase"] != "claimed") {
		return false, nil
	}
	rt, err := tx.GetFleetRegistry(ctx, gw)
	if err != nil || rt != nil {
		return false, err
	}
	assigned, err := tx.ListAssignments(ctx, gw)
	if err != nil || len(assigned) > 0 {
		return false, err
	}
	users, err := tx.ListUsersByGateway(ctx, gw)
	if err != nil || len(users) > 0 {
		return false, err
	}
	history, err := tx.ListGatewayOperations(ctx, gw)
	if err != nil {
		return false, err
	}
	for _, item := range history {
		if item.Kind == "add-gateway" && (item.Status != "succeeded" && item.Status != "failed" || item.CreatedAt >= op.CreatedAt) {
			return false, nil
		}
	}
	return true, nil
}
