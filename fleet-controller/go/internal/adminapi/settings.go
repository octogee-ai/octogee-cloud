package adminapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func currentAutoscaling(cfg *platformstate.OrchestratorConfig) platformstate.SharedGatewayAutoscalingConfig {
	if cfg != nil && cfg.SharedGatewayAutoscaling != nil {
		return *cfg.SharedGatewayAutoscaling
	}
	return platformstate.SharedGatewayAutoscalingConfig{Enabled: true, BuildersPerGateway: 10}
}

func currentIdle(cfg *platformstate.OrchestratorConfig) map[string]any {
	idle := int64(15 * time.Minute / time.Millisecond)
	if cfg != nil && cfg.DisposableGatewayIdleMs != nil {
		idle = *cfg.DisposableGatewayIdleMs
	}
	if idle < 0 || idle > 9007199254740991 {
		return nil
	}
	return map[string]any{"disposableGatewayIdleMs": idle}
}

func parseFleetSetting(w http.ResponseWriter, r *http.Request, autoscale bool) (MutationInput, bool) {
	input := MutationInput{Req: r, Why: adminFleetRequestReason}
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if dec.Decode(&fields) != nil || dec.Decode(new(any)) != io.EOF {
		return input, false
	}
	if autoscale {
		var enabled *bool
		var capacity int
		if len(fields) != 2 || json.Unmarshal(fields["enabled"], &enabled) != nil || enabled == nil || json.Unmarshal(fields["usersPerGateway"], &capacity) != nil || capacity < 2 || capacity > 2147483647 {
			return input, false
		}
		input.What = "set shared pool autoscaling"
		input.Mutation = map[string]any{"kind": "set-shared-gateway-autoscaling", "autoscaling": map[string]any{"enabled": *enabled, "buildersPerGateway": capacity}}
	} else {
		var ms *int64
		if len(fields) != 1 || json.Unmarshal(fields["disposableGatewayIdleMs"], &ms) != nil || ms == nil || *ms < 0 || *ms > 9007199254740991 {
			return input, false
		}
		input.What = "set platform gateway idle return duration"
		input.Target = map[string]any{"configPath": "config/orchestrator"}
		input.Mutation = map[string]any{"disposableGatewayIdleMs": *ms}
	}
	return input, true
}

func handleFleetSettings(deps *ServerDeps, autoscale bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		fail := func() { writeJSON(w, 500, map[string]any{"error": errInternalError}) }
		if deps.Store == nil {
			fail()
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			cfg, err := deps.Store.Config.GetOrchestrator(ctx)
			if err != nil {
				fail()
				return
			}
			idle := currentIdle(cfg)
			if idle == nil {
				fail()
				return
			}
			writeJSON(w, 200, idle)
			return
		}
		if r.Method != http.MethodPatch {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		input, ok := parseFleetSetting(w, r, autoscale)
		if !ok {
			writeJSON(w, 400, map[string]any{"error": "invalid fleet setting"})
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]any{"error": "actor required"})
			return
		}
		scopedKey := newUUIDLike()
		if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
			scopedKey = key + ":" + input.What
		}
		id := auditDocumentID(scopedKey)
		claim := AuditClaim{AuditID: id, ClaimID: newUUIDLike(), ExternalIdempotencyKey: id}
		preview := IsDryRunRequest(r)
		// Both changes live in PostgreSQL. Commit the claim, setting and completion
		// together so a crash can never leave an unjournaled change or a stuck claim.
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.settings"}, func(tx *platformstate.Store) error {
			cfg, err := tx.Config.GetOrchestrator(ctx)
			if err != nil {
				return err
			}
			now := deps.Now().UnixMilli()
			patch := input.Mutation
			if autoscale {
				roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
				if err != nil {
					return err
				}
				_, ids := sharedPoolConfig(roots)
				input.Target = map[string]any{"sharedGatewayIds": ids}
				input.PreActionStatus = map[string]any{"sharedGatewayAutoscaling": currentAutoscaling(cfg)}
				patch = map[string]any{"sharedGatewayAutoscaling": input.Mutation["autoscaling"], "placementUpdatedAt": now, "placementUpdatedBy": actor.UID}
			} else {
				input.PreActionStatus = currentIdle(cfg)
				if input.PreActionStatus == nil {
					// Keep the exact rejected value without rounding in JSON clients.
					input.PreActionStatus = map[string]any{"invalidDisposableGatewayIdleMs": strconv.FormatInt(*cfg.DisposableGatewayIdleMs, 10)}
				}
			}
			if preview {
				return nil
			}
			return commitSettings(ctx, tx, input, actor.UID, scopedKey, claim, now, patch)
		})
		if err != nil {
			// A concurrent insert can win after the transaction's initial snapshot.
			if !preview && writeSettingsConflict(w, deps, input, id) {
				return
			}
			fail()
			return
		}
		if preview {
			WriteDryRunResponse(w, BuildDryRunPlan(input))
			return
		}
		if autoscale {
			writeJSON(w, 200, map[string]any{"auditId": id})
			return
		}
		writeJSON(w, 200, input.Mutation)
	}
}

func commitSettings(ctx context.Context, tx *platformstate.Store, input MutationInput, uid, key string, claim AuditClaim, now int64, patch map[string]any) error {
	if err := createAuditClaim(ctx, tx, input, uid, key, claim, now); err != nil {
		return err
	}
	if err := tx.Config.PatchOrchestrator(ctx, patch, ""); err != nil {
		return err
	}
	return tx.Journal.PatchAudit(ctx, claim.AuditID, map[string]any{"status": "completed", "lifecycleStage": "action-completed", "outcome": "completed", "completedAt": now, "expireAt": now + int64(30*24*time.Hour/time.Millisecond)}, &platformstate.OperationAuditFence{Statuses: []string{"in-progress"}, HasActionClaimID: true, ActionClaimID: &claim.ClaimID})
}

// Include the first committed audit even if a retry failed a later revision
// check or lost a race inserting the idempotency key.
func writeSettingsConflict(w http.ResponseWriter, deps *ServerDeps, input MutationInput, id string) bool {
	ctx := input.Req.Context()
	if existing, lookupErr := deps.Store.Journal.GetAudit(ctx, id); lookupErr == nil && existing != nil {
		status := existing["status"]
		code, message := "idempotency_replay", "fleet mutation already recorded"
		digest, digestErr := auditFingerprint(input)
		if digestErr != nil {
			writeJSON(w, 500, map[string]any{"error": errInternalError})
			return true
		}
		if old, ok := existing["mutation_fingerprint"].(string); ok && old != "" && old != digest {
			code, message = "idempotency_conflict", "different fleet mutation already recorded for this Idempotency-Key"
		}
		writeJSON(w, 409, map[string]any{"code": code, "error": message, "auditId": id, "status": status, "details": map[string]any{"auditId": id, "status": status}})
		return true
	}

	return false
}
