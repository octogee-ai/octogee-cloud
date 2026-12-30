package adminapi

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

const rebuildSource = "operator-durable-rebuild"

var releaseVersion = regexp.MustCompile(`^[a-f0-9]{7,40}-oc(\d{4}\.\d+\.\d+(?:-[A-Za-z0-9.]+)?)(?:@|$)`)
var hashPattern = regexp.MustCompile("^[a-f0-9]{64}$")
var sizingPattern = regexp.MustCompile("^[a-z0-9_-]{1,64}$")

func PayloadOpenClawVersion(payload map[string]any) string {
	if m := releaseVersion.FindStringSubmatch(asString(payload["imageTag"])); len(m) > 1 {
		return m[1]
	}
	if iso := isolatedImage(payload); iso != nil {
		if m := releaseVersion.FindStringSubmatch(asString(iso["imageTag"])); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

func rebuildRefusal(status int, message string) error {
	return &HTTPRefusalError{Status: status, Body: map[string]any{"error": message}}
}
func rebuildConflict(message string) error { return rebuildRefusal(409, message) }

type rebuildOwner struct {
	user       *platformstate.PlatformUserRecord
	source     *platformstate.GatewayRoot
	runtime    *platformstate.FleetRegistryRecord
	assignment platformstate.GatewayAssignment
	release    *platformstate.GatewayRelease
}

func readRebuildOwner(ctx context.Context, tx *platformstate.Store, uid string, active bool, now int64) (rebuildOwner, error) {
	var out rebuildOwner
	refuse := rebuildConflict("The rebuild owner has no unique serving assignment")
	u, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return out, err
	}
	if u == nil || ptrStringValue(u.Slug) == "" || u.Gateway == nil || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || !AccountAllowsInteractiveAccess(u) || u.Fences.RestoreFence != nil || u.Fences.RuntimeResetPending() || u.Fences.ComputerRecovery != nil || u.Fences.Migration != nil {
		return out, refuse
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return out, err
	}
	for _, a := range assignments {
		if a.State != "serving" {
			continue
		}
		if out.assignment.GatewayID != "" || a.GatewayID != u.Gateway.GatewayID || a.Slug != *u.Slug || a.SharedSurgeForwardRecovery != nil {
			return out, refuse
		}
		out.assignment = a
	}
	if out.assignment.GatewayID == "" {
		return out, refuse
	}
	id := out.assignment.GatewayID
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return out, err
	}
	if root == nil || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return out, rebuildConflict("Source gateway changed before destination preparation")
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return out, err
	}
	if rt == nil || rt.Release != root.DesiredRelease {
		return out, rebuildConflict("Source release is unavailable")
	}
	out.user, out.source, out.runtime = u, root, rt
	if !active {
		return out, nil
	}
	a := root.Allocation
	if a == nil || ptrStringValue(root.BuilderSlug) != *u.Slug || !leaseOwned(u, root, &out.assignment, a.LeaseID, a.Generation) || u.ActivationLease["returnOperationId"] != nil || u.ActivationLease["returnRequestedAt"] != nil {
		return out, rebuildRefusal(403, "An active owned Builder is required")
	}
	rel, err := tx.Gateways.GetRelease(ctx, id, *root.LiveRelease)
	if err != nil {
		return out, err
	}
	if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) || rt.Lifecycle != "serving" || !GuestInstalled(*root, rt, rel.Payload, now) {
		return out, rebuildConflict("The running Builder release is unavailable")
	}
	out.release = rel
	return out, nil
}

func handleOwnerRebuildSource(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 401, map[string]any{"error": "Unauthenticated"})
			return
		}
		ctx := r.Context()
		var owner rebuildOwner
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "owner.rebuild.source"}, func(tx *platformstate.Store) error {
			var err error
			owner, err = readRebuildOwner(ctx, tx, actor.UID, true, deps.Now().UnixMilli())
			return err
		})
		if err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, err.Error())
			}
			return
		}
		var version any
		if m := releaseVersion.FindStringSubmatch(asString(owner.release.Payload["imageTag"])); len(m) > 1 {
			version = m[1]
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]any{"sourceGatewayId": owner.assignment.GatewayID, "sourceAssignmentEpoch": owner.assignment.Epoch, "running": map[string]any{"payloadHash": owner.release.PayloadHash, "openclawSourceSha": owner.release.Payload["openclawSourceSha"], "openclawVersion": version}})
	}
}

func (o rebuildOwner) sourceIdentity(ctx context.Context, tx *platformstate.Store, now int64) (map[string]any, error) {
	root, rt, u, a := o.source, o.runtime, o.user, o.assignment
	h, l := u.Home, u.ActivationLease
	if root.GatewayClass == "isolated" {
		fail := rebuildConflict("A running persistent Builder VM with settled home custody is required")
		if root.Allocation == nil || root.Allocation.EphemeralHomeGiB != nil || ptrStringValue(root.OwnerUID) != u.UID || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VM["status"] != "RUNNING" || asString(rt.VM["instanceId"]) == "" || h.HomeArchive != nil || h.HomeStorage != nil || len(h.HomeErasure) > 0 {
			return nil, fail
		}
		// The worker checks both allocations, even for a parked or failed
		// lease. Reject a stale lease before preparing or confirming a VM.
		if len(l) > 0 {
			gen, valid := parseJSONNumberInt64(l["generation"])
			alloc := root.Allocation
			if !valid || l["leaseId"] != alloc.LeaseID || gen != int64(alloc.Generation) || l["returnOperationId"] != nil || l["returnRequestedAt"] != nil {
				return nil, fail
			}
			if l["status"] != "parked" && l["status"] != "failed" && !leaseOwned(u, root, &a, alloc.LeaseID, alloc.Generation) {
				return nil, fail
			}
		}
		if marker := h.HomeMigration; marker != nil {
			prepared, _ := marker["preparedFor"].(map[string]any)
			gen, _ := parseJSONNumberInt64(prepared["generation"])
			if len(marker) != 2 || marker["phase"] != "complete" || l["status"] != "active" || prepared["leaseId"] != root.Allocation.LeaseID || gen != int64(root.Allocation.Generation) || asString(h.HomeDisk["id"]) == "" {
				return nil, fail
			}
		}
		return map[string]any{"sourceInstanceId": rt.VM["instanceId"]}, nil
	}
	fail := rebuildConflict("The Shared source has no acknowledged owner-specific durable configuration revision")
	if !sharedMember(root) || !ReadyForPlacement(root, rt, now) || ptrStringValue(rt.Runtime) != "cluster" || a.UpdatedByOperationID == nil || h.HomeDisk != nil || h.Computer != nil || h.HomeArchive != nil || h.HomeStorage != nil || h.HomeMigration != nil || len(h.HomeErasure) > 0 || l["status"] != "parked" && l["status"] != "requested" && l["status"] != "provisioning" {
		return nil, fail
	}
	pods, _ := rt.Kubernetes["pods"].([]any)
	if len(pods) != 1 {
		return nil, fail
	}
	pod, _ := pods[0].(map[string]any)
	if asString(pod["uid"]) == "" {
		return nil, fail
	}
	prior, err := tx.Journal.GetOperation(ctx, *a.UpdatedByOperationID)
	if err != nil {
		return nil, err
	}
	if prior == nil || prior.Kind != "migrate-user" || prior.Status != "succeeded" || prior.Input["durableRecovery"] != true || prior.Input["uid"] != u.UID || prior.Input["userSlug"] != a.Slug || prior.Input["toGatewayId"] != a.GatewayID {
		return nil, fail
	}
	restore := prior.RestoreAttempt
	epoch, ok := parseJSONNumberInt64(restore["assignmentEpoch"])
	commit := asString(restore["expectedSystemConfigCommit"])
	if commit == "" {
		checkpoint, _ := restore["sourceConfigCheckpoint"].(map[string]any)
		commit = asString(checkpoint["commit"])
	}
	if restore["phase"] != "acknowledged" || !ok || epoch != int64(a.Epoch) || !sourceSHAPattern.MatchString(commit) {
		return nil, fail
	}
	return map[string]any{"sourcePodUid": pod["uid"], "sourceConfigRevision": commit}, nil
}

func resolveRebuildRelease(ctx context.Context, deps *ServerDeps, body map[string]any) (*ResolvedGatewayRelease, error) {
	sha, digest := asString(body["sourceSha"]), asString(body["manifestDigest"])
	if !sourceSHAPattern.MatchString(sha) || !digestPattern.MatchString(digest) {
		return nil, rebuildRefusal(400, "An exact source assignment and immutable release are required")
	}
	if deps.ReleaseAuthority == nil {
		return nil, rebuildRefusal(503, "Immutable release authority unavailable")
	}
	build, err := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sha)
	if err != nil || build == nil || build.SourceSHA != sha || build.ManifestDigest != digest || build.OpenClawUpstreamRef == "" || build.OpenClawSourceSHA != build.Artifact["openclawSourceSha"] || !SameGuestImages(build.Artifact, build.Artifact) || build.PayloadHash != helm.CanonicalFingerprint(build.Artifact) {
		return nil, rebuildConflict("The target release manifest or upstream provenance cannot be verified")
	}
	return build, nil
}

type rebuildPreparation struct {
	wake                                    *wakeRequest
	uid, actor, source, sourceHash, profile string
	expected                                *int
	owner, environment                      bool
	release                                 *ResolvedGatewayRelease
}

func parseRebuildPreparation(r *http.Request, body map[string]any, owner, environment bool) (rebuildPreparation, error) {
	actor, ok := ActorFromRequest(r)
	q := rebuildPreparation{uid: r.PathValue("uid"), actor: actor.UID, owner: owner, environment: environment}
	if owner {
		q.uid = actor.UID
	}
	failure := rebuildRefusal(400, "An exact owner, source assignment and immutable release are required")
	if !ok || q.actor == "" || q.uid == "" || len(q.uid) > 128 || strings.Contains(q.uid, "/") {
		return q, failure
	}
	fields := 2
	if _, key := body["sourceGatewayId"]; key {
		q.source = asString(body["sourceGatewayId"])
		n, valid := parseJSONNumberInt64(body["sourceAssignmentEpoch"])
		if !isValidGatewayID(q.source) || !valid || n < 0 || n > 9007199254740991 {
			return q, failure
		}
		epoch := int(n)
		q.expected = &epoch
		fields += 2
	}
	if owner || environment {
		q.sourceHash = asString(body["sourcePayloadHash"])
		if q.expected == nil || !hashPattern.MatchString(q.sourceHash) {
			return q, failure
		}
		fields++
	} else if p, key := body["sizingProfile"]; key {
		q.profile = asString(p)
		if !sizingPattern.MatchString(q.profile) {
			return q, failure
		}
		fields++
	}
	if len(body) != fields {
		return q, failure
	}
	return q, nil
}

func (q rebuildPreparation) prepare(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	o, err := readRebuildOwner(ctx, tx, q.uid, q.owner || q.environment, now)
	if err != nil {
		return nil, err
	}
	if q.environment {
		pinned, err := HasDurableSelection(ctx, tx, q.uid)
		if err != nil {
			return nil, err
		}
		if pinned {
			return nil, rebuildConflict("Builder has an accepted durable release selection")
		}
	}
	a, u, root := o.assignment, o.user, o.source
	if err := q.wake.validate(ctx, tx, u); err != nil {
		return nil, err
	}
	if q.wake != nil && root.GatewayClass != "shared" {
		return nil, rebuildConflict("Pinned wake requires an acknowledged Shared source")
	}
	if q.expected != nil && (a.GatewayID != q.source || *q.expected != a.Epoch) || q.sourceHash != "" && (o.release == nil || o.release.PayloadHash != q.sourceHash) {
		return nil, rebuildConflict("The source assignment or active release has changed")
	}
	if _, err := o.sourceIdentity(ctx, tx, now); err != nil {
		return nil, err
	}
	profile := q.profile
	if root.GatewayClass == "isolated" {
		profile = ptrStringValue(root.SizingProfile)
	}
	policy, err := isolatedProfile(ctx, tx, profile)
	if err != nil {
		return nil, err
	}
	tier := asString(policy["sizingTier"])
	computer, _ := policy["computer"].(map[string]any)
	if computer["runtime"] != "gce-vm" {
		return nil, rebuildConflict("No supported destination sizing profile is available")
	}
	l := u.ActivationLease
	identity := []any{q.uid, a.GatewayID, a.Epoch, q.release.ManifestDigest, profile}
	if q.environment {
		identity = append(identity, q.sourceHash, "environment-builder")
	}
	identity = append(identity, l["leaseId"], l["generation"])
	candidate := "operator-rebuild-" + helm.CanonicalFingerprint(identity)
	lease, gen := candidate, 1
	if len(l) > 0 {
		n, ok := parseJSONNumberInt64(l["generation"])
		lease = asString(l["leaseId"])
		if !ok || n < 1 || n > 9007199254740991 || lease == "" {
			return nil, rebuildConflict("Invalid owner lease")
		}
		gen = int(n)
	}
	id, err := isolatedID(a.Slug, tier, candidate, gen)
	if err != nil {
		return nil, err
	}
	if id == a.GatewayID {
		return nil, rebuildConflict("The rebuild destination collides with the source")
	}
	reply := map[string]any{"status": "preparing", "toGatewayId": id, "sourceAssignmentEpoch": a.Epoch}
	existing, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	target := map[string]any{"release": 1, "openclawSourceSha": q.release.OpenClawSourceSHA, "payloadHash": q.release.PayloadHash}
	marker := map[string]any{"phase": "preparing", "uid": q.uid, "sourceGatewayId": a.GatewayID, "sourceAssignmentEpoch": a.Epoch, "targetRelease": target}
	if existing != nil {
		rel, err := tx.Gateways.GetRelease(ctx, id, 1)
		if err != nil {
			return nil, err
		}
		if !ParkedCandidate(existing, u, q.uid) || existing.Allocation.LeaseID != lease || existing.Allocation.Generation != gen || existing.DesiredStatus != "running" || existing.DesiredRelease != 1 || existing.CreatedAt <= now-1800000 || rel == nil || rel.PayloadHash != q.release.PayloadHash || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) || rt == nil {
			reason := ""
			if claimID := asString(existing.RetirementClaim["operationId"]); claimID != "" {
				retired, err := tx.Journal.GetOperation(ctx, claimID)
				if err != nil {
					return nil, err
				}
				if retired != nil && ptrStringValue(retired.CreatedBy) == ExpiredRebuildPreparationActor && asString(retired.Input["reason"]) != "" {
					reason = ": " + asString(retired.Input["reason"])
				}
			}
			return nil, rebuildConflict("The recorded destination is expired or no longer matches this preparation" + reason)
		}
		prior, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
		if helm.CanonicalFingerprint(fields(prior, "phase", "uid", "sourceGatewayId", "sourceAssignmentEpoch", "targetRelease")) != helm.CanonicalFingerprint(marker) {
			return nil, rebuildConflict("The prepared destination changed custody")
		}
		return reply, nil
	}
	if rt != nil {
		return nil, rebuildConflict("Orphaned destination runtime custody blocks preparation")
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "migrate-user", []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	if len(active) > 0 {
		return nil, rebuildConflict("The owner already has an active migration")
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: q.uid})
	if err != nil {
		return nil, err
	}
	for _, other := range roots {
		if other.GatewayID == a.GatewayID || other.DesiredStatus == "retired" {
			continue
		}
		runtime, err := tx.FleetRegistry.Get(ctx, other.GatewayID)
		if err != nil {
			return nil, err
		}
		if runtime != nil && runtime.VMHome["durableRebuildCandidate"] != nil {
			return nil, rebuildConflict("Another prepared destination exists")
		}
	}
	shard := u.AgentStoreShardID
	if shard == nil {
		shard = root.AgentStoreShardID
	}
	if effectiveShard(shard) != effectiveShard(root.AgentStoreShardID) {
		return nil, rebuildConflict("Agent store cell changed")
	}
	if dry {
		return reply, nil
	}
	plan := isolatedPlan{uid: q.uid, slug: a.Slug, profile: profile, tier: tier, shard: shard, payload: q.release.Artifact}
	if err := plan.create(ctx, tx, id, q.actor, lease, gen, now); err != nil {
		return nil, err
	}
	initial := map[string]any{"gatewayId": id, "runtime": "gce-vm", "release": 1, "lifecycle": "provisioning", "createdAt": now, "helm": map[string]any{}, "heartbeat": map[string]any{"status": "unknown", "mountedCustomers": []string{}, "migratingIn": []string{}}, "lastError": map[string]any{}, "vmHome": map[string]any{"durableRebuildCandidate": marker}}
	if err := tx.FleetRegistry.Create(ctx, initial); err != nil {
		return nil, err
	}
	return reply, nil
}

func handlePrepareRebuild(deps *ServerDeps, owner bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, 400, errInvalidRequest, err.Error())
			return
		}
		q, err := parseRebuildPreparation(r, body, owner, false)
		if err != nil {
			RespondAuditOrRefusalError(w, err)
			return
		}
		ctx := r.Context()
		q.release, err = resolveRebuildRelease(ctx, deps, body)
		if err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, err.Error())
			}
			return
		}
		input := MutationInput{Req: r, What: "prepare a held durable rebuild destination", Why: "prepare an immutable release for the selected owner", Target: map[string]any{"uid": q.uid}, PreActionStatus: map[string]any{"sourceGatewayId": q.source, "sourceAssignmentEpoch": q.expected}, Mutation: map[string]any{"kind": "prepare-durable-rebuild-target", "uid": q.uid, "selection": body, "ownerRequested": owner}}
		apply := func(dry bool) (map[string]any, error) {
			var out map[string]any
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "operator.rebuild.prepare-candidate", ReadOnly: dry}, func(tx *platformstate.Store) error {
				var err error
				out, err = q.prepare(ctx, tx, deps.Now().UnixMilli(), dry)
				return err
			})
			return out, err
		}
		w.Header().Set("Cache-Control", "no-store")
		respondMutationOutcome(w, r, deps.Auditor, input, 202, func() (bool, int, any, error) { _, err := apply(true); return false, 0, nil, err }, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := apply(false)
			return out, MutationClassification{}, err
		})
	}
}
func handleDurableRebuildOperationGet(deps *ServerDeps, owner bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		id := r.PathValue("id")
		uid := r.PathValue("uid")
		if owner {
			if actor, ok := ActorFromRequest(r); ok {
				uid = actor.UID
			}
		}
		if !previewIDPattern.MatchString(id) || uid == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Rebuild operation not found"})
			return
		}
		op, err := deps.Store.Journal.GetOperation(r.Context(), id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if owner {
			user, e := deps.Store.Users.Get(r.Context(), uid)
			if e != nil {
				writeClientError(w, 500, errInternalError, e.Error())
				return
			}
			if user == nil || !AccountAllowsInteractiveAccess(user) {
				writeJSON(w, 403, map[string]any{"error": "Owner access is unavailable"})
				return
			}
		}
		if op == nil || op.Kind != "migrate-user" || ptrStringValue(op.InputUID) != uid || op.Input["uid"] != uid || op.Input["source"] != rebuildSource || op.Input["durableRebuild"] != true || owner && (op.Input["ownerRequested"] != true || ptrStringValue(op.CreatedBy) != uid) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Rebuild operation not found"})
			return
		}
		steps := make([]map[string]any, 0, len(op.Steps))
		for _, raw := range op.Steps {
			step, _ := raw.(map[string]any)
			steps = append(steps, fields(step, "name", "status"))
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"operationId":           op.ID,
			"sourceAssignmentEpoch": op.Input["expectedSourceEpoch"],
			"sourceSha":             op.Input["sourceSha"],
			"manifestDigest":        op.Input["manifestDigest"],
			"toGatewayId":           op.Input["toGatewayId"],
			"openclawVersion":       op.Input["openclawVersion"],
			"targetRelease":         op.Input["targetRelease"],
			"status":                op.Status,
			"acceptedAt":            op.CreatedAt,
			"acceptedBy":            op.CreatedBy,
			"completedAt":           op.CompletedAt,
			"steps":                 steps,
			"result":                fields(op.Output, "configOmissions", "heldSchedules"),
		})
	}
}

func ValidRebuildDisk(h map[string]any) bool {
	project, zone, name := asString(h["projectId"]), asString(h["zone"]), asString(h["name"])
	size, ok := parseJSONNumberInt64(h["sizeGb"])
	return isValidGatewayID(project) && isValidGatewayID(zone) && isValidGatewayID(name) && h["source"] == "projects/"+project+"/zones/"+zone+"/disks/"+name && numericDiskID.MatchString(asString(h["id"])) && ok && size >= 10 && (h["diskType"] == "pd-balanced" || h["diskType"] == "pd-ssd")
}

var numericDiskID = regexp.MustCompile("^[0-9]+$")

func rebuildCandidateRuntimeBlocked(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, now int64) bool {
	if rt == nil || rt.GatewayID != root.GatewayID || root.Allocation == nil || root.Allocation.EphemeralHomeGiB != nil || root.DesiredStatus != "running" || root.DesiredRelease != 1 || root.LatestRelease != 1 || root.CreatedAt <= now-1800000 || root.CreatedAt > now || rt.Release != 1 || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VMStopOnPark != nil || vmhealth.HeldCandidateBootRecoveryBlocked(rt) {
		return true
	}
	marker, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
	uid := ptrStringValue(root.OwnerUID)
	epoch, ok := parseJSONNumberInt64(marker["sourceAssignmentEpoch"])
	return !ok || epoch < 0 || marker["phase"] != "preparing" || marker["uid"] != uid || uid == "" || marker["sourceGatewayId"] == root.GatewayID
}

func RebuildCandidateOwner(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, now int64) (*platformstate.PlatformUserRecord, error) {
	refuse := rebuildConflict("Durable rebuild candidate ownership changed")
	if rebuildCandidateRuntimeBlocked(root, rt, now) {
		return nil, refuse
	}
	marker, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
	uid := ptrStringValue(root.OwnerUID)
	epoch, _ := parseJSONNumberInt64(marker["sourceAssignmentEpoch"])
	o, err := readRebuildOwner(ctx, tx, uid, false, now)
	if err != nil {
		return nil, err
	}
	u := o.user
	if _, err := o.sourceIdentity(ctx, tx, now); err != nil {
		return nil, err
	}
	if !ParkedCandidate(&root, u, uid) || o.assignment.GatewayID != marker["sourceGatewayId"] || int64(o.assignment.Epoch) != epoch || ptrStringValue(root.BuilderSlug) != o.assignment.Slug || effectiveShard(root.AgentStoreShardID) != effectiveShard(o.source.AgentStoreShardID) {
		return nil, refuse
	}
	if lease := u.ActivationLease; len(lease) > 0 {
		gen, ok := parseJSONNumberInt64(lease["generation"])
		if !ok || lease["leaseId"] != root.Allocation.LeaseID || gen != int64(root.Allocation.Generation) {
			return nil, refuse
		}
	} else if !strings.HasPrefix(root.Allocation.LeaseID, "operator-rebuild-") || root.Allocation.Generation != 1 {
		return nil, refuse
	}
	assigned, err := tx.Gateways.ListAssignments(ctx, root.GatewayID, 1)
	if err != nil {
		return nil, err
	}
	if len(assigned) > 0 {
		return nil, refuse
	}
	target, _ := marker["targetRelease"].(map[string]any)
	rel, err := tx.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil {
		return nil, err
	}
	revision, _ := parseJSONNumberInt64(target["release"])
	if rel == nil || revision != int64(rel.Release) || rel.PayloadHash != target["payloadHash"] || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) || target["openclawSourceSha"] != rel.Payload["openclawSourceSha"] || !SameGuestImages(rel.Payload, rel.Payload) {
		return nil, refuse
	}
	if rt.VM == nil {
		if marker["home"] != nil || marker["instanceId"] != nil || rt.VMInstance != nil {
			return nil, refuse
		}
	} else {
		disk, _ := marker["home"].(map[string]any)
		if !ValidRebuildDisk(disk) || disk["id"] == u.Home.HomeDisk["id"] || disk["source"] == u.Home.HomeDisk["source"] || !numericDiskID.MatchString(asString(marker["instanceId"])) || marker["instanceId"] != rt.VM["instanceId"] || marker["instanceId"] == o.runtime.VM["instanceId"] {
			return nil, refuse
		}
	}
	return u, nil
}

func HeldRebuildGuest(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return ReservedRebuildGuest(root, rt, payload, now, "")
}
func ReservedRebuildGuest(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64, migration string) bool {
	return rt != nil && rt.Release == root.DesiredRelease && PrelaunchGuest(root, rt, payload, now, migration)
}

// PrelaunchGuest verifies the guest observation. The caller owns the release and source assignment check.
func PrelaunchGuest(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64, migration string) bool {
	if rt == nil {
		return false
	}
	mounted, ok := rt.Heartbeat["mountedCustomers"].([]any)
	return ok && len(mounted) == 0 && HeldGuestObservation(root, rt, payload, now, migration)
}

// HeldGuestObservation checks the running guest and its reported process gate.
// Callers must separately authorize the assignment and the mounted roster.
func HeldGuestObservation(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64, migration string) bool {
	if rt == nil || root.Allocation == nil || rt.VM["status"] != "RUNNING" || ptrStringValue(rt.Runtime) != "gce-vm" {
		return false
	}
	configured, _ := rt.Heartbeat["configuredBuilder"].(map[string]any)
	process, _ := rt.Heartbeat["openclawProcess"].(map[string]any)
	gen, _ := parseJSONNumberInt64(configured["generation"])
	if configured["state"] != "claimed" || gen != int64(root.Allocation.Generation) || process["state"] != "held" && (process["state"] != "hydrated" || migration == "" || process["migrationId"] != migration) || process["migrationId"] != nil && (migration == "" || process["migrationId"] != migration) {
		return false
	}
	started, _ := parseJSONNumberInt64(rt.VM["startedAt"])
	boot, _ := parseJSONNumberInt64(rt.Heartbeat["startedAt"])
	at, _ := parseJSONNumberInt64(rt.Heartbeat["lastHeartbeatAt"])
	observed, _ := parseJSONNumberInt64(rt.VMImages["observedAt"])
	return started > 0 && boot >= started && at >= boot && at <= now && now-at <= 180000 && observed >= started && observed <= now && now-observed <= 180000 && rt.VMImages["instanceId"] == rt.VM["instanceId"] && guestImageProof(rt, payload)
}
