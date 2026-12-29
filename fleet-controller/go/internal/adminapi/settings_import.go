package adminapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type fleetImport struct {
	Environment string `json:"environment"`
	Revision    string `json:"revision"`
	Idle        *int64 `json:"disposableGatewayIdleMs,omitempty"`
	Auto        *struct {
		Enabled  *bool `json:"enabled"`
		Capacity int   `json:"buildersPerGateway"`
	} `json:"autoscaling,omitempty"`
}

func (v fleetImport) valid() bool {
	return v.Revision != "" && (v.Auto != nil || v.Idle != nil) &&
		(v.Idle == nil || *v.Idle >= 0 && *v.Idle <= 9007199254740991) &&
		(v.Auto == nil || v.Auto.Enabled != nil && v.Auto.Capacity >= 2 && v.Auto.Capacity <= 2147483647)
}

// This endpoint only fills unconfigured fields. Ordinary admin updates use the
// separate settings routes. Even explicitly saved defaults are authoritative.
func handleFleetImport(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		env := deps.ReleaseEnvironment
		fail := func() { writeJSON(w, 500, map[string]any{"error": errInternalError}) }
		if deps.Store == nil || (env != "test" && env != "prod") {
			fail()
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			w.WriteHeader(403)
			return
		}
		read := r.Method == http.MethodGet || r.Method == http.MethodHead
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		var v fleetImport
		if !read {
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if r.Method != http.MethodPatch || key == "" || dec.Decode(&v) != nil || dec.Decode(new(any)) != io.EOF || !v.valid() {
				writeJSON(w, 400, map[string]any{"error": "invalid conditional import"})
				return
			}
		}
		conflict := errors.New("fleet settings changed or already configured")
		input := MutationInput{Req: r, What: "import legacy fleet settings", Why: adminFleetRequestReason, Target: map[string]any{"configPath": "config/orchestrator", "environment": env}}
		input.Mutation = map[string]any{"import": v}
		scoped := key + ":" + input.What
		id := auditDocumentID(scoped)
		claim := AuditClaim{AuditID: id, ClaimID: newUUIDLike(), ExternalIdempotencyKey: id}
		var state map[string]any
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.settings.import"}, func(tx *platformstate.Store) error {
			cfg, err := tx.Config.GetStoredOrchestrator(ctx)
			if err != nil {
				return err
			}
			state = map[string]any{"environment": env, "revision": "absent"}
			if cfg != nil {
				state["revision"] = cfg.Revision
				if cfg.SharedGatewayAutoscaling != nil {
					state["autoscaling"] = cfg.SharedGatewayAutoscaling
				}
				if cfg.DisposableGatewayIdleMs != nil {
					state["disposableGatewayIdleMs"] = *cfg.DisposableGatewayIdleMs
				}
			}
			if read {
				return nil
			}
			if v.Environment != env || v.Revision != state["revision"] || (v.Auto != nil && state["autoscaling"] != nil) || (v.Idle != nil && state["disposableGatewayIdleMs"] != nil) {
				return conflict
			}
			now := deps.Now().UnixMilli()
			patch := map[string]any{}
			if v.Auto != nil {
				patch["sharedGatewayAutoscaling"] = map[string]any{"enabled": *v.Auto.Enabled, "buildersPerGateway": v.Auto.Capacity}
				patch["placementUpdatedAt"] = now
				patch["placementUpdatedBy"] = actor.UID
			}
			if v.Idle != nil {
				patch["disposableGatewayIdleMs"] = *v.Idle
			}
			input.PreActionStatus = state
			if IsDryRunRequest(r) {
				return nil
			}
			return commitSettings(ctx, tx, input, actor.UID, scoped, claim, now, patch)
		})
		if err != nil && !read && !IsDryRunRequest(r) && writeSettingsConflict(w, deps, input, id) {
			return
		}
		switch {
		case errors.Is(err, conflict):
			writeJSON(w, 409, map[string]any{"error": conflict.Error()})
		case err != nil:
			fail()
		case read:
			writeJSON(w, 200, state)
		case IsDryRunRequest(r):
			WriteDryRunResponse(w, BuildDryRunPlan(input))
		default:
			writeJSON(w, 200, map[string]any{"auditId": id})
		}
	}
}
