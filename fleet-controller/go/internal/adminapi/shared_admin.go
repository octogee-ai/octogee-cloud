package adminapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type sharedAction func(context.Context, *platformstate.Store, int64, bool) (map[string]any, error)

// Run the same placement and ownership checks in a read-only preview and at commit.
func runSharedAction(w http.ResponseWriter, deps *ServerDeps, input MutationInput, action sharedAction) {
	ctx := input.Req.Context()
	apply := func(dry bool) (out map[string]any, err error) {
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin." + asString(input.Mutation["kind"]), ReadOnly: dry}, func(tx *platformstate.Store) error {
			if e := checkClientPlacement(ctx, tx); e != nil {
				return e
			}
			var e error
			out, e = action(ctx, tx, deps.Now().UnixMilli(), dry)
			return e
		})
		return
	}
	respondMutationOutcome(w, input.Req, deps.Auditor, input, 200, func() (bool, int, any, error) {
		_, e := apply(true)
		return false, 0, nil, e
	}, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
		result, e := apply(false)
		return result, MutationClassification{}, e
	})
}

func sharedRefusal(code, reason string) error {
	return &HTTPRefusalError{Status: 409, Body: map[string]any{"code": "precondition-failed", "reasonCode": code, "error": reason}}
}

func handleSupersedeDrain(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, e := decodeJSONObjectBody(r)
		id := r.PathValue("operationId")
		gen := rollbackNumber(b["generation"])
		if e != nil || gen < 1 {
			writeClientError(w, 400, errInvalidRequest, "expected lease generation")
			return
		}
		m := map[string]any{"operationId": id, "generation": gen, "kind": "supersede-shared-drain-move"}
		for _, key := range []string{"uid", "slug", "fromGatewayId", "toGatewayId", "leaseId", "targetGatewayId", "activationOperationId"} {
			v := strings.TrimSpace(asString(b[key]))
			if v == "" {
				writeClientError(w, 400, errInvalidRequest, key+" is required")
				return
			}
			if key == "slug" {
				key = "builderSlug"
			}
			m[key] = v
		}
		audit := MutationInput{Req: r, What: "supersede pending shared drain move", Why: fmt.Sprintf("activation lease %s generation %d moves the user to %s", m["leaseId"], gen, m["targetGatewayId"]), Target: map[string]any{"gatewayId": m["fromGatewayId"], "uid": m["uid"]}, PreActionStatus: map[string]any{"status": "pending", "leaseId": m["leaseId"], "generation": gen}, Mutation: m}
		runSharedAction(w, deps, audit, func(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
			op, e := tx.Journal.GetOperation(ctx, id)
			if e != nil {
				return nil, e
			}
			refuse := func(msg string) (map[string]any, error) {
				return nil, sharedRefusal("drain-move-not-supersedable", msg)
			}
			if op == nil || op.Kind != "migrate-user" || ptrStringValue(op.Origin) != "automatic" || ptrStringValue(op.CreatedBy) != placementActor || op.Input["uid"] != m["uid"] || op.Input["userSlug"] != m["builderSlug"] || op.Input["fromGatewayId"] != m["fromGatewayId"] || op.Input["toGatewayId"] != m["toGatewayId"] || op.Input["source"] != placementSource {
				return refuse("placement identity changed")
			}
			if s := op.SupersededBy; op.Status == "failed" && s["kind"] == "builder-activation" && s["leaseId"] == m["leaseId"] && rollbackNumber(s["generation"]) == gen && s["targetGatewayId"] == m["targetGatewayId"] && s["operationId"] == m["activationOperationId"] {
				return map[string]any{"operationId": id, "outcome": "already-superseded"}, nil
			}
			if op.Status != "pending" || op.StartedAt != nil || op.FirstStartedAt != nil || op.CompletedAt != nil || op.Attempts != nil || op.ResumeCount != nil || len(op.AttemptHistory)+len(op.Steps) != 0 || op.CutoverCommittedAt != nil || op.UserMigrationV2 != nil || op.CancellationRequestedAt != nil || op.SourceTransferExecution != nil || op.SchedulerHandoff != nil || op.SupersededBy != nil {
				return refuse("drain move was already claimed")
			}
			u, e := tx.Users.Get(ctx, asString(m["uid"]))
			if e != nil {
				return nil, e
			}
			if u == nil || u.Gateway == nil || u.Gateway.GatewayID != m["fromGatewayId"] || u.ActivationLease["status"] != "provisioning" || u.ActivationLease["leaseId"] != m["leaseId"] || rollbackNumber(u.ActivationLease["generation"]) != gen || u.ActivationLease["targetGatewayId"] != m["targetGatewayId"] {
				return refuse("provisioning lease changed")
			}
			source, e := tx.Gateways.GetRoot(ctx, u.Gateway.GatewayID)
			if e != nil {
				return nil, e
			}
			if source == nil || source.GatewayClass != "shared" || source.DesiredStatus != "draining" {
				return refuse("source is no longer draining")
			}
			if !dry {
				receipt := map[string]any{"kind": "builder-activation", "leaseId": m["leaseId"], "generation": gen, "targetGatewayId": m["targetGatewayId"], "operationId": m["activationOperationId"], "at": now}
				reason := fmt.Sprintf("superseded before claim by user activation lease %s generation %d (operation %s)", m["leaseId"], gen, m["activationOperationId"])
				e = tx.Journal.PatchOperation(ctx, id, map[string]any{"status": "failed", "completedAt": now, "expireAt": now + (30 * 24 * time.Hour).Milliseconds(), "rolledBack": false, "error": reason, "supersededBy": receipt, "waitingOn": platformstate.Clear, "nextAttemptAt": platformstate.Clear, "queuedAt": platformstate.Clear}, &platformstate.OperationFence{Revision: op.Revision})
			}
			return map[string]any{"operationId": id, "outcome": "superseded"}, e
		})
	}
}
