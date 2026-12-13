package adminapi

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"maps"
	"net/http"
	"regexp"
)

var wakeLeaseID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

type wakeRequest struct {
	lease      string
	generation int64
}

func (w *wakeRequest) matches(l map[string]any) bool {
	if w == nil {
		return l == nil
	}
	n, ok := parseJSONNumberInt64(l["generation"])
	return ok && n == w.generation && l["leaseId"] == w.lease
}
func (w *wakeRequest) validate(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) error {
	if w == nil {
		return nil
	}
	if err := checkClientPlacement(ctx, tx); err != nil {
		return err
	}
	if u == nil || !w.matches(u.ActivationLease) || u.ActivationLease["status"] != "requested" {
		return rebuildConflict("The requested pinned wake lease changed")
	}
	return nil
}
func (q rebuildPreparation) previousWake(ctx context.Context, db *platformstate.Store, body map[string]any) (map[string]any, error) {
	var result map[string]any
	err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "pinned-rebuild.read-wake", ReadOnly: true}, func(tx *platformstate.Store) error {
		if err := checkClientPlacement(ctx, tx); err != nil {
			return err
		}
		u, err := tx.Users.Get(ctx, q.uid)
		if err != nil {
			return err
		}
		if u == nil || !q.wake.matches(u.ActivationLease) {
			return rebuildConflict("The requested pinned wake lease changed")
		}
		ops, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "migrate-user", nil)
		if err != nil {
			return err
		}
		for _, op := range ops {
			i := op.Input
			epoch, ok := parseJSONNumberInt64(i["expectedSourceEpoch"])
			if ok && epoch == int64(*q.expected) && i["source"] == rebuildSource && i["durableRebuild"] == true && q.wake.matches(rebuildMap(i["wakeLease"])) && i["fromGatewayId"] == q.source && i["sourceSha"] == body["sourceSha"] && i["manifestDigest"] == body["manifestDigest"] {
				result = map[string]any{"status": "queued", "operationId": op.ID, "operationStatus": op.Status, "toGatewayId": i["toGatewayId"], "sourceAssignmentEpoch": epoch}
				return nil
			}
		}
		return q.wake.validate(ctx, tx, u)
	})
	return result, err
}

func (q rebuildPreparation) pinnedWake(ctx context.Context, deps *ServerDeps, body map[string]any) (map[string]any, error) {
	prior, err := q.previousWake(ctx, deps.Store, body)
	if err != nil || prior != nil {
		return prior, err
	}
	q.release, err = resolveRebuildRelease(ctx, deps, body)
	if err != nil {
		return nil, err
	}
	var reply map[string]any
	err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "pinned-rebuild.prepare"}, func(tx *platformstate.Store) error {
		var err error
		reply, err = q.prepare(ctx, tx, deps.Now().UnixMilli(), false)
		return err
	})
	if err != nil {
		return nil, err
	}
	id := asString(reply["toGatewayId"])
	root, err := deps.Store.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	rt, err := deps.Store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if root == nil || root.LiveRelease == nil || rt == nil || rt.Lifecycle != "provisioning" || !HeldRebuildGuest(*root, rt, q.release.Artifact, deps.Now().UnixMilli()) {
		return reply, nil
	}
	selection := rebuildSelection{uid: q.uid, actor: q.actor, target: id, build: q.release, wake: q.wake}
	preview, err := selection.preflight(ctx, deps)
	if err != nil {
		return nil, err
	}
	if preview.id() == "" {
		reply["status"], reply["reason"] = "blocked", "Target native compatibility preflight is unavailable"
		return reply, nil
	}
	if len(preview.skipped) != 0 || len(preview.plan.Held) > 0 {
		reply["status"], reply["skippedSettings"], reply["heldSchedules"] = "review-required", preview.skipped, preview.plan.Held
		return reply, nil
	}
	receipt, err := selection.confirm(ctx, deps, preview.id(), false)
	if err != nil {
		return nil, err
	}
	receipt["status"], receipt["toGatewayId"] = "queued", id
	return receipt, nil
}

func handlePinnedWake(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, 400, errInvalidRequest, "An exact pinned wake request is required")
			return
		}
		prepared := maps.Clone(body)
		delete(prepared, "leaseId")
		delete(prepared, "generation")
		q, err := parseRebuildPreparation(r, prepared, false, false)
		n, valid := parseJSONNumberInt64(body["generation"])
		lease := asString(body["leaseId"])
		if err != nil || q.expected == nil || q.profile == "" || !valid || n < 1 || n > 9007199254740991 || !wakeLeaseID.MatchString(lease) || !sourceSHAPattern.MatchString(asString(body["sourceSha"])) || !digestPattern.MatchString(asString(body["manifestDigest"])) {
			writeClientError(w, 400, errInvalidRequest, "Pinned wake requires an exact lease, source epoch, native sizing profile and immutable release")
			return
		}
		q.wake = &wakeRequest{lease: lease, generation: n}
		input := MutationInput{Req: r, What: "prepare or queue pinned gateway wake", Why: "the owner requested a Builder with a durable release selection", Target: map[string]any{"uid": q.uid}, PreActionStatus: map[string]any{"sourceGatewayId": q.source, "sourceAssignmentEpoch": *q.expected}, Mutation: map[string]any{"kind": "pinned-durable-rebuild-wake", "uid": q.uid, "selection": body}}
		respondMutationOutcome(w, r, deps.Auditor, input, 202, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			result, err := q.pinnedWake(r.Context(), deps, body)
			return result, MutationClassification{}, err
		})
	}
}
