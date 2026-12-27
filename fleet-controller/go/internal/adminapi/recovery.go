package adminapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func CheckSourcePair(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, payload map[string]any, now int64) error {
	id, e := sourcerecovery.PairedTarget(ctx, tx, root)
	if e != nil {
		return e
	}
	target, e := tx.Gateways.GetRoot(ctx, id)
	if e != nil {
		return e
	}
	rt, e := tx.FleetRegistry.Get(ctx, id)
	if e != nil {
		return e
	}
	if !ReadyForPlacement(target, rt, now) {
		return sourcerecovery.ErrConflict
	}
	rel, e := tx.Gateways.GetRelease(ctx, id, *target.LiveRelease)
	if e != nil {
		return e
	}
	if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(payload) || !sourcerecovery.Same(rel.Payload, payload) {
		return sourcerecovery.ErrConflict
	}
	return nil
}

func RecoveryImages(payload map[string]any) (map[string]any, error) {
	edge, _ := payload["gatewayEdgeImage"].(map[string]any)
	images := map[string]any{}
	for name, item := range map[string]map[string]any{"gateway": payload, "gateway-edge": edge} {
		repo, _ := item["imageRepository"].(string)
		tag, _ := item["imageTag"].(string)
		image := repo + ":" + tag
		if repo == "" || surge.ImmutableImage(image) == "" {
			return nil, sourcerecovery.ErrConflict
		}
		images[name] = image
	}
	return images, nil
}

func handleRecoverGatewaySource(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		sha, _ := body["sourceSha"].(string)
		pair, paired := body["pairedSourceSha"]
		pairedSHA, _ := pair.(string)
		pred, prior := body["supersedeRecoveryId"]
		predecessor, _ := pred.(string)
		for key := range body {
			if key != "sourceSha" && key != "pairedSourceSha" && key != "supersedeRecoveryId" {
				writeClientError(w, 400, errInvalidRequest, "unexpected source recovery field")
				return
			}
		}
		if err != nil || !sourceSHAPattern.MatchString(sha) || paired && (pairedSHA == sha || !sourceSHAPattern.MatchString(pairedSHA)) || prior && (predecessor == "" || strings.Contains(predecessor, "/")) {
			writeClientError(w, 400, errInvalidRequest, "expected sourceSha and optional distinct pairedSourceSha and supersedeRecoveryId")
			return
		}
		if deps.ReleaseAuthority == nil {
			writeJSON(w, 503, map[string]any{"error": "immutable build manifests are unavailable"})
			return
		}
		resolved, err := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sha)
		if err != nil || resolved == nil || resolved.SourceSHA != sha {
			writeJSON(w, 502, map[string]any{"error": "source release unavailable"})
			return
		}
		images, err := RecoveryImages(resolved.Payload)
		if err != nil {
			writeJSON(w, 409, map[string]any{"error": err.Error()})
			return
		}
		input := map[string]any{"sourceSha": sha, "images": images, "payload": resolved.Payload}
		var pairedPayload map[string]any
		if paired {
			p, e := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, pairedSHA)
			if e != nil || p == nil || p.SourceSHA != pairedSHA || !sourceSHAPattern.MatchString(resolved.OpenClawSourceSHA) || resolved.OpenClawSourceSHA != p.OpenClawSourceSHA {
				writeJSON(w, 409, map[string]any{"error": "paired OpenClaw build mismatch"})
				return
			}
			pairedPayload = p.Payload
			input["pairedRelease"] = map[string]any{"sourceSha": pairedSHA, "payload": pairedPayload}
		}
		var authority sourcerecovery.Authority
		var healthyBuild string
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.recoverSource"}, func(tx *platformstate.Store) error {
			healthyBuild = ""
			root, e := tx.Gateways.GetRoot(ctx, id)
			if e != nil {
				return e
			}
			authority, e = sourcerecovery.CaptureFor(ctx, tx, root, "", predecessor)
			if e != nil {
				return e
			}
			if prior {
				old, e := tx.Journal.GetOperation(ctx, predecessor)
				if e != nil {
					return e
				}
				snap, e := authority.Predecessor(old, root.RuntimeRestartFence, helm.CanonicalFingerprint)
				if e != nil {
					return e
				}
				rt, e := tx.FleetRegistry.Get(ctx, id)
				if e != nil {
					return e
				}
				if rt != nil {
					healthyBuild, _ = rt.OpenClawHealthyBuild.(string)
				}
				input["supersede"] = snap
			}
			if paired {
				return CheckSourcePair(ctx, tx, root, pairedPayload, deps.Now().UnixMilli())
			}
			return nil
		})
		if err != nil {
			status := 500
			if errors.Is(err, sourcerecovery.ErrConflict) {
				status = 409
			}
			writeJSON(w, status, map[string]any{"error": "source recovery authority unavailable"})
			return
		}
		if prior {
			snap, _ := input["supersede"].(map[string]any)
			if e := VerifyPriorRelease(ctx, deps.ReleaseAuthority, snap, resolved.OpenClawSourceSHA, healthyBuild); e != nil {
				writeJSON(w, 409, map[string]any{"error": "source recovery predecessor immutable build changed"})
				return
			}
		}
		input["root"] = authority.Root
		input["assignments"] = authority.Assignments
		input["postgresAgentStores"] = authority.Stores
		input["schedulerStateRecovery"] = true
		opInput := map[string]any{"gatewayId": id, "sourceRecovery": input}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]any{"error": "operator required"})
			return
		}
		audit := MutationInput{Req: r, What: "repair Shared source before export", Why: adminFleetRequestReason, Target: map[string]any{"gatewayId": id}, PreActionStatus: authority.Root, Mutation: opInput}
		respondMutationOutcome(w, r, deps.Auditor, audit, 202, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			op, e := deps.Store.Journal.EnqueueOperation(ctx, map[string]any{"kind": "restart-gateway", "status": "pending", "createdBy": actor.UID, "createdAt": deps.Now().UnixMilli(), "gatewayId": id, "input": opInput, "steps": []any{}})
			if e != nil {
				return nil, MutationClassification{Outcome: "failed", Error: e.Error()}, e
			}
			return map[string]any{"operationId": op, "gatewayId": id, "sourceSha": sha}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func VerifyPriorRelease(ctx context.Context, registry ReleaseAuthority, snap map[string]any, oc, healthyBuild string) error {
	input, _ := snap["input"].(map[string]any)
	src, _ := input["sourceRecovery"].(map[string]any)
	sha, _ := src["sourceSha"].(string)
	if !sourceSHAPattern.MatchString(sha) || !sourceSHAPattern.MatchString(oc) {
		return sourcerecovery.ErrConflict
	}
	old, err := registry.ResolveBySourceSHA(ctx, sha)
	if err != nil {
		return err
	}
	if old == nil || old.SourceSHA != sha || !sourceSHAPattern.MatchString(old.OpenClawSourceSHA) {
		return sourcerecovery.ErrConflict
	}
	if old.OpenClawSourceSHA != oc {
		fence, _ := snap["fence"].(map[string]any)
		doctor, _ := fence["doctor"].(map[string]any)
		_, completed := doctor["completedAt"]
		if !sourceSHAPattern.MatchString(healthyBuild) || oc != healthyBuild || completed || (len(doctor) != 1 && len(doctor) != 3) {
			return sourcerecovery.ErrConflict
		}
	}
	images, err := RecoveryImages(old.Payload)
	if err != nil || !sourcerecovery.Same(src["images"], images) {
		return sourcerecovery.ErrConflict
	}
	return nil
}
