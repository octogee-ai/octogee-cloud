package adminapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func rebuildImageDigest(image map[string]any) string {
	_, digest, _ := strings.Cut(asString(image["imageTag"]), "@")
	if !digestPattern.MatchString(digest) {
		return ""
	}
	return digest
}
func rebuildDisposition(current, next map[string]any) string {
	if current["openclawSourceSha"] != next["openclawSourceSha"] {
		return "different"
	}
	a, b := rebuildImageDigest(current), rebuildImageDigest(next)
	ai, bi := rebuildImageDigest(isolatedImage(current)), rebuildImageDigest(isolatedImage(next))
	if a == "" || b == "" || ai == "" || bi == "" || current["profileImages"] == nil || next["profileImages"] == nil {
		return "blocked"
	}
	if a == b && ai == bi {
		return "use-live-deploy"
	}
	return "different"
}
func previousEnvironmentRebuild(ctx context.Context, tx *platformstate.Store, q rebuildPreparation, body map[string]any) (map[string]any, error) {
	ops, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "migrate-user", nil)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		i := op.Input
		epoch, ok := parseJSONNumberInt64(i["expectedSourceEpoch"])
		if i["source"] == rebuildSource && i["durableRebuild"] == true && i["environmentBuilderRollout"] == true && i["fromGatewayId"] == q.source && ok && int(epoch) == *q.expected && i["sourceSha"] == body["sourceSha"] && i["manifestDigest"] == body["manifestDigest"] && i["sourcePayloadHash"] == q.sourceHash {
			return map[string]any{"status": "existing", "operationId": op.ID, "operationStatus": op.Status}, nil
		}
	}
	return nil, nil
}
func refuseWhilePreparingRebuild(ctx context.Context, tx *platformstate.Store, uid, source string, now int64) error {
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid})
	if err != nil {
		return err
	}
	for _, root := range roots {
		if root.GatewayID == source || root.DesiredStatus == "retired" || root.CreatedAt <= now-1800000 {
			continue
		}
		rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if rt != nil && rebuildMap(rt.VMHome["durableRebuildCandidate"])["phase"] == "preparing" {
			return rebuildConflict("Another prepared destination exists")
		}
	}
	return nil
}

func environmentCandidate(ctx context.Context, deps *ServerDeps, q rebuildPreparation, dry bool) (map[string]any, error) {
	var out map[string]any
	err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "environment.builder.rebuild", ReadOnly: dry}, func(tx *platformstate.Store) error {
		now := deps.Now().UnixMilli()
		pinned, err := HasDurableSelection(ctx, tx, q.uid)
		if err != nil {
			return err
		}
		if pinned {
			return rebuildConflict("Builder has an accepted durable release selection")
		}
		o, err := readRebuildOwner(ctx, tx, q.uid, true, now)
		if err != nil {
			return err
		}
		if o.assignment.GatewayID != q.source || o.assignment.Epoch != *q.expected || o.release.PayloadHash != q.sourceHash {
			return rebuildConflict("The active environment Builder source has changed")
		}
		status := rebuildDisposition(o.release.Payload, q.release.Artifact)
		if status != "different" {
			if status == "use-live-deploy" {
				if err := refuseWhilePreparingRebuild(ctx, tx, q.uid, q.source, now); err != nil {
					return err
				}
			}
			out = map[string]any{"status": status}
			return nil
		}
		out, err = q.prepare(ctx, tx, now, dry)
		return err
	})
	return out, err
}
func handleEnvironmentRebuild(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, 400, errInvalidRequest, err.Error())
			return
		}
		fail := func(err error) {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, "The environment Builder selection is unavailable")
			}
		}
		q, err := parseRebuildPreparation(r, body, false, true)
		if err != nil {
			fail(err)
			return
		}
		ctx := r.Context()
		previous, err := previousEnvironmentRebuild(ctx, deps.Store, q, body)
		if err != nil {
			fail(err)
			return
		}
		if previous != nil {
			writeJSON(w, 200, previous)
			return
		}
		q.release, err = resolveRebuildRelease(ctx, deps, body)
		if err != nil {
			fail(err)
			return
		}
		disposition, err := environmentCandidate(ctx, deps, q, true)
		if err != nil {
			fail(err)
			return
		}
		if disposition["status"] != "preparing" {
			writeJSON(w, 200, disposition)
			return
		}
		target := asString(disposition["toGatewayId"])
		selection := rebuildSelection{uid: q.uid, actor: q.actor, target: target, environment: true, build: q.release}
		prepare := true
		var previewID string
		root, err := deps.Store.Gateways.GetRoot(ctx, target)
		if err != nil {
			fail(err)
			return
		}
		if root != nil {
			if root.LiveRelease == nil {
				writeJSON(w, 202, disposition)
				return
			}
			rt, err := deps.Store.FleetRegistry.Get(ctx, target)
			if err != nil {
				fail(err)
				return
			}
			if !HeldRebuildGuest(*root, rt, q.release.Artifact, deps.Now().UnixMilli()) {
				writeJSON(w, 202, disposition)
				return
			}
			p, err := selection.preflight(ctx, deps)
			if err != nil {
				fail(err)
				return
			}
			previewID = p.id()
			if previewID == "" {
				writeJSON(w, 202, map[string]any{"status": "blocked", "reason": "Exact target compatibility is unavailable"})
				return
			}
			if len(p.skipped) > 0 || len(p.plan.Held) > 0 {
				writeJSON(w, 202, map[string]any{"status": "review-required", "toGatewayId": target})
				return
			}
			prepare = false
		}
		kind := "environment-builder-prepare"
		if !prepare {
			kind = "environment-builder-rebuild"
		}
		input := MutationInput{Req: r, What: "update an active environment Builder", Why: "the selected release requires a fresh Builder runtime", Target: map[string]any{"uid": q.uid, "gatewayId": target}, PreActionStatus: map[string]any{"sourceGatewayId": q.source, "sourceAssignmentEpoch": *q.expected}, Mutation: map[string]any{"kind": kind, "uid": q.uid, "selection": body, "previewId": previewID}}
		respondMutationOutcome(w, r, deps.Auditor, input, 202, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			if prepare {
				out, err := environmentCandidate(ctx, deps, q, false)
				return out, MutationClassification{}, err
			}
			receipt, err := selection.confirm(ctx, deps, previewID, false)
			if err != nil {
				return nil, MutationClassification{}, err
			}
			return map[string]any{"status": "queued", "operationId": receipt["operationId"]}, MutationClassification{}, nil
		})
	}
}
