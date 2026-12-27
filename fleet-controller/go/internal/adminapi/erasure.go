package adminapi

import (
	"errors"
	"maps"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func scheduleUserDeletion(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]string{"error": "Admin access required"})
			return
		}
		if !isValidAddressableID(uid) {
			writeClientError(w, 400, errInvalidRequest, "invalid uid")
			return
		}
		body, err := decodeJSONObjectBody(r)
		immediate, valid := body["eraseNow"].(bool)
		if _, present := body["eraseNow"]; err != nil || present && !valid {
			writeClientError(w, 400, errInvalidRequest, "eraseNow must be a boolean")
			return
		}
		if deps.Store == nil || deps.Auditor == nil || deps.Auditor.Store == nil {
			writeClientError(w, 503, "unavailable", "deletion service is not configured")
			return
		}
		u, err := deps.Store.Users.Get(r.Context(), uid)
		if err != nil {
			writeClientError(w, 500, errInternalError, "user lookup failed")
			return
		}
		if u == nil {
			writeJSON(w, 404, map[string]string{"error": errUserNotFound, "uid": uid})
			return
		}
		var previous any
		if u.AccountLifecycle != nil {
			previous = u.AccountLifecycle.Status
		}
		mutation := MutationInput{Req: r, What: "schedule user deletion", Why: adminFleetRequestReason, Target: map[string]any{"uid": uid}, PreActionStatus: map[string]any{"lifecycleStatus": previous}, Mutation: map[string]any{"kind": "schedule-user-deletion", "uid": uid, "eraseNow": immediate}}
		respondMutationOutcome(w, r, deps.Auditor, mutation, http.StatusAccepted, nil, func(_ AuditClaim) (platformstate.DeletionPlan, MutationClassification, error) {
			plan, err := deps.Store.ScheduleCustomerDeletion(r.Context(), platformstate.DeletionRequest{UID: uid, Actor: actor.UID, Now: deps.Now().UnixMilli(), EraseNow: immediate})
			if err != nil {
				var conflict *platformstate.DeletionConflictError
				switch {
				case errors.Is(err, platformstate.ErrDeletionMissing):
					err = &HTTPRefusalError{Status: 404, Body: map[string]any{"error": err.Error()}}
				case errors.As(err, &conflict):
					body := map[string]any{"error": conflict.Error()}
					maps.Copy(body, conflict.Details)
					err = &HTTPRefusalError{Status: 409, Body: body}
				case errors.Is(err, platformstate.ErrDeletionConflict):
					err = &HTTPRefusalError{Status: 409, Body: map[string]any{"error": err.Error()}}
				}
				return plan, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return plan, MutationClassification{Outcome: "completed"}, nil
		})
	}
}
