package adminapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type allocationRequest struct {
	uid, lease, source, key, tier string
	generation, epoch             int
	refresh                       bool
	parkedID                      string
	parkedGen                     int
	artifact                      map[string]any
}

func (deps *ServerDeps) lookupSizing(ctx context.Context, uid string) (*string, error) {
	if deps.ReadSizingKey != nil {
		key, err := deps.ReadSizingKey(ctx, uid)
		if err != nil {
			return nil, err
		}
		return &key, nil
	}
	if deps.AccountMeta == nil {
		return nil, nil
	}
	if meta, ok := deps.AccountMeta.Get(uid); ok {
		key := ptrStringValue(meta.SizingKey)
		return &key, nil
	}
	return nil, nil
}

func (q allocationRequest) apply(ctx context.Context, deps *ServerDeps, dry bool) (map[string]any, error) {
	for range 3 {
		u, err := deps.Store.Users.Get(ctx, q.uid)
		if err != nil {
			return nil, err
		}
		if u == nil || u.ActivationLease == nil {
			return nil, leaseConflict("activation lease is missing")
		}
		key, err := deps.lookupSizing(ctx, q.uid)
		if err != nil {
			return nil, err
		}
		if key == nil || *key == "" {
			return nil, leaseConflict("current sizing no longer authorizes this allocation")
		}
		// Preparation may predate a profile change or a machine replacement.
		// Observe Compute outside the transaction, then fence the profile and
		// owner revision before committing a new lease target.
		var verifiedComputer map[string]any
		if u.Home.Computer != nil && !q.refresh && u.ActivationLease["status"] == "requested" && *key == q.key {
			profile, err := deps.Store.Config.GetSizingProfile(ctx, *key)
			if err != nil {
				return nil, err
			}
			verifiedComputer, _ = profile["computer"].(map[string]any)
			// A plan without a home disk leaves the retained computer unused.
			if verifiedComputer["runtime"] == "gce-vm" {
				if deps.VerifyHome == nil {
					return nil, leaseConflict("parked computer unavailable")
				}
				if err := deps.VerifyHome(ctx, *u, verifiedComputer); err != nil {
					return nil, homeRefusal(err, "parked computer unavailable")
				}
			}
		}
		var result map[string]any
		var directPayload map[string]any
		var directCreated bool
		var directSlug string
		var directRelease int
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "disposable-gateway.allocate", ReadOnly: dry}, func(tx *platformstate.Store) error {
			current, err := tx.Users.Get(ctx, q.uid)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != u.Revision {
				return errSizingChanged
			}
			if q.source == "" {
				result, directPayload, directCreated, directSlug, directRelease, err = q.allocateDirect(ctx, tx, deps, current, *key, deps.Now().UnixMilli(), dry)
				return err
			}
			result, err = q.allocate(ctx, tx, deps, current, *key, verifiedComputer, deps.Now().UnixMilli(), dry)
			return err
		})
		if !errors.Is(err, errSizingChanged) {
			if err == nil && !dry && directCreated && q.source == "" {
				gwID := asString(result["gatewayId"])
				if gwID != "" {
					deps.claimDirectWarmPodForAllocation(ctx, q.uid, gwID, q.lease, q.generation, directSlug, directRelease, directPayload, result)
				}
			}
			return result, err
		}
	}
	return nil, leaseConflict(errSizingChanged.Error())
}

func (q allocationRequest) allocate(ctx context.Context, tx *platformstate.Store, deps *ServerDeps, u *platformstate.PlatformUserRecord, key string, verifiedComputer map[string]any, now int64, dry bool) (map[string]any, error) {
	conflict := func(msg string) (map[string]any, error) { return nil, leaseConflict(msg) }
	result := func(outcome string, id any) map[string]any {
		return map[string]any{"uid": q.uid, "gatewayId": id, "outcome": outcome}
	}
	l := u.ActivationLease
	gen, ok := parseJSONNumberInt64(l["generation"])
	slug := ptrStringValue(u.Slug)
	if !ok || gen != int64(q.generation) || l["leaseId"] != q.lease || slug == "" || l["builderSlug"] != nil && l["builderSlug"] != slug || u.Gateway == nil || u.Fences.Migration != nil || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return conflict("isolated gateway demand changed")
	}
	profile, err := tx.Config.GetSizingProfile(ctx, key)
	if err != nil {
		return nil, err
	}
	tier := asString(profile["sizingTier"])
	if profile["isolation"] != "isolated" || !slices.Contains([]string{"s", "m", "l"}, tier) {
		return conflict("current user tier does not authorize an isolated allocation")
	}
	id, err := isolatedID(slug, q.tier, q.lease, q.generation)
	if err != nil {
		return nil, err
	}
	if l["status"] == "provisioning" && asString(l["targetGatewayId"]) != "" && !q.refresh {
		outcome := "allocated"
		if l["targetGatewayId"] != id {
			id = asString(l["targetGatewayId"])
			if q.parkedID != "" && q.parkedID != id {
				return conflict("resumed gateway changed")
			}
			outcome = "resumed"
		}
		existing, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, err
		}
		if existing == nil || outcome == "resumed" && (existing.LiveRelease == nil || (*existing.LiveRelease != existing.DesiredRelease && !archivedReleaseUpgrade(existing, u, q.lease, q.generation)) || ptrStringValue(existing.SizingProfile) != key) {
			return conflict("allocation release changed")
		}
		release, err := tx.Gateways.GetRelease(ctx, id, existing.DesiredRelease)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.GatewayClass == "isolated" && existing.DesiredStatus == "running" && existing.RetirementClaim == nil && ptrStringValue(existing.OwnerUID) == q.uid && ptrStringValue(existing.BuilderSlug) == slug && existing.Allocation != nil && existing.Allocation.Generation == q.generation && existing.Allocation.LeaseID == q.lease && release != nil && release.PayloadHash == helm.CanonicalFingerprint(release.Payload) && u.Gateway.GatewayID == q.source && key == q.key && tier == q.tier {
			return result(outcome, id), nil
		}
		return conflict("allocation changed before replay")
	}
	epoch, ok := parseJSONNumberInt64(l["sourceAssignmentEpoch"])
	if !ok || epoch != int64(q.epoch) || l["sourceGatewayId"] != q.source || l["targetGatewayId"] != nil || l["status"] != "requested" {
		return conflict("isolated gateway demand fence changed")
	}
	current := u.Gateway.GatewayID
	root, err := tx.Gateways.GetRoot(ctx, current)
	if err != nil {
		return nil, err
	}
	assignment, err := tx.Gateways.GetAssignment(ctx, current, q.uid)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" && root.DesiredStatus != "draining" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || assignment == nil || assignment.Slug != slug || assignment.State != "serving" || assignment.Epoch < 0 {
		return conflict("shared source is not settled")
	}
	fence := platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.lease, HasGeneration: true, Generation: &q.generation, Statuses: []string{"requested"}}
	next := leaseSnapshot(u)
	legacy := l["sizingKey"] == key && l["entitlementTier"] == nil && l["sizingTier"] == nil
	if legacy || current != q.source || assignment.Epoch != q.epoch || key != q.key || tier != q.tier {
		next["entitlementTier"], next["sizingTier"], next["sourceGatewayId"], next["sourceAssignmentEpoch"] = key, tier, current, assignment.Epoch
		if !dry {
			err = tx.Users.SetActivationLease(ctx, q.uid, next, fence)
		}
		return result("refreshed", nil), err
	}
	if l["entitlementTier"] != key || l["sizingTier"] != tier {
		return conflict("activation request sizing changed")
	}
	if q.refresh {
		return result("already-current", nil), nil
	}

	computer, _ := profile["computer"].(map[string]any)
	switch computer["runtime"] {
	case "gce-vm":
		migration := u.Home.HomeMigration
		proof, _ := migration["preparedFor"].(map[string]any)
		gen, ok := parseJSONNumberInt64(proof["generation"])
		if !ok || gen != int64(q.generation) || proof["leaseId"] != q.lease || proof["sizingKey"] != key || migration["phase"] != "complete" {
			return conflict("user home is not prepared for this lease")
		}
		parked, supersededPrewarms, upgradePayload, err := q.priorComputer(ctx, tx, u, root, now)
		if err != nil {
			return nil, err
		}
		if parked != nil {
			if c := u.Home.Computer; c != nil && c["gatewayId"] != parked.GatewayID {
				return conflict("retained computer has competing parked root")
			}
			id := parked.GatewayID
			rearmed, e := q.rearmRestore(ctx, tx, u, id)
			if e != nil {
				return nil, e
			}
			if !dry {
				for _, prewarm := range supersededPrewarms {
					if err := tx.Journal.PatchOperation(ctx, prewarm.ID, map[string]any{
						"status": "failed", "error": "requested placement supersedes background prewarm",
						"completedAt": now, "lastProgressAt": now,
						"output": map[string]any{"prewarmState": "superseded"}, "nextAttemptAt": platformstate.Clear,
					}, &platformstate.OperationFence{Revision: prewarm.Revision, Statuses: []string{"pending"}}); err != nil {
						return nil, err
					}
				}
				if rearmed != nil {
					if err := tx.Users.Patch(ctx, q.uid, map[string]any{"home": map[string]any{"homeArchive": rearmed}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
						return nil, err
					}
				}
				allocation := map[string]any{"leaseId": q.lease, "generation": q.generation, "claimedByUid": q.uid}
				if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"allocation": allocation, "desiredStatus": "running", "updatedAt": now, "updatedBy": "glm-controller-disposable-gateway"}, &platformstate.GatewayRootFence{Revision: parked.Revision, HasAllocGeneration: true, AllocationGeneration: &parked.Allocation.Generation}); err != nil {
					return nil, err
				}
				if upgradePayload != nil {
					note := "upgrade archived builder release on wake"
					if _, err := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
						GatewayID:             id,
						ExpectedLatestRelease: parked.LatestRelease,
						CreatedAt:             now,
						CreatedBy:             "glm-controller-disposable-gateway",
						SourceRelease:         parked.LiveRelease,
						Note:                  &note,
						Payload:               upgradePayload,
						PayloadHash:           helm.CanonicalFingerprint(upgradePayload),
						Activate:              true,
						UpdatedBy:             "glm-controller-disposable-gateway",
					}); err != nil {
						return nil, err
					}
				}
				next["status"], next["targetGatewayId"], next["provisionedAt"] = "provisioning", id, now
				if err := tx.Users.SetActivationLease(ctx, q.uid, next, fence); err != nil {
					return nil, err
				}
			}
			return result("resumed", id), nil
		}
	case "cluster":
		if q.parkedID != "" {
			return conflict("ephemeral allocation requires a fresh gateway")
		}
	default:
		return conflict("unknown isolated runtime")
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "gateway-vm", []string{"running", "pending"})
	if err != nil {
		return nil, err
	}
	if len(ops) > 0 {
		return conflict("owner VM operation is still active")
	}
	rearmed, err := q.rearmRestore(ctx, tx, u, id)
	if err != nil {
		return nil, err
	}
	if u.Home.Computer != nil {
		switch {
		case computer["runtime"] != "gce-vm":
			// A powered-off computer still owes its scheduler retirement, which
			// only its own next start can settle.
			if u.Fences.PendingNativeSchedulerRetirement != nil {
				return nil, ownedRefusal("scheduler-retirement-pending", "the retained computer must start once more before a plan without a home disk can be used")
			}
		case !reflect.DeepEqual(computer, verifiedComputer):
			return conflict("parked computer unavailable")
		default:
			if err := DetachedComputer(ctx, tx, u); errors.Is(err, errNotDetached) {
				return conflict("parked computer unavailable")
			} else if err != nil {
				return nil, err
			}
		}
		// Keep the old lease until the controller verifies the actual restored device.
		rearmed = nil
	}
	plan, err := deps.planIsolated(ctx, tx, q.uid, key, q.artifact, false)
	if err != nil {
		return nil, err
	}
	if !dry {
		if err := plan.create(ctx, tx, id, "glm-controller-disposable-gateway", q.lease, q.generation, now); err != nil {
			return nil, err
		}
		if rearmed != nil {
			if err := tx.Users.Patch(ctx, q.uid, map[string]any{"home": map[string]any{"homeArchive": rearmed}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
				return nil, err
			}
		}
		next["status"], next["targetGatewayId"], next["provisionedAt"] = "provisioning", id, now
		if err := tx.Users.SetActivationLease(ctx, q.uid, next, fence); err != nil {
			return nil, err
		}
	}
	return result("allocated", id), nil
}

func (q allocationRequest) resolveDirectPayload(ctx context.Context, tx *platformstate.Store, deps *ServerDeps) (map[string]any, error) {
	if q.artifact != nil {
		return q.artifact, nil
	}
	if deps != nil && deps.PlatformArtifact != nil {
		return deps.PlatformArtifact, nil
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
	if err != nil {
		return nil, err
	}
	for _, r := range roots {
		if r.DesiredStatus != "running" || r.LiveRelease == nil || *r.LiveRelease != r.DesiredRelease {
			continue
		}
		rel, err := tx.Gateways.GetRelease(ctx, r.GatewayID, r.DesiredRelease)
		if err != nil {
			return nil, err
		}
		if rel != nil && rel.PayloadHash == helm.CanonicalFingerprint(rel.Payload) {
			return rel.Payload, nil
		}
	}
	return nil, nil
}

// allocateDirect handles direct initial allocation onto an isolated "s" Builder
// gateway when a brand-new user has u.Gateway == nil and q.source == ""
// (skipping mounting on a shared gateway or running user-migration-v2).
func (q allocationRequest) allocateDirect(
	ctx context.Context,
	tx *platformstate.Store,
	deps *ServerDeps,
	u *platformstate.PlatformUserRecord,
	key string,
	now int64,
	dry bool,
) (map[string]any, map[string]any, bool, string, int, error) {
	conflict := func(msg string) (map[string]any, map[string]any, bool, string, int, error) {
		return nil, nil, false, "", 0, leaseConflict(msg)
	}
	res := func(outcome, id string) map[string]any {
		return map[string]any{"uid": q.uid, "gatewayId": id, "outcome": outcome, "direct": true}
	}
	l := u.ActivationLease
	gen, ok := parseJSONNumberInt64(l["generation"])
	slug := ptrStringValue(u.Slug)
	if !ok || gen != int64(q.generation) || l["leaseId"] != q.lease || slug == "" || (l["builderSlug"] != nil && l["builderSlug"] != slug) || !u.Admitted || u.Fences.Migration != nil || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() || (u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active") {
		return conflict("isolated gateway demand changed")
	}
	profile, err := tx.Config.GetSizingProfile(ctx, key)
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	tier := asString(profile["sizingTier"])
	computer, _ := profile["computer"].(map[string]any)
	if profile["isolation"] != "isolated" || tier != "s" || q.tier != "s" || computer["runtime"] != "cluster" {
		return conflict("direct initial isolated allocation requires an isolated tier s cluster profile")
	}
	id, err := isolatedID(slug, q.tier, q.lease, q.generation)
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	// Idempotent replay when already allocated directly to this gateway.
	if (l["status"] == "provisioning" || l["status"] == "active") && asString(l["targetGatewayId"]) == id && u.Gateway != nil && u.Gateway.GatewayID == id {
		existing, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, nil, false, "", 0, err
		}
		if existing == nil {
			return conflict("allocation changed before replay")
		}
		release, err := tx.Gateways.GetRelease(ctx, id, existing.DesiredRelease)
		if err != nil {
			return nil, nil, false, "", 0, err
		}
		if existing.GatewayClass == "isolated" && existing.DesiredStatus == "running" && existing.RetirementClaim == nil && ptrStringValue(existing.OwnerUID) == q.uid && ptrStringValue(existing.BuilderSlug) == slug && existing.Allocation != nil && existing.Allocation.ClaimedByUID == q.uid && existing.Allocation.Generation == q.generation && existing.Allocation.LeaseID == q.lease && release != nil && release.PayloadHash == helm.CanonicalFingerprint(release.Payload) && key == q.key && tier == q.tier {
			return res("allocated", id), release.Payload, l["status"] == "provisioning", slug, existing.DesiredRelease, nil
		}
		return conflict("allocation changed before replay")
	}
	if u.Gateway != nil {
		return conflict("user already has a gateway placement")
	}
	if l["sourceGatewayId"] != nil || l["targetGatewayId"] != nil || l["status"] != "requested" {
		return conflict("isolated gateway demand fence changed")
	}
	if key != q.key || (l["entitlementTier"] != nil && l["entitlementTier"] != key) || (l["sizingTier"] != nil && l["sizingTier"] != tier) {
		return conflict("activation request sizing changed")
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, q.uid)
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	if len(assignments) > 0 {
		return conflict("user already has placement authority")
	}
	owned, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: q.uid, GatewayClass: "isolated"})
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	for _, r := range owned {
		if r.DesiredStatus != "retired" {
			return conflict("user already has isolated gateway " + r.GatewayID)
		}
		rt, err := tx.FleetRegistry.Get(ctx, r.GatewayID)
		if err != nil {
			return nil, nil, false, "", 0, err
		}
		if rt != nil {
			return conflict("isolated gateway " + r.GatewayID + " is still retiring")
		}
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "", []string{"running", "pending"})
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	if len(ops) > 0 {
		return conflict("owner operation is still active")
	}
	payload, err := q.resolveDirectPayload(ctx, tx, deps)
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	if payload == nil {
		return conflict("isolated release payload unavailable")
	}
	profiles, _ := payload["profileImages"].(map[string]any)
	if profiles["isolated"] == nil && profiles["builder"] == nil {
		return conflict("isolated image missing from release")
	}
	shard := u.AgentStoreShardID
	if shard == nil && deps != nil && deps.SelectAdmissionCell != nil {
		selected, selErr := deps.SelectAdmissionCell(ctx, tx)
		if selErr != nil {
			return nil, nil, false, "", 0, selErr
		}
		shard = selected
	}
	plan := isolatedPlan{
		uid:      q.uid,
		slug:     slug,
		profile:  key,
		tier:     tier,
		payload:  payload,
		shard:    shard,
		revision: u.Revision,
	}
	if !dry {
		if err := plan.create(ctx, tx, id, "glm-controller-disposable-gateway", q.lease, q.generation, now); err != nil {
			return nil, nil, false, "", 0, err
		}
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			UID:       q.uid,
			Slug:      slug,
			GatewayID: id,
			State:     "serving",
			Source:    "onboarding",
			Epoch:     0,
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			return nil, nil, false, "", 0, err
		}
		userPatch := map[string]any{
			"gateway": map[string]any{
				"gatewayId":         id,
				"gatewayAssignedAt": now,
				"gatewayProfile":    "isolated",
				"controlUiEnabled":  true,
			},
		}
		if u.AgentStoreShardID == nil && shard != nil {
			userPatch["agentStoreShardId"] = *shard
		}
		if err := tx.Users.Patch(ctx, q.uid, userPatch, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			return nil, nil, false, "", 0, err
		}
		fence := platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.lease, HasGeneration: true, Generation: &q.generation, Statuses: []string{"requested"}}
		next := leaseSnapshot(u)
		next["status"], next["targetGatewayId"], next["provisionedAt"] = "provisioning", id, now
		if err := tx.Users.SetActivationLease(ctx, q.uid, next, fence); err != nil {
			return nil, nil, false, "", 0, err
		}
	}
	return res("allocated", id), payload, true, slug, 1, nil
}

func (deps *ServerDeps) claimDirectWarmPodForAllocation(ctx context.Context, uid, gwID, lease string, generation int, slug string, desiredRelease int, payload, result map[string]any) {
	if deps == nil || deps.SleepDriver == nil || deps.SleepDriver.Name() != sleepdriver.WarmPoolGCSDriverName || deps.SleepOrchestrator == nil {
		return
	}
	if desiredRelease <= 0 {
		desiredRelease = 1
	}
	if deps.ProvisionGatewayAuthSecret != nil {
		if err := deps.ProvisionGatewayAuthSecret(ctx, gwID, "octogee-gw-"+gwID); err != nil {
			if deps.Log != nil {
				deps.Log("[direct-allocate] failed to provision auth secret for " + gwID + ": " + err.Error())
			}
			result["warmClaimed"] = false
			return
		}
	}
	ownerCopy := uid
	slugCopy := slug
	root := platformstate.GatewayRoot{
		GatewayID:      gwID,
		DesiredRelease: desiredRelease,
		DesiredStatus:  "running",
		GatewayClass:   "isolated",
		OwnerUID:       &ownerCopy,
		BuilderSlug:    &slugCopy,
	}
	wakeRes, err := deps.SleepOrchestrator.ClaimDirectWarmPod(ctx, root, payload)
	if err != nil {
		if deps.Log != nil {
			deps.Log("[direct-allocate] warm pod claim deferred for " + gwID + ": " + err.Error())
		}
		result["warmClaimed"] = false
		return
	}
	result["warmClaimed"] = true
	result["origin"] = wakeRes.Origin
	if wakeRes.PodName != "" {
		result["podName"] = wakeRes.PodName
	}
	if deps.Store != nil && deps.Store.Pool() != nil {
		now := deps.Now().UnixMilli()
		txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "disposable-gateway.direct-warm-activate"}, func(tx *platformstate.Store) error {
			curRoot, err := tx.Gateways.GetRoot(ctx, gwID)
			if err != nil {
				return err
			}
			if curRoot == nil || curRoot.DesiredStatus != "running" || curRoot.RetirementClaim != nil {
				return nil
			}
			if curRoot.LiveRelease == nil && curRoot.DesiredRelease == desiredRelease {
				if err := tx.Gateways.PatchRoot(ctx, gwID, map[string]any{"liveRelease": desiredRelease}, &platformstate.GatewayRootFence{Revision: curRoot.Revision}); err != nil {
					return err
				}
			}
			curUser, err := tx.Users.Get(ctx, uid)
			if err != nil {
				return err
			}
			if curUser != nil && curUser.ActivationLease != nil && curUser.ActivationLease["status"] == "provisioning" && curUser.ActivationLease["targetGatewayId"] == gwID {
				next := leaseSnapshot(curUser)
				next["status"] = "active"
				next["activatedAt"] = now
				fence := platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &lease, HasGeneration: true, Generation: &generation, Statuses: []string{"provisioning"}}
				if err := tx.Users.SetActivationLease(ctx, uid, next, fence); err != nil {
					return err
				}
			}
			return nil
		})
		if txErr != nil {
			if deps.Log != nil {
				deps.Log("[direct-allocate] direct warm activation pending for " + gwID + ": " + txErr.Error())
			}
			result["activationPending"] = true
		}
	}
}

func handleAllocate(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		generation, validGen := parseJSONNumberInt64(body["generation"])
		epoch, validEpoch := parseJSONNumberInt64(body["sourceAssignmentEpoch"])
		field := func(k string) string { return strings.TrimSpace(asString(body[k])) }
		q := allocationRequest{uid: r.PathValue("uid"), lease: field("leaseId"), source: field("sourceGatewayId"), key: field("sizingKey"), tier: field("sizingTier"), generation: int(generation), epoch: int(epoch), refresh: body["refreshOnly"] == true}
		if raw := body["parkedGateway"]; raw != nil {
			parked, _ := raw.(map[string]any)
			g, ok := parseJSONNumberInt64(parked["generation"])
			q.parkedID = asString(parked["gatewayId"])
			q.parkedGen = int(g)
			if !ok || g < 1 || g >= generation || q.parkedID == "" || q.refresh {
				writeJSON(w, 400, map[string]any{"error": "expected prior parked gateway identity and generation"})
				return
			}
		}
		direct := q.source == ""
		if direct {
			if _, hasEpoch := body["sourceAssignmentEpoch"]; !hasEpoch {
				epoch, validEpoch = 0, true
			}
		}
		if err != nil || !validGen || generation < 1 || generation > 9007199254740991 || !validEpoch || epoch < 0 || epoch > 9007199254740991 || (direct && (q.tier != "s" || q.refresh || q.parkedID != "")) || q.lease == "" || q.key == "" || !slices.Contains([]string{"s", "m", "l"}, q.tier) || body["refreshOnly"] != nil && !q.refresh {
			writeJSON(w, 400, map[string]any{"error": "Expected leaseId, generation, sourceGatewayId, sourceAssignmentEpoch, sizingKey and sizingTier"})
			return
		}
		mutation := map[string]any{"kind": "allocate-isolated-gateway", "sizingKey": q.key, "sizingTier": q.tier, "sourceGatewayId": q.source, "sourceAssignmentEpoch": q.epoch, "refreshOnly": q.refresh}
		if raw, ok := body["sourceSha"]; ok {
			sha := asString(raw)
			if !sourceSHAPattern.MatchString(sha) {
				writeJSON(w, 400, map[string]any{"error": "expected immutable source SHA"})
				return
			}
			if deps.ReleaseAuthority == nil {
				writeJSON(w, 503, map[string]any{"error": "immutable build manifests unavailable"})
				return
			}
			release, err := deps.ReleaseAuthority.ResolveBySourceSHA(r.Context(), sha)
			if err != nil || release == nil || release.SourceSHA != sha || release.Artifact == nil || release.PayloadHash != helm.CanonicalFingerprint(release.Artifact) {
				writeJSON(w, 502, map[string]any{"error": "immutable build manifest unavailable"})
				return
			}
			q.artifact = release.Artifact
			mutation["sourceSha"] = sha
		}
		in := MutationInput{Req: r, What: "allocate isolated gateway", Why: "placement automation activates the user on an isolated gateway", Target: map[string]any{"uid": q.uid}, PreActionStatus: map[string]any{"leaseId": q.lease, "generation": q.generation, "status": "requested"}, Mutation: mutation}
		respondMutationOutcome(w, r, deps.Auditor, in, 200, func() (bool, int, any, error) { _, err := q.apply(r.Context(), deps, true); return false, 0, nil, err }, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := q.apply(r.Context(), deps, false)
			return out, MutationClassification{}, err
		})
	}
}

// UntouchedBackgroundPrewarm reports whether op is a pending background
// guest-release prewarm that has never started or mutated gateway state.
func UntouchedBackgroundPrewarm(op platformstate.OperationRecord, gatewayID string) bool {
	return op.Kind == "prewarm-gateway" && op.Status == "pending" &&
		(gatewayID == "" || ptrStringValue(op.GatewayID) == gatewayID) &&
		op.Input["mode"] == "guest-release" && op.Input["operatorMove"] == nil &&
		op.Input["leaseId"] == nil && op.Input["operatorReturn"] == nil &&
		op.StartedAt == nil && op.FirstStartedAt == nil && op.CompletedAt == nil &&
		op.CutoverCommittedAt == nil && op.SupersededBy == nil &&
		op.CancellationRequestedAt == nil && op.SchedulerHandoff == nil &&
		op.RolledBack == nil && len(op.Steps) == 0 && len(op.Output) == 0 && len(op.Progress) == 0
}

func archivedReleaseUpgrade(root *platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, lease string, generation int) bool {
	if root == nil || u == nil || root.LiveRelease == nil || *root.LiveRelease >= root.DesiredRelease || root.DesiredRelease != root.LatestRelease {
		return false
	}
	a := u.Home.HomeArchive
	if a == nil || a["gatewayId"] != root.GatewayID {
		return false
	}
	switch a["phase"] {
	case "archived":
		return true
	case "restoring":
		if a["targetGatewayId"] != root.GatewayID {
			return false
		}
		if a["leaseId"] == lease && rollbackNumber(a["generation"]) == int64(generation) {
			return true
		}
		return root.Allocation != nil && root.Allocation.LeaseID == lease && root.Allocation.Generation == generation &&
			rollbackNumber(a["generation"]) > 0 && rollbackNumber(a["generation"]) < int64(generation)
	case "restored":
		return a["targetGatewayId"] == root.GatewayID && a["leaseId"] == lease && rollbackNumber(a["generation"]) == int64(generation)
	default:
		return false
	}
}

func (q allocationRequest) priorComputer(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, source *platformstate.GatewayRoot, now int64) (*platformstate.GatewayRoot, []platformstate.OperationRecord, map[string]any, error) {
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: q.uid})
	if err != nil {
		return nil, nil, nil, err
	}
	matches := map[string]*platformstate.GatewayRoot{}
	for i := range roots {
		r := &roots[i]
		if r.DesiredStatus == "paused" && r.Allocation != nil && ptrStringValue(r.SizingProfile) == q.key {
			matches[r.GatewayID] = r
		}
	}
	parked, err := uniqueParkedComputer(ctx, tx, u, matches)
	if err != nil {
		return nil, nil, nil, err
	}
	if parked == nil {
		if q.parkedID != "" {
			return nil, nil, nil, leaseConflict("parked gateway no longer available")
		}
		return nil, nil, nil, nil
	}
	id, a := parked.GatewayID, parked.Allocation
	archived := (u.Home.HomeArchive["phase"] == "archived" || u.Home.HomeArchive["phase"] == "restoring") && u.Home.HomeArchive["gatewayId"] == id
	restoredUpgrade := u.Home.HomeArchive != nil && u.Home.HomeArchive["phase"] == "restored" &&
		u.Home.HomeArchive["gatewayId"] == id && u.Home.HomeArchive["targetGatewayId"] == id &&
		u.Home.HomeArchive["releaseProvenForActivation"] == nil &&
		u.Home.HomeArchive["leaseId"] == a.LeaseID && rollbackNumber(u.Home.HomeArchive["generation"]) == int64(a.Generation) &&
		parked.LiveRelease != nil && *parked.LiveRelease < parked.DesiredRelease && parked.DesiredRelease == parked.LatestRelease
	releaseOK := parked.LiveRelease != nil && (*parked.LiveRelease == parked.DesiredRelease || (archived || restoredUpgrade) && *parked.LiveRelease < parked.DesiredRelease && parked.DesiredRelease == parked.LatestRelease)
	if !ParkedCandidate(parked, u, q.uid) && !(archived && parked.RetirementClaim == nil && parked.RuntimeRestartFence == nil) || !u.Admitted || ptrStringValue(parked.BuilderSlug) != ptrStringValue(u.Slug) || ptrStringValue(parked.SizingTier) != q.tier || a.EphemeralHomeGiB != nil || a.Generation >= q.generation || q.parkedID != "" && (id != q.parkedID || q.parkedGen != a.Generation) || !releaseOK {
		return nil, nil, nil, leaseConflict("parked allocation changed")
	}
	f := u.Fences
	if u.Home.HomeDisk == nil || len(u.Home.HomeErasure) > 0 || f.ComputerRecovery != nil || f.RuntimeResetPending() || f.RestoreFence != nil {
		return nil, nil, nil, leaseConflict("parked home is fenced")
	}
	occupants, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "", []string{"pending", "running"})
	if err != nil {
		return nil, nil, nil, err
	}
	var supersededPrewarms []platformstate.OperationRecord
	for _, op := range ops {
		if UntouchedBackgroundPrewarm(op, id) {
			supersededPrewarms = append(supersededPrewarms, op)
			continue
		}
		return nil, nil, nil, leaseConflict("another operation holds this computer")
	}
	if len(occupants) != 0 {
		return nil, nil, nil, leaseConflict("another operation holds this computer")
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	live, err := tx.Gateways.GetRelease(ctx, id, *parked.LiveRelease)
	if err != nil {
		return nil, nil, nil, err
	}
	shared, err := tx.Gateways.GetRelease(ctx, q.source, *source.LiveRelease)
	if err != nil {
		return nil, nil, nil, err
	}
	if archived && live != nil && rt != nil && ptrStringValue(rt.Runtime) == "gce-vm" && rt.VM == nil && rt.VMInstance == nil && rt.VMSpec["desktop"] == u.Home.HomeArchive["desktop"] {
		if shared == nil {
			return nil, nil, nil, leaseConflict("shared source is not settled")
		}
		op, err := tx.Journal.GetOperation(ctx, asString(u.Home.HomeArchive["operationId"]))
		if err != nil {
			return nil, nil, nil, err
		}
		if op == nil || op.Kind != "gateway-vm" || op.Status != "succeeded" || op.Input["action"] != "archive" || op.Input["uid"] != q.uid || op.Output["zeroProvisionedDisks"] != true {
			return nil, nil, nil, leaseConflict("archive disposal unconfirmed")
		}
		if rt.Release != *parked.LiveRelease || vmhealth.BootRecoveryBlocked(rt) {
			return nil, nil, nil, leaseConflict("parked allocation changed")
		}
		required := shared.Payload
		if q.artifact != nil {
			required = q.artifact
		} else if shared.PayloadHash != helm.CanonicalFingerprint(shared.Payload) {
			return nil, nil, nil, leaseConflict("shared source is not settled")
		}
		if !SameGuestImages(required, required) {
			return nil, nil, nil, leaseConflict("isolated release identity unavailable")
		}
		desired := live
		if parked.DesiredRelease != *parked.LiveRelease {
			desired, err = tx.Gateways.GetRelease(ctx, id, parked.DesiredRelease)
			if err != nil {
				return nil, nil, nil, err
			}
			if desired == nil || desired.PayloadHash != helm.CanonicalFingerprint(desired.Payload) {
				return nil, nil, nil, leaseConflict("parked allocation changed")
			}
		} else if live.PayloadHash != helm.CanonicalFingerprint(live.Payload) {
			return nil, nil, nil, leaseConflict("parked allocation changed")
		}
		var upgrade map[string]any
		if !SameGuestImages(desired.Payload, required) {
			upgrade = required
		}
		if (upgrade != nil || parked.DesiredRelease != *parked.LiveRelease) && rt.Lifecycle != "serving" {
			return nil, nil, nil, leaseConflict("parked allocation changed")
		}
		return parked, supersededPrewarms, upgrade, nil
	}
	if restoredUpgrade {
		if shared == nil || live == nil || rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.Release != *parked.LiveRelease || rt.Lifecycle != "serving" || rt.VM == nil || rt.VMStopOnPark != nil || vmhealth.BootRecoveryBlocked(rt) || !rt.VMOwnedBy(q.uid, ptrStringValue(u.Slug)) || rt.VM["instanceId"] != u.Home.HomeArchive["restoredInstanceId"] {
			return nil, nil, nil, leaseConflict("parked allocation changed")
		}
		op, err := tx.Journal.GetOperation(ctx, asString(u.Home.HomeArchive["operationId"]))
		if err != nil {
			return nil, nil, nil, err
		}
		if op == nil || op.Kind != "gateway-vm" || op.Status != "succeeded" || op.Input["action"] != "archive" || op.Input["uid"] != q.uid || op.Output["zeroProvisionedDisks"] != true {
			return nil, nil, nil, leaseConflict("archive disposal unconfirmed")
		}
		required := shared.Payload
		if q.artifact != nil {
			required = q.artifact
		} else if shared.PayloadHash != helm.CanonicalFingerprint(shared.Payload) {
			return nil, nil, nil, leaseConflict("shared source is not settled")
		}
		if !SameGuestImages(required, required) {
			return nil, nil, nil, leaseConflict("isolated release identity unavailable")
		}
		desired, err := tx.Gateways.GetRelease(ctx, id, parked.DesiredRelease)
		if err != nil {
			return nil, nil, nil, err
		}
		if desired == nil || desired.PayloadHash != helm.CanonicalFingerprint(desired.Payload) {
			return nil, nil, nil, leaseConflict("parked allocation changed")
		}
		var upgrade map[string]any
		if !SameGuestImages(desired.Payload, required) {
			upgrade = required
		}
		return parked, supersededPrewarms, upgrade, nil
	}
	if live == nil || shared == nil || !CurrentBuilderHome(parked, rt, u) || rt.VMStopOnPark != nil || !rt.VMOwnedBy(q.uid, ptrStringValue(u.Slug)) {
		return nil, nil, nil, leaseConflict("parked guest has not verified its installed release")
	}
	if vmhealth.BootRecoveryBlocked(rt) || !GuestInstalled(*parked, rt, live.Payload, now) {
		ok, err := FrozenReturn(ctx, tx, parked, rt, u, now)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, leaseConflict("parked guest has not verified its installed release")
		}
	}
	required := shared.Payload
	if q.artifact != nil {
		required = q.artifact
	}
	if !SameGuestImages(live.Payload, required) {
		return nil, nil, nil, leaseConflict("the retained computer is waiting for its in-guest release")
	}
	return parked, supersededPrewarms, nil, nil
}
