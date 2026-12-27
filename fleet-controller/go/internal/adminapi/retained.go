package adminapi

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"net/http"
	"slices"
	"strings"
)

func leaseOwned(user *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, assignment *platformstate.GatewayAssignment, leaseID string, generation int) bool {
	if user == nil || root == nil || assignment == nil || user.Gateway == nil || root.Allocation == nil {
		return false
	}
	lease := user.ActivationLease
	gen, ok := parseJSONNumberInt64(lease["generation"])
	alloc := root.Allocation
	return ok && int64(generation) == gen && lease["leaseId"] == leaseID && lease["status"] == "active" && lease["targetGatewayId"] == root.GatewayID &&
		user.Gateway.GatewayID == root.GatewayID && root.GatewayClass == "isolated" && ptrStringValue(root.OwnerUID) == user.UID && root.RetirementClaim == nil &&
		alloc.Kind == "disposable-builder" && alloc.ClaimedByUID == user.UID && alloc.Generation == generation && alloc.LeaseID == leaseID &&
		assignment.GatewayID == root.GatewayID && assignment.UID == user.UID && assignment.State == "serving"
}

func handleLeaseReturn(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]any{"error": "Authenticated operator required"})
			return
		}
		body, err := decodeJSONObjectBody(r)
		leaseID := asString(body["leaseId"])
		gen, ok := parseJSONNumberInt64(body["generation"])
		if err != nil || len(body) != 2 || leaseID == "" || !ok || gen < 1 || gen > 9007199254740991 {
			writeJSON(w, 400, map[string]any{"error": "Expected leaseId and generation"})
			return
		}
		uid := r.PathValue("uid")
		generation := int(gen)
		target := map[string]any{"uid": uid, "leaseId": leaseID, "generation": generation}
		mutation := MutationInput{Req: r, What: "return user activation lease", Why: adminFleetRequestReason, Target: target, Mutation: map[string]any{"kind": "return-activation-lease", "uid": uid, "leaseId": leaseID, "generation": generation}}
		check := func(ctx context.Context, dry bool) (bool, error) {
			adopted := false
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.request-lease-return", ReadOnly: dry}, func(tx *platformstate.Store) error {
				adopted = false
				user, e := tx.Users.Get(ctx, uid)
				if e != nil {
					return e
				}
				refuse := func(status int) error {
					return &HTTPRefusalError{Status: status, Body: map[string]any{"error": "User has no matching active Builder lease"}}
				}
				if user == nil {
					return refuse(404)
				}
				id := asString(user.ActivationLease["targetGatewayId"])
				if id == "" {
					return refuse(409)
				}
				root, e := tx.Gateways.GetRoot(ctx, id)
				if e != nil {
					return e
				}
				assignment, e := tx.Gateways.GetAssignment(ctx, id, uid)
				if e != nil {
					return e
				}
				if !leaseOwned(user, root, assignment, leaseID, generation) {
					return refuse(409)
				}
				adopted = user.ActivationLease["returnRequestedAt"] != nil
				if dry || adopted {
					return nil
				}
				user.ActivationLease["returnRequestedAt"] = deps.Now().UnixMilli()
				user.ActivationLease["returnRequestedBy"] = actor.UID
				return tx.Users.SetActivationLease(ctx, uid, user.ActivationLease, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &leaseID, HasGeneration: true, Generation: &generation, Statuses: []string{"active"}})
			})
			return adopted, err
		}
		dry, adopted, err := RunAuditedMutation(r.Context(), deps.Auditor, mutation, func(ctx context.Context) (bool, int, any, error) { _, e := check(ctx, true); return false, 0, nil, e }, func(ctx context.Context, claim AuditClaim) (bool, MutationClassification, error) {
			adopted, e := check(ctx, false)
			return adopted, MutationClassification{}, e
		})
		if err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, err.Error())
			}
			return
		}
		if dry {
			WriteDryRunResponse(w, BuildDryRunPlan(mutation))
			return
		}
		status := 202
		if adopted {
			status = 200
		}
		writeJSON(w, status, map[string]any{"status": "return-requested", "leaseId": leaseID, "generation": generation})
	}
}

func lastPrewarm(ops []platformstate.OperationRecord, id string) map[string]any {
	var found *platformstate.OperationRecord
	for i := range ops {
		op := &ops[i]
		if id != "" && op.Kind == "prewarm-gateway" && ptrStringValue(op.GatewayID) == id && op.Input["environmentRollout"] == true && op.Input["mode"] == "guest-release" && (found == nil || op.CreatedAt > found.CreatedAt) {
			found = op
		}
	}
	if found == nil || found.Status != "succeeded" || found.Output["prewarmState"] != "parked" {
		return nil
	}
	result := map[string]any{"gatewayId": id, "operationId": found.ID, "generation": found.Input["generation"], "sourceSha": found.Input["sourceSha"]}
	for _, k := range []string{"release", "instanceId", "bootDiskId", "homeDiskId", "guestVerifiedAt"} {
		result[k] = found.Output[k]
	}
	return result
}

func isolatedImage(payload map[string]any) map[string]any {
	profiles, ok := payload["profileImages"].(map[string]any)
	if !ok {
		return payload
	}
	iso, _ := profiles["isolated"].(map[string]any)
	if iso == nil {
		iso, _ = profiles["builder"].(map[string]any)
	}
	return iso
}
func GuestInstalled(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt != nil && rt.Release == *root.LiveRelease && GuestRunsRelease(root, rt, payload, now)
}
func GuestRunsRelease(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return guestReleaseMatches(root, rt, payload, now, false)
}
func RebuiltGuestInstalled(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return rt != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && rt.VMHome["durableRebuildCandidate"] != nil && guestReleaseMatches(root, rt, payload, now, true)
}
func guestReleaseMatches(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64, allowPrepared bool) bool {
	if root.GatewayClass != "isolated" || rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || !sourceSHAPattern.MatchString(asString(payload["openclawSourceSha"])) {
		return false
	}
	id := asString(rt.VM["instanceId"])
	observed, ok := parseJSONNumberInt64(rt.VMImages["observedAt"])
	started, _ := parseJSONNumberInt64(rt.VM["startedAt"])
	if !ok || id == "" || rt.VMImages["instanceId"] != id || observed < started || observed > now {
		return false
	}
	switch root.DesiredStatus {
	case "paused":
		if rt.VM["status"] != "SUSPENDED" {
			return false
		}
	case "running":
		heartbeat, ok := parseJSONNumberInt64(rt.Heartbeat["lastHeartbeatAt"])
		if !ok || rt.VM["status"] != "RUNNING" || now-observed > 180000 || (rt.Lifecycle != "serving" && !(rt.Lifecycle == "provisioning" && (allowPrepared || root.LiveRelease == nil && rt.Release == 0 && root.DesiredRelease == 1))) || rt.Heartbeat["status"] != "ready" || heartbeat > now || now-heartbeat > 180000 || rt.OpenClawHealthyBuild != payload["openclawSourceSha"] {
			return false
		}
	default:
		return false
	}
	return guestImageProof(rt, payload)
}
func guestImageProof(rt *platformstate.FleetRegistryRecord, payload map[string]any) bool {
	return guestImageState(rt, payload, true)
}
func guestImageState(rt *platformstate.FleetRegistryRecord, payload map[string]any, running bool) bool {
	var containers []struct {
		Name           string
		Running        *bool
		ImageReference string
		Digests        []string
	}
	raw, err := json.Marshal(rt.VMImages["containers"])
	if err != nil || json.Unmarshal(raw, &containers) != nil || len(containers) != 2 {
		return false
	}
	edge, _ := payload["gatewayEdgeImage"].(map[string]any)
	remaining := map[string]map[string]any{"gateway": isolatedImage(payload), "gateway-edge": edge}
	for _, c := range containers {
		part := remaining[c.Name]
		delete(remaining, c.Name)
		repo := asString(part["imageRepository"])
		_, digest, _ := strings.Cut(asString(part["imageTag"]), "@")
		ref, got, _ := strings.Cut(c.ImageReference, "@")
		if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
			ref = ref[:i]
		}
		if c.Running == nil || *c.Running != running || repo == "" || !digestPattern.MatchString(digest) || repo != ref || got != digest || len(c.Digests) > 16 || !slices.ContainsFunc(c.Digests, func(d string) bool { return strings.HasSuffix(d, "@"+digest) }) {
			return false
		}
	}
	return len(remaining) == 0
}
func fields(src map[string]any, keys ...string) map[string]any {
	if src == nil {
		return nil
	}
	dst := map[string]any{}
	for _, k := range keys {
		if v, ok := src[k]; ok {
			dst[k] = v
		}
	}
	return dst
}

func retainedState(ctx context.Context, tx *platformstate.Store, uid string, now int64) (map[string]any, error) {
	user, err := tx.Users.Get(ctx, uid)
	if err != nil || user == nil {
		return nil, err
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: uid})
	if err != nil {
		return nil, err
	}
	if user.Gateway != nil {
		current, err := tx.Gateways.GetRoot(ctx, user.Gateway.GatewayID)
		if err != nil {
			return nil, err
		}
		if current != nil && current.GatewayClass == "shared" {
			roots = append(roots, *current)
		}
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	assignments := []map[string]any{}
	for _, a := range rows {
		assignments = append(assignments, map[string]any{"uid": a.UID, "gatewayId": a.GatewayID, "state": a.State})
	}
	durable, err := HasDurableSelection(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "prewarm-gateway", nil)
	if err != nil {
		return nil, err
	}
	prewarm := lastPrewarm(ops, asString(user.ActivationLease["targetGatewayId"]))
	gateways, runtimes := []map[string]any{}, []map[string]any{}
	summaries := map[string]any{}
	for _, root := range roots {
		if root.DesiredStatus == "retired" {
			continue
		}
		id := root.GatewayID
		gw := map[string]any{"gatewayId": id, "gatewayClass": root.GatewayClass, "desiredStatus": root.DesiredStatus, "ownerUid": root.OwnerUID, "allocation": root.Allocation, "latestRelease": root.LatestRelease, "liveRelease": root.LiveRelease, "desiredRelease": root.DesiredRelease}
		if root.GatewayClass == "isolated" {
			list, e := tx.Gateways.ListAssignments(ctx, id, 0)
			if e != nil {
				return nil, e
			}
			gw["assignmentCount"] = len(list)
		}
		gateways = append(gateways, gw)
		read := func(n int) (map[string]any, any, error) {
			rel, err := tx.Gateways.GetRelease(ctx, id, n)
			if err != nil || rel == nil || rel.GatewayID != id || rel.Release != n || rel.Payload == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
				return nil, nil, err
			}
			return rel.Payload, rel.PayloadHash, nil
		}
		latest, latestHash, e := read(root.LatestRelease)
		if e != nil {
			return nil, e
		}
		var live map[string]any
		var liveHash any
		if root.LiveRelease != nil {
			if *root.LiveRelease == root.LatestRelease {
				live, liveHash = latest, latestHash
			} else {
				live, liveHash, e = read(*root.LiveRelease)
				if e != nil {
					return nil, e
				}
			}
		}
		summaries[id] = releaseSummary(root, latest, latestHash, liveHash)
		rt, e := tx.FleetRegistry.Get(ctx, id)
		if e != nil {
			return nil, e
		}
		runtime := map[string]any{"gatewayId": id, "installed": latest != nil && GuestInstalled(root, rt, live, now)}
		if rt != nil {
			runtime["vmImages"] = rt.VMImages
			runtime["openclawHealthyBuild"] = rt.OpenClawHealthyBuild
			runtime["vm"] = fields(rt.VM, "instanceName", "instanceId", "status", "startedAt")
		}
		runtimes = append(runtimes, runtime)
	}
	u := retainedCustomer(user, durable)
	return map[string]any{"user": u, "prewarm": prewarm, "gateways": gateways, "assignments": assignments, "runtimes": runtimes, "gatewayReleases": summaries}, nil
}

func handleRetainedRelease(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var target *ResolvedGatewayRelease
		if r.URL.Query().Has("targetSourceSha") {
			sha := r.URL.Query().Get("targetSourceSha")
			if !sourceSHAPattern.MatchString(sha) {
				writeJSON(w, 400, map[string]any{"error": "sourceSha must be an exact 40-character lowercase SHA"})
				return
			}
			if deps.ReleaseAuthority == nil {
				writeJSON(w, 503, map[string]any{"error": "immutable build manifests are unavailable"})
				return
			}
			var err error
			target, err = deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sha)
			if err != nil {
				writeJSON(w, 502, map[string]any{"error": err.Error()})
				return
			}
			if target == nil {
				writeJSON(w, 404, map[string]any{"error": "no build manifest for sourceSha", "sourceSha": sha})
				return
			}
			if target.SourceSHA != sha {
				writeJSON(w, 409, map[string]any{"error": "release manifest sourceSha does not match the requested SHA"})
				return
			}
		}
		var snapshot map[string]any
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.retained-release", ReadOnly: true}, func(tx *platformstate.Store) error {
			var e error
			snapshot, e = retainedState(ctx, tx, r.PathValue("uid"), deps.Now().UnixMilli())
			return e
		})
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		if snapshot == nil {
			writeJSON(w, 404, map[string]any{"error": "Unknown user"})
			return
		}
		if target != nil {
			snapshot["target"] = map[string]any{"sourceSha": target.SourceSHA, "manifestDigest": target.ManifestDigest, "payloadHash": target.PayloadHash, "payload": target.Payload}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, snapshot)
	}
}

func retainedCustomer(user *platformstate.PlatformUserRecord, durable bool) map[string]any {
	u := map[string]any{
		"uid": user.UID, "slug": user.Slug, "durableSelection": durable,
		"homeArchived":    user.Home.HomeArchive != nil && user.Home.HomeArchive["phase"] != "restored",
		"activationLease": fields(user.ActivationLease, "leaseId", "generation", "targetGatewayId", "status", "returnRequestedBy", "returnRequestedAt"),
	}
	// Match OpenClaw.ManagedBy's omitempty contract for legacy controller-managed users.
	if manager := user.OpenClaw.ManagedBy; manager != "" {
		u["managedBy"] = manager
	}
	if user.Gateway != nil {
		u["gateway"] = map[string]any{"gatewayId": user.Gateway.GatewayID}
	}
	return u
}
