package adminapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
)

func restoreRequest(body map[string]any) bool {
	validID := func(s string) bool { return strings.TrimSpace(s) != "" && len(s) <= 256 && !strings.Contains(s, "/") }
	for k, v := range body {
		switch k {
		case "sourceSha", "operationId":
		case "reauthorizeAttemptId":
			if strings.TrimSpace(asString(v)) == "" || len(asString(v)) > 256 {
				return false
			}
		case "supersedeRecoveryId":
			if !validID(asString(v)) || body["reauthorizeAttemptId"] == nil {
				return false
			}
		default:
			return false
		}
	}
	return validID(asString(body["operationId"])) && sourceSHAPattern.MatchString(asString(body["sourceSha"]))
}

// Capture the failed operation and the restart fence together. The worker checks
// the same receipt again before any in-place change to the retained pod.
func RestorePredecessor(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, op, id string, attempt map[string]any) (map[string]any, error) {
	previous, e := tx.Journal.GetOperation(ctx, id)
	if e != nil {
		return nil, e
	}
	if previous == nil || previous.Kind != "restart-gateway" || previous.Status != "failed" || previous.CompletedAt == nil || *previous.CompletedAt <= 0 || previous.CancellationRequestedAt != nil || previous.RestoreRuntimeRecovery != nil || previous.Input["gatewayId"] != root.GatewayID {
		return nil, sourcerecovery.ErrConflict
	}
	input := rebuildMap(previous.Input["restoreRecovery"])
	fence := root.RuntimeRestartFence
	t := rebuildMap(fence["target"])
	if attempt == nil || input["operationId"] != op || !sourcerecovery.Same(input["reauthorize"], attempt) || fence["kind"] != "restore-recovery" || fence["attemptId"] != id || fence["gatewayId"] != root.GatewayID || fence["phase"] != "dispatched" || t["restoreOperationId"] != op || !sourcerecovery.Same(t["images"], input["images"]) {
		return nil, sourcerecovery.ErrConflict
	}
	return map[string]any{"operationId": id, "input": previous.Input, "completedAt": *previous.CompletedAt, "fence": fence}, nil
}

func handleRecoverGatewayRestore(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, gw := r.Context(), r.PathValue("id")
		body, e := decodeJSONObjectBody(r)
		if e != nil || !restoreRequest(body) {
			writeClientError(w, 400, errInvalidRequest, "sourceSha and restore operationId are required")
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]any{"error": "operator required"})
			return
		}
		if deps.ReleaseAuthority == nil {
			writeJSON(w, 503, map[string]any{"error": "immutable build manifests are unavailable"})
			return
		}
		sha, op := asString(body["sourceSha"]), asString(body["operationId"])
		release, e := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sha)
		if e != nil || release == nil || release.SourceSHA != sha {
			writeJSON(w, 502, map[string]any{"error": "restore release unavailable"})
			return
		}
		images, e := RecoveryImages(release.Payload)
		if e != nil {
			writeJSON(w, 409, map[string]any{"error": "immutable gateway and edge images required"})
			return
		}
		recovery := map[string]any{"operationId": op, "sourceSha": sha, "images": images}
		var desired int
		e = deps.Store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "restore-recovery.preview"}, func(tx *platformstate.Store) error {
			root, err := tx.Gateways.GetRoot(ctx, gw)
			if err != nil {
				return err
			}
			if root == nil || root.GatewayClass != "shared" || root.DesiredStatus == "retired" {
				return sourcerecovery.ErrConflict
			}
			desired = root.DesiredRelease
			if attempt := asString(body["reauthorizeAttemptId"]); attempt != "" {
				prev, err := tx.Journal.GetOperation(ctx, op)
				if err != nil {
					return err
				}
				if prev == nil || prev.RestoreAttempt["attemptId"] != attempt || prev.RestoreAttempt["gatewayId"] != gw {
					return sourcerecovery.ErrConflict
				}
				recovery["reauthorize"] = prev.RestoreAttempt
				if id := asString(body["supersedeRecoveryId"]); id != "" {
					recovery["supersede"], err = RestorePredecessor(ctx, tx, root, op, id, prev.RestoreAttempt)
					return err
				}
			}
			return nil
		})
		if e != nil {
			writeJSON(w, 409, map[string]any{"error": "Shared gateway or retained restore attempt changed"})
			return
		}
		input := map[string]any{"gatewayId": gw, "restoreRecovery": recovery}
		audit := MutationInput{Req: r, What: "recover fenced Shared restore runtime", Why: adminFleetRequestReason, Target: map[string]any{"gatewayId": gw, "operationId": op}, PreActionStatus: map[string]any{"desiredRelease": desired}, Mutation: input}
		respondMutationOutcome(w, r, deps.Auditor, audit, 202, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			id, err := deps.Store.Journal.EnqueueOperation(ctx, map[string]any{"kind": "restart-gateway", "status": "pending", "createdBy": actor.UID, "createdAt": deps.Now().UnixMilli(), "gatewayId": gw, "input": input, "steps": []any{}})
			return map[string]any{"operationId": id, "gatewayId": gw, "sourceSha": sha}, MutationClassification{}, err
		})
	}
}
