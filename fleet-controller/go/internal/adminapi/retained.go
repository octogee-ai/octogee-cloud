package adminapi

import (
	"context"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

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
