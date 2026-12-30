package adminapi

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func HasDurableSelection(ctx context.Context, tx *platformstate.Store, uid string) (bool, error) {
	ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", nil)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(ops, func(op platformstate.OperationRecord) bool {
		return op.Input["source"] == "operator-durable-rebuild" && op.Input["durableRebuild"] == true && (ptrStringValue(op.Origin) == "operator" || op.Status == "pending" || op.Status == "running")
	}), nil
}
func GuestImageRefs(payload map[string]any) (string, string) {
	ref := func(m map[string]any) string {
		repo := asString(m["imageRepository"])
		_, digest, _ := strings.Cut(asString(m["imageTag"]), "@")
		if repo == "" || !digestPattern.MatchString(digest) {
			return ""
		}
		return repo + "@" + digest
	}
	edge, _ := payload["gatewayEdgeImage"].(map[string]any)
	return ref(isolatedImage(payload)), ref(edge)
}
func SameGuestImages(a, b map[string]any) bool {
	first, edge := GuestImageRefs(a)
	second, peer := GuestImageRefs(b)
	return first != "" && edge != "" && first == second && edge == peer && sourceSHAPattern.MatchString(asString(a["openclawSourceSha"])) && a["openclawSourceSha"] == b["openclawSourceSha"]
}

func hasEphemeralHome(root *platformstate.GatewayRoot) bool {
	return root != nil && root.Allocation != nil && ptrIntValue(root.Allocation.EphemeralHomeGiB) > 0
}

// EphemeralHomeReturn reports whether a move returns an ephemeral-home isolated
// builder to a shared gateway. Ephemeral-home pods cannot upgrade in place
// without wiping their emptyDir home, so live return cannot wait for the
// builder to catch up to a newer shared release.
func EphemeralHomeReturn(source, target platformstate.GatewayRoot) bool {
	return source.GatewayClass == "isolated" &&
		target.GatewayClass == "shared" &&
		hasEphemeralHome(&source)
}

// ReturnReleasesCompatible reports whether a live builder return from source to
// target may run across the two desired release payloads. Persistent builders
// must match the shared target's guest images and OpenClaw source so they
// upgrade while active; ephemeral-home builders cannot upgrade in place and
// require only that both endpoints carry verified guest images.
func ReturnReleasesCompatible(source, target platformstate.GatewayRoot, from, to map[string]any) bool {
	if SameGuestImages(from, to) {
		return true
	}
	return EphemeralHomeReturn(source, target) && SameGuestImages(from, from) && SameGuestImages(to, to)
}
func ParkedCandidate(root *platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord, uid string) bool {
	return owner != nil && uid != "" && owner.UID == uid && root != nil && root.GatewayClass == "isolated" && ptrStringValue(root.OwnerUID) == uid && root.RetirementClaim == nil && root.RuntimeRestartFence == nil && root.Allocation != nil && root.Allocation.Kind == "disposable-builder" && root.Allocation.ClaimedByUID == uid && (owner.Home.HomeArchive == nil || owner.Home.HomeArchive["phase"] == "restored")
}

type prewarmAdmission struct {
	id, uid, actor string
	target         *ResolvedGatewayRelease
	environment    bool
}

func (p prewarmAdmission) enqueue(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	id, uid, target := p.id, p.uid, p.target
	reply := map[string]any{"gatewayId": id, "uid": uid, "sourceSha": target.SourceSHA}
	refuse := func(msg string) (map[string]any, error) {
		reply["status"] = "ineligible"
		reply["error"] = msg
		return nil, &HTTPRefusalError{Status: 409, Body: reply}
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	owner, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if !ParkedCandidate(root, owner, uid) {
		return refuse("parked owner, allocation or home custody changed")
	}
	// A Shared placement can revert to cowboy while the parked allocation
	// remains reserved for the paired prewarm created by isolatedPlan.commit.
	if strings.HasPrefix(root.Allocation.LeaseID, "operator-") {
		return refuse("Operator allocation requires a paired move")
	}
	if p.environment {
		durable, err := HasDurableSelection(ctx, tx, uid)
		if err != nil {
			return nil, err
		}
		if durable {
			return refuse("Builder has an accepted durable release selection")
		}
	}
	gen := root.Allocation.Generation
	history, err := tx.Journal.ListOperationsForUID(ctx, uid, "prewarm-gateway", nil)
	if err != nil {
		return nil, err
	}
	var latest *platformstate.OperationRecord
	for i := range history {
		op := &history[i]
		g, ok := parseJSONNumberInt64(op.Input["generation"])
		if !ok || g != int64(gen) || ptrStringValue(op.GatewayID) != id || op.Input["mode"] != "guest-release" {
			continue
		}
		if latest == nil || latest.CreatedAt < op.CreatedAt {
			latest = op
		}
	}
	if latest != nil {
		now = max(now, latest.CreatedAt+1)
		if latest.Status == "pending" || latest.Status == "running" {
			prior, _ := latest.Input["payload"].(map[string]any)
			if SameGuestImages(prior, target.Payload) {
				reply["status"] = "queued"
				reply["operationId"] = latest.ID
				return reply, nil
			}
			return refuse("another guest release is in progress")
		}
	}
	if root.DesiredStatus != "paused" {
		return refuse("gateway is no longer parked")
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if rt != nil && rt.VM["status"] == "TERMINATED" {
		ok, err := FrozenReturn(ctx, tx, root, rt, owner, now)
		if err != nil {
			return nil, err
		}
		if !ok {
			prior, err := RolledBackPrewarm(ctx, tx, root, rt, owner, now)
			if err != nil {
				return nil, err
			}
			ok = prior != nil
		}
		if !ok {
			return refuse("stopped guest lacks return custody")
		}
	}
	if root.LiveRelease != nil && root.DesiredRelease == *root.LiveRelease {
		live, err := tx.Gateways.GetRelease(ctx, id, *root.LiveRelease)
		if err != nil {
			return nil, err
		}
		if live != nil && SameGuestImages(live.Payload, target.Payload) && GuestInstalled(*root, rt, target.Payload, now) {
			var prior *platformstate.OperationRecord
			if vmhealth.BootRecoveryBlocked(rt) {
				prior, err = RolledBackPrewarm(ctx, tx, root, rt, owner, now)
				if err != nil {
					return nil, err
				}
			}
			if prior == nil {
				reply["status"] = "already-current"
				return reply, nil
			}
		}
	}
	scaler, err := tx.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil {
		return nil, err
	}
	if owner.Gateway != nil && scaler != nil && slices.ContainsFunc(scaler.Replacements, func(v map[string]any) bool { return v["sourceGatewayId"] == owner.Gateway.GatewayID }) {
		return refuse("owner's Shared gateway is being replaced")
	}
	if dry {
		return reply, nil
	}
	input := map[string]any{"uid": uid, "gatewayId": id, "generation": gen, "sourceSha": target.SourceSHA, "mode": "guest-release", "payload": target.Payload}
	if p.environment {
		input["environmentRollout"] = true
	}
	op, err := tx.Journal.EnqueueOperation(ctx, map[string]any{"kind": "prewarm-gateway", "status": "pending", "createdBy": p.actor, "createdAt": now, "input": input, "inputUid": uid, "gatewayId": id, "steps": []any{}})
	if err != nil {
		return nil, err
	}
	reply["status"] = "queued"
	reply["operationId"] = op
	return reply, nil
}
func handlePrewarm(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		id, uid, sha := r.PathValue("id"), strings.TrimSpace(asString(body["uid"])), asString(body["sourceSha"])
		if err != nil || uid == "" || !isValidGatewayID(id) || !sourceSHAPattern.MatchString(sha) {
			writeJSON(w, 400, map[string]any{"error": "gateway, uid and an exact 40-character lowercase sourceSha are required"})
			return
		}
		if rollout, set := body["environmentRollout"]; set && rollout != true {
			writeJSON(w, 400, map[string]any{"error": "environmentRollout must be true when supplied"})
			return
		}
		if deps.ReleaseAuthority == nil {
			writeJSON(w, 503, map[string]any{"error": "immutable build manifests are unavailable"})
			return
		}
		t, err := deps.ReleaseAuthority.ResolveBySourceSHA(r.Context(), sha)
		if err != nil || t == nil || t.SourceSHA != sha || t.PayloadHash != helm.CanonicalFingerprint(t.Payload) || !SameGuestImages(t.Payload, t.Payload) || !digestPattern.MatchString(t.ManifestDigest) {
			writeJSON(w, 502, map[string]any{"error": "immutable build manifest unavailable"})
			return
		}
		actor, _ := ActorFromRequest(r)
		plan := prewarmAdmission{id, uid, actor.UID, t, body["environmentRollout"] == true}
		change := map[string]any{"kind": "prewarm-parked-guest-release", "gatewayId": id, "uid": uid, "sourceSha": sha, "manifestDigest": t.ManifestDigest}
		if plan.environment {
			change["environmentRollout"] = true
		}
		mutation := MutationInput{Req: r, What: "prewarm parked isolated gateway guest release", Why: "converge parked isolated gateway onto target release", Target: map[string]any{"gatewayId": id, "uid": uid}, PreActionStatus: map[string]any{"gatewayId": id}, Mutation: change}
		run := func(ctx context.Context, dry bool) (map[string]any, error) {
			var reply map[string]any
			e := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.enqueue-guest-release", ReadOnly: dry}, func(tx *platformstate.Store) error {
				var e error
				reply, e = plan.enqueue(ctx, tx, deps.Now().UnixMilli(), dry)
				return e
			})
			return reply, e
		}
		dry, res, err := RunAuditedMutation(r.Context(), deps.Auditor, mutation, func(ctx context.Context) (bool, int, any, error) { _, e := run(ctx, true); return false, 0, nil, e }, func(ctx context.Context, _ AuditClaim) (map[string]any, MutationClassification, error) {
			v, e := run(ctx, false)
			return v, MutationClassification{}, e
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
		if res["status"] == "already-current" {
			status = 200
		}
		writeJSON(w, status, res)
	}
}
