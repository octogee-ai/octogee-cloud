package adminapi

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func cancelRefusal(err error) error {
	var refused *migration.CancelRefusal
	if errors.As(err, &refused) {
		return sharedRefusal(refused.Code, refused.Reason)
	}
	return err
}

func observedPodUIDs(d kube.GatewayPodDiagnostics) []string {
	uids := []string{}
	for _, p := range d.Pods {
		if p.UID != nil && *p.UID != "" && !p.Deleting {
			uids = append(uids, *p.UID)
		}
	}
	return uids
}

func checkCancelPods(r *http.Request, deps *ServerDeps, plan migration.CancelPlan) error {
	if !plan.Started || !plan.Quiesced && !plan.TargetPod {
		return nil
	}
	observe := func(id string) ([]string, error) {
		if deps.ObserveGatewayPods == nil {
			return nil, sharedRefusal("pods-unobserved", "this controller cannot observe gateway pods")
		}
		d, err := deps.ObserveGatewayPods(r.Context(), id)
		if err != nil || d.Error != "" || d.Status == kube.PodStatusUnknown || d.Status == "" {
			return nil, sharedRefusal("pods-unobserved", "the pods of "+id+" could not be observed")
		}
		return observedPodUIDs(d), nil
	}
	if plan.Quiesced {
		uids, err := observe(plan.From)
		if err != nil {
			return err
		}
		if !slices.Contains(uids, plan.SourcePodUID) {
			return sharedRefusal("source-replaced-after-quiesce", "the source pod was replaced after the source was quiesced; it may no longer hold the home, so the move cannot roll back")
		}
	}
	if plan.TargetPod {
		uids, err := observe(plan.To)
		if err != nil {
			return err
		}
		if len(uids) == 0 {
			return sharedRefusal("target-pod-missing", "the target gateway has no pod to release the copy; cancel once its pod is back")
		}
	}
	return nil
}

func handleCancelMove(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		reason, _ := body["reason"].(string)
		reason = strings.TrimSpace(reason)
		if reason == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a reason is required to cancel a move"})
			return
		}
		op, err := deps.Store.Journal.GetOperation(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if op == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "operation does not exist"})
			return
		}
		accepted := map[string]any{"operationId": id, "cancelled": true}
		if migration.Cancelled(*op) {
			writeJSON(w, http.StatusAccepted, accepted)
			return
		}
		var plan migration.CancelPlan
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.cancel-move.plan", ReadOnly: true}, func(tx *platformstate.Store) error {
			var e error
			plan, e = migration.PlanCancel(ctx, tx, *op)
			return e
		})
		if err == nil {
			err = checkCancelPods(r, deps, plan)
		}
		if RespondAuditOrRefusalError(w, cancelRefusal(err)) {
			return
		}
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		input := MutationInput{
			Req:              r,
			What:             "cancel a move that has not committed",
			Why:              reason,
			Target:           map[string]any{"operationId": id},
			PreActionStatus:  map[string]any{"status": op.Status, "steps": op.Steps},
			Mutation:         map[string]any{"kind": "cancel-move", "operationId": id, "revision": op.Revision},
			IdempotencyScope: "cancel-move:" + id + ":" + op.Revision,
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			note := map[string]any{"cancelledBy": actorUID, "cancelReason": reason, "cancelAuditId": claim.AuditID}
			e := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.cancel-move"}, func(tx *platformstate.Store) error {
				return migration.ApplyCancel(ctx, tx, *op, plan, deps.Now().UnixMilli(), note)
			})
			if e != nil {
				e = cancelRefusal(e)
				return nil, MutationClassification{Outcome: "failed", Error: e.Error()}, e
			}
			return accepted, MutationClassification{Outcome: "completed"}, nil
		})
	}
}
