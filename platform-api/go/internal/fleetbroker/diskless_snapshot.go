package fleetbroker

import (
	"context"
	"fmt"
	"slices"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

// A same-build return reuses the existing stores. Scope this authority to
// user-snapshot only, never to fresh store reservation or credential grants.
func disklessSnapshotAuthority(ctx context.Context, store FleetBrokerStore, b middleware.BoundTenant, uid, slug string, now int64) (recoveryObject, error) {
	var result recoveryObject
	err := store.ReadTransaction(ctx, "fleet-broker.diskless-snapshot", func(db FleetBrokerStore) error {
		tx, ok := db.(anchorStore)
		if !ok {
			return errAnchorDenied
		}
		s := anchorSession{bound: b, uid: uid, slug: slug, now: now}
		if err := s.load(ctx, tx); err != nil {
			return err
		}
		op, err := s.restoreClaim(ctx, tx)
		if err != nil {
			return err
		}
		u, a, in, out, f := s.user, s.assignment, op.Input, op.Output, op.RestoreAttempt
		if s.root.GatewayClass != "shared" || candidatePreparing(s.runtime) ||
			u.Gateway.GatewayID != b.GatewayID || a.State != "serving" || a.Slug != slug || a.Epoch < 1 ||
			u.Fences.Migration != nil || u.Fences.ComputerRecovery != nil ||
			u.Fences.RuntimeResetPending() || !sameRecoveryValue(f, u.Fences.RestoreFence) {
			return errAnchorDenied
		}
		rows, err := tx.allAssignments(ctx, uid)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].GatewayID != b.GatewayID || rows[0].Epoch != a.Epoch ||
			str(op.Origin) != "automatic" || in["source"] != "builder-activation-lease" || in["durableRecovery"] != true || in["durableRebuild"] != nil ||
			op.CutoverCommittedAt == nil || *op.StartedAt <= 0 || *op.CutoverCommittedAt < *op.StartedAt ||
			*op.CutoverCommittedAt > now || op.CompletedAt != nil || op.SupersededBy != nil ||
			op.SchedulerHandoff["migrationId"] != "mig-"+op.ID || op.SchedulerHandoff["stageAfterCutover"] != true {
			return errAnchorDenied
		}
		pin := asObject(f["targetRelease"])
		if out["disklessReturnVersion"] != "1" || out["phase"] != "dispatched" || out["targetPodUid"] != b.PodUID || out["targetPodName"] != b.PodName ||
			!sameRecoveryValue(out["targetRelease"], pin) || f["freshRuntimeStores"] != nil || f["freshPreflight"] != nil || f["expectedSystemConfigCommit"] != nil ||
			!gitCommitHexRe.MatchString(stringField(asObject(f["workspaceCommits"]), "workspace")) {
			return errAnchorDenied
		}
		source := stringField(in, "fromGatewayId")
		src, err := tx.GetGatewayRoot(ctx, source)
		if err != nil {
			return err
		}
		if src == nil || src.GatewayID != source || src.GatewayClass != "isolated" || src.LiveRelease == nil ||
			src.DesiredStatus != "paused" || src.UpdatedBy != op.ID || src.RetirementClaim != nil || src.RuntimeRestartFence != nil ||
			str(src.OwnerUID) != uid || str(src.BuilderSlug) != slug ||
			!sameRecoveryValue(out["writer"], src.EphemeralWriter) {
			return errAnchorDenied
		}
		writer := src.EphemeralWriter
		ex, node := asObject(writer["exclusion"]), asObject(writer["node"])
		at, ok := integer(ex["at"])
		if !ok || at <= 0 || at < src.CreatedAt || at > *op.CutoverCommittedAt ||
			stringField(writer, "podUid") == "" || stringField(writer, "podName") == "" ||
			!(ex["method"] == "terminal-pod" || ex["method"] == "compute-instance-gone" && stringField(node, "providerId") != "" && stringField(node, "instanceId") != "") {
			return errAnchorDenied
		}
		alloc, lease := src.Allocation, u.ActivationLease
		if alloc == nil || alloc.Kind != "disposable-builder" || alloc.EphemeralHomeGiB == nil || *alloc.EphemeralHomeGiB < 1 ||
			alloc.ClaimedByUID != uid || alloc.Generation < 1 || alloc.LeaseID == "" ||
			lease["targetGatewayId"] != source || lease["leaseId"] != alloc.LeaseID || !sameInt(lease["generation"], int64(alloc.Generation)) ||
			!slices.Contains([]string{"active", "activating", "returning"}, stringField(lease, "status")) ||
			lease["returnOperationId"] != nil && lease["returnOperationId"] != op.ID ||
			op.ID != fmt.Sprintf("builder-return-%s-g%d", source, alloc.Generation) {
			return errAnchorDenied
		}
		rel, err := tx.recoveryRelease(ctx, source, *src.LiveRelease)
		if err != nil {
			return err
		}
		if rel == nil || rel.GatewayID != source || rel.Release != *src.LiveRelease || artifactDigest(rel.Payload) != pin["payloadHash"] {
			return errAnchorDenied
		}
		scope := recoveryObject{
			"uid": uid, "slug": slug, "operationId": op.ID,
			"attemptId": fmt.Sprintf("%s-%d", op.ID, *op.StartedAt),
			"gatewayId": b.GatewayID, "fromGatewayId": source, "phase": "dispatched",
			"claimStartedAt": *op.StartedAt, "dispatchClaimStartedAt": *op.StartedAt,
			"assignmentEpoch": a.Epoch, "dispatchedAt": *op.CutoverCommittedAt,
		}
		for k, v := range scope {
			if !sameRecoveryValue(f[k], v) {
				return errAnchorDenied
			}
		}
		scope["migrationId"] = "mig-" + op.ID
		scope["workspaceCommits"] = f["workspaceCommits"]
		result = scope
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
