package adminapi

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type isolatedPlan struct {
	operator                                           bool
	retainedID, retainedRevision, instanceID, returnID string
	generation, epoch                                  int
	uid, slug, source, profile, tier                   string
	payload                                            map[string]any
	shard                                              *string
	revision                                           string
}

func isolatedID(slug, tier, lease string, generation int) (string, error) {
	if !slugPattern.MatchString(slug) || strings.Contains(slug, "--") || generation < 1 || lease == "" || tier != "s" && tier != "m" && tier != "l" {
		return "", errors.New("invalid isolated runtime identity")
	}
	hash := fnv.New32a()
	fmt.Fprintf(hash, "%s:%d:%s", slug, generation, lease)
	return fmt.Sprintf("%s-%s-%08x", strings.TrimRight(slug[:min(len(slug), 20)], "-"), tier, hash.Sum32()), nil
}
func isolatedProfile(ctx context.Context, tx *platformstate.Store, name string) (map[string]any, error) {
	cfg, err := tx.Config.GetOrchestrator(ctx)
	if err != nil {
		return nil, err
	}
	profiles := map[string]any{}
	if cfg != nil {
		profiles = cfg.SizingProfiles
	}
	valid := []string{}
	for k, v := range profiles {
		if profile, ok := v.(map[string]any); ok && profile["isolation"] == "isolated" {
			valid = append(valid, k)
		}
	}
	slices.Sort(valid)
	refuse := func(code, msg string) (map[string]any, error) {
		return nil, &HTTPRefusalError{Status: 400, Body: map[string]any{"code": code, "error": msg, "sizingProfiles": valid}}
	}
	if name == "" {
		return refuse("sizing-profile-invalid", "sizingProfile must name an isolated sizing profile")
	}
	p, _ := profiles[name].(map[string]any)
	if p == nil {
		return refuse("sizing-profile-unknown", "unknown sizing profile "+name)
	}
	if p["isolation"] != "isolated" {
		return refuse("sizing-profile-not-isolated", "sizing profile "+name+" is not an isolated profile")
	}
	computer, _ := p["computer"].(map[string]any)
	if computer["runtime"] != "cluster" && (computer["machineType"] == nil || computer["provisioningModel"] == nil || computer["bootDisk"] == nil) {
		return refuse("sizing-profile-no-vm", "sizing profile "+name+" has no VM machine type, provisioning model or boot disk")
	}
	return p, nil
}

func (p *isolatedPlan) reuseReturnedGuest(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) (bool, error) {
	if !ParkedCandidate(&root, u, p.uid) || root.DesiredStatus != "paused" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease ||
		!strings.HasPrefix(root.Allocation.LeaseID, "operator-") || root.Allocation.EphemeralHomeGiB != nil || root.Allocation.Generation < 1 ||
		ptrStringValue(root.SizingTier) != p.tier || ptrStringValue(root.SizingProfile) != p.profile || ptrStringValue(root.BuilderSlug) != p.slug {
		return false, nil
	}
	// Product can release management to cowboy once the owner settles
	// on Shared. Only this explicit operator request may reclaim the
	// verified return. commit restores the hold under the user revision.
	if !p.operator || !u.Admitted || u.OpenClaw.Status != "complete" ||
		(u.OpenClaw.ManagedBy != "operator" && u.OpenClaw.ManagedBy != "cowboy") || u.Gateway == nil || u.Home.HomeDisk == nil || u.Fences.PendingNativeSchedulerRetirement != nil ||
		len(u.Home.HomeErasure) != 0 || !migration.ActivationLeaseSettled(u.ActivationLease) {
		return false, nil
	}
	prior, err := tx.Journal.GetOperation(ctx, root.UpdatedBy)
	if err != nil {
		return false, err
	}
	if prior == nil || prior.Kind != "migrate-user" || prior.Status != "succeeded" || prior.CutoverCommittedAt == nil ||
		prior.CompletedAt == nil || prior.Origin == nil || *prior.Origin != "operator" || prior.CancellationRequestedAt != nil || prior.SupersededBy != nil ||
		prior.Input["userSlug"] != p.slug ||
		prior.SchedulerHandoffReleased == nil || !*prior.SchedulerHandoffReleased || prior.Input["uid"] != p.uid || prior.Input["fromGatewayId"] != root.GatewayID {
		return false, nil
	}
	park, _ := prior.Output["nativeSourcePark"].(map[string]any)
	if park["parked"] != "suspended" {
		return false, nil
	}
	empty, err := tx.Gateways.IsEmpty(ctx, root.GatewayID)
	if err != nil || !empty {
		return false, err
	}
	rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return false, err
	}
	if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.Release != root.DesiredRelease || rt.VM["status"] != "SUSPENDED" ||
		rt.VM["stopReason"] != "idle" || rt.VMInstance["ownerUid"] != p.uid || rt.VMHome["returnOperationId"] != nil ||
		rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMStopOnPark != nil || vmhealth.ReturnCheckpointBlocked(rt, prior) ||
		asString(rt.VM["instanceId"]) == "" || prior.Output["returnInstance"] != rt.VM["instanceId"] {
		return false, nil
	}
	p.retainedID, p.retainedRevision, p.returnID = root.GatewayID, root.Revision, prior.ID
	p.instanceID, p.generation = asString(rt.VM["instanceId"]), root.Allocation.Generation+1
	return true, nil
}

func (deps *ServerDeps) planIsolated(ctx context.Context, tx *platformstate.Store, uid, profile string, override map[string]any, operator bool) (isolatedPlan, error) {
	plan := isolatedPlan{uid: uid, profile: profile, operator: operator}
	policy, err := isolatedProfile(ctx, tx, profile)
	if err != nil {
		return plan, err
	}
	plan.tier = asString(policy["sizingTier"])
	u, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return plan, err
	}
	refuse := func(code, msg, id string) (isolatedPlan, error) {
		status := 409
		if code == "user-not-found" {
			status = 404
		}
		body := map[string]any{"uid": uid, "code": code, "error": msg}
		if id != "" {
			body["gatewayId"] = id
		}
		return plan, &HTTPRefusalError{Status: status, Body: body}
	}
	if u == nil {
		return refuse("user-not-found", "user not found", "")
	}
	plan.revision = u.Revision
	plan.slug = ptrStringValue(u.Slug)
	if plan.slug == "" {
		return refuse("user-not-provisioned", "user has no workspace yet", "")
	}
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return refuse("user-not-active", "user account is suspended or being deleted", "")
	}
	f := u.Fences
	if f.RestoreFence != nil || f.ComputerRecovery != nil || f.RuntimeResetPending() || f.Migration != nil {
		return refuse("user-recovery-unresolved", "user restore or source transfer is unresolved", "")
	}
	owned, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid, GatewayClass: "isolated"})
	if err != nil {
		return plan, err
	}
	for _, root := range owned {
		if root.DesiredStatus != "retired" {
			if operator && plan.retainedID == "" {
				accepted, err := plan.reuseReturnedGuest(ctx, tx, root, u)
				if err != nil {
					return plan, err
				}
				if accepted {
					continue
				}
			}
			msg := "user already has isolated gateway " + root.GatewayID
			if operator && u.Fences.PendingNativeSchedulerRetirement == nil {
				empty, err := tx.Gateways.IsEmpty(ctx, root.GatewayID)
				if err != nil {
					return plan, err
				}
				if empty {
					msg += `, which serves no one and cannot be reused by this request. If it stays that way, rebuild its VM from the home disk (the boot disk is lost): POST /api/admin/users/` + uid + `/vm/replace {"force":true,"acceptBootDataLoss":true}, then repeat this request`
				}
			}
			return refuse("user-has-isolated-gateway", msg, root.GatewayID)
		}
		rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return plan, err
		}
		if rt != nil && !expiredRebuildLeftover(root, rt) {
			return refuse("isolated-gateway-retiring", "isolated gateway "+root.GatewayID+" is still retiring", root.GatewayID)
		}
	}
	if u.Gateway != nil {
		plan.source = u.Gateway.GatewayID
	}
	id := plan.source
	if id == "" {
		return refuse("user-not-on-shared-gateway", "user is not on a shared gateway", "")
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return plan, err
	}
	if root == nil || root.GatewayClass != "shared" {
		return refuse("user-not-on-shared-gateway", "user is not on a shared gateway", id)
	}
	plan.shard = root.AgentStoreShardID
	if u.AgentStoreShardID != nil {
		if root.AgentStoreShardID != nil && effectiveShard(u.AgentStoreShardID) != effectiveShard(root.AgentStoreShardID) {
			return refuse("cross-cell-agent-store-mismatch", "user and source gateway are in different agent store cells", id)
		}
		plan.shard = u.AgentStoreShardID
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
	if err != nil {
		return plan, err
	}
	if len(ops) > 0 {
		return plan, &HTTPRefusalError{Status: 409, Body: map[string]any{"code": "user-migration-in-flight", "error": "a migration for this user is already pending or running", "uid": uid, "operationId": ops[0].ID}}
	}
	a, err := tx.Gateways.GetAssignment(ctx, id, uid)
	if err != nil {
		return plan, err
	}
	if a == nil || a.State != "serving" || a.Slug != plan.slug {
		return refuse("user-assignment-unsettled", "user roster must settle first", id)
	}
	if root.DesiredStatus != "running" && root.DesiredStatus != "draining" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		return refuse("source-gateway-rolling", "shared gateway "+id+" is between releases", id)
	}
	rel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return plan, err
	}
	if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return refuse("source-release-unreadable", "shared gateway release is unreadable", id)
	}
	plan.payload = rel.Payload
	if override != nil {
		plan.payload = override
	}
	profiles, _ := plan.payload["profileImages"].(map[string]any)
	if profiles["isolated"] == nil && profiles["builder"] == nil {
		return refuse("source-release-unreadable", "isolated image missing from release", id)
	}
	computer, _ := policy["computer"].(map[string]any)
	h := u.Home
	if operator && computer["runtime"] == "cluster" && computer["homeStorage"] == "emptyDir" {
		if !u.Admitted || u.OpenClaw.Status != "complete" || u.Fences.PendingNativeSchedulerRetirement != nil || !migration.ActivationLeaseSettled(u.ActivationLease) {
			return refuse("isolated-owner-busy", "operator home requires a settled owner and no active lease", id)
		}
	}
	// A pending operator move reserves the Shared source until first boot.
	// Reject unsupported detached homes before the queue can be blocked.
	if operator && plan.retainedID == "" && computer["runtime"] == "gce-vm" && h.Computer != nil {
		if h.HomeMigration != nil || !migration.ActivationLeaseSettled(u.ActivationLease) ||
			DetachedOperatorComputer(ctx, tx, u) != nil {
			return refuse("operator-home-unavailable", "parked computer requires storage or recovery reconciliation", "")
		}
		plan.epoch = a.Epoch
	}
	if deps.CheckFreshBuilderRelease != nil && computer["runtime"] == "gce-vm" && plan.retainedID == "" && h.HomeDisk == nil && h.HomeArchive == nil && h.Computer == nil && h.HomeCheckpoint == nil {
		if err := deps.CheckFreshBuilderRelease(plan.payload); err != nil {
			return refuse("fresh-builder-image-mismatch", err.Error(), id)
		}
	}
	if plan.retainedID != "" {
		active, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
		if err != nil {
			return plan, err
		}
		if len(active) > 0 || !SameGuestImages(plan.payload, plan.payload) || a.Epoch < 0 || root.DesiredStatus != "running" {
			return refuse("retained-guest-unavailable", "retained guest has unresolved work or release identity", plan.retainedID)
		}
		plan.epoch = a.Epoch
	}
	return plan, nil
}

func (p isolatedPlan) create(ctx context.Context, tx *platformstate.Store, id, actor, lease string, generation int, now int64) error {
	allocation := map[string]any{"leaseId": lease, "generation": generation, "claimedByUid": p.uid}
	profile, err := tx.Config.GetSizingProfile(ctx, p.profile)
	if err != nil {
		return err
	}
	computer, _ := profile["computer"].(map[string]any)
	// Operator-created homes use their own ReadWriteOncePod PVC, including
	// Starter. Only an automatic placement lease has writer-loss recovery.
	if !p.operator && computer["runtime"] == "cluster" && computer["homeStorage"] == "emptyDir" {
		size, ok := parseJSONNumberInt64(computer["homeSizeGiB"])
		if !ok || size <= 0 || size > 6 {
			return leaseConflict("invalid ephemeral home capacity")
		}
		allocation["ephemeralHomeGiB"] = size
	}
	root := map[string]any{
		"gatewayId": id, "createdBy": actor, "updatedBy": actor, "createdAt": now, "updatedAt": now, "configSchemaVersion": 1,
		"desiredRelease": 1, "latestRelease": 1, "desiredStatus": "running", "gatewayClass": "isolated", "imageProfile": "isolated",
		"ownerUid": p.uid, "builderSlug": p.slug, "sizingTier": p.tier, "sizingProfile": p.profile,
		"serviceAccountName": "octogee-gw-" + id, "serviceAccount": map[string]any{"create": true},
		"builderAccess": map[string]any{"controlUiEnabled": true, "controlIdentity": "per-user", "kubeApiServerEgressCidrs": []string{}, "reason": "disposable-builder-runtime"},
		"allocation":    allocation,
	}
	if p.shard != nil {
		root["agentStoreShardId"] = *p.shard
	}
	if err := tx.Gateways.CreateRoot(ctx, root); err != nil {
		return err
	}
	if err := tx.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: now, CreatedBy: actor, Payload: p.payload, PayloadHash: helm.CanonicalFingerprint(p.payload)}); err != nil {
		return err
	}
	return nil
}

func (p isolatedPlan) commit(ctx context.Context, tx *platformstate.Store, actor, lease string, now int64) (map[string]any, error) {
	id, err := isolatedID(p.slug, p.tier, lease, 1)
	if err != nil {
		return nil, err
	}
	input := map[string]any{"uid": p.uid, "userSlug": p.slug, "fromGatewayId": p.source, "source": "operator-isolated-gateway"}
	operation := platformstate.MintOperationID()
	if p.retainedID != "" {
		id = p.retainedID
		generation := p.generation - 1
		allocation := map[string]any{"leaseId": lease, "generation": p.generation, "claimedByUid": p.uid}
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"allocation": allocation, "updatedBy": actor, "updatedAt": now}, &platformstate.GatewayRootFence{Revision: p.retainedRevision, DesiredStatuses: []string{"paused"}, HasAllocGeneration: true, AllocationGeneration: &generation}); err != nil {
			return nil, err
		}
		warmID := "prepare-" + operation
		warm := map[string]any{"uid": p.uid, "gatewayId": id, "mode": "guest-release", "generation": p.generation, "payload": p.payload, "operatorMove": operation, "operatorReturn": p.returnID, "instanceId": p.instanceID, "fromGatewayId": p.source, "sourceAssignmentEpoch": p.epoch, "leaseId": lease}
		if err := tx.Journal.CreateOperation(ctx, map[string]any{"id": warmID, "kind": "prewarm-gateway", "status": "pending", "createdBy": actor, "createdAt": now, "input": warm, "inputUid": p.uid, "gatewayId": id, "steps": []any{}}); err != nil {
			return nil, err
		}
		input["awaitGuestRelease"] = warmID
		input["sourceAssignmentEpoch"] = p.epoch
		now++
	} else if err := p.create(ctx, tx, id, actor, lease, 1, now); err != nil {
		return nil, err
	}
	if err := tx.Users.Patch(ctx, p.uid, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}}, &platformstate.UserFence{Revision: p.revision}); err != nil {
		return nil, err
	}
	input["toGatewayId"] = id
	err = tx.Journal.CreateOperation(ctx, map[string]any{"id": operation,
		"kind": "migrate-user", "status": "pending", "createdBy": actor, "createdAt": now, "steps": []any{}, "gatewayId": id, "inputUid": p.uid,
		"input": input,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"uid": p.uid, "gatewayId": id, "operationId": operation, "sizingProfile": p.profile, "fromGatewayId": p.source, "managedBy": "operator"}, nil
}
func handleOperatorIsolated(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, 400, errInvalidRequest, err.Error())
			return
		}
		uid, profile := r.PathValue("uid"), asString(body["sizingProfile"])
		var override map[string]any
		mutation := map[string]any{"kind": "move-to-isolated-gateway", "uid": uid, "sizingProfile": profile}
		if raw, ok := body["sourceSha"]; ok {
			sha := asString(raw)
			if !sourceSHAPattern.MatchString(sha) {
				writeJSON(w, 400, map[string]any{"error": "sourceSha must be an exact 40-character lowercase SHA"})
				return
			}
			if deps.ReleaseAuthority == nil {
				writeJSON(w, 503, map[string]any{"error": "immutable build manifests are unavailable"})
				return
			}
			resolved, err := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sha)
			if err != nil || resolved == nil || resolved.SourceSHA != sha || resolved.Artifact == nil || resolved.PayloadHash != helm.CanonicalFingerprint(resolved.Artifact) {
				writeJSON(w, 502, map[string]any{"error": "immutable build manifest unavailable"})
				return
			}
			override = resolved.Artifact
			mutation["sourceSha"] = sha
		}
		plan, err := deps.planIsolated(ctx, deps.Store, uid, profile, override, true)
		if err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, err.Error())
			}
			return
		}
		mutation["fromGatewayId"] = plan.source
		in := MutationInput{Req: r, What: "move user to an isolated gateway", Why: adminFleetRequestReason, IdempotencyScope: "give user an isolated gateway", Target: map[string]any{"uid": uid}, PreActionStatus: map[string]any{"gatewayId": plan.source}, Mutation: mutation}
		actor, _ := ActorFromRequest(r)
		lease := "operator-" + newUUIDLike()
		respondMutationOutcome(w, r, deps.Auditor, in, 202, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			var result map[string]any
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.giveIsolatedGateway"}, func(tx *platformstate.Store) error {
				current, err := deps.planIsolated(ctx, tx, uid, profile, override, true)
				if err != nil {
					return err
				}
				if current.revision != plan.revision || current.retainedID != plan.retainedID || current.returnID != plan.returnID || current.retainedRevision != plan.retainedRevision || current.instanceID != plan.instanceID || current.epoch != plan.epoch || current.source != plan.source || current.slug != plan.slug || current.tier != plan.tier || helm.CanonicalFingerprint(current.payload) != helm.CanonicalFingerprint(plan.payload) {
					return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": "placement changed during allocation"}}
				}
				result, err = current.commit(ctx, tx, actor.UID, lease, deps.Now().UnixMilli())
				return err
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return result, MutationClassification{Outcome: "completed"}, nil
		})
	}
}
