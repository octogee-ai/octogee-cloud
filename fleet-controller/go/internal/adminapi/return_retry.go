package adminapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func beforeQuiesce(op *platformstate.OperationRecord) bool {
	if op.SchedulerHandoff != nil || op.SourceTransferExecution != nil || op.Input["durableRecovery"] != nil || op.Input["recoverSourceOnly"] != nil {
		return false
	}
	if len(op.Steps) == 1 {
		step, _ := op.Steps[0].(map[string]any)
		return step["name"] == "keys-sync-state" && step["status"] == "failed"
	}
	if len(op.Steps) != 0 {
		return false
	}
	msg := ptrStringValue(op.Error)
	switch msg {
	case "Live handoff requires the same verified OpenClaw build on source and target. Placement otherwise requires durable rebuild.",
		"PostgreSQL agent handoff requires the same fully identified OpenClaw build on both Gateways; align their runtime pins before moving state":
		return true
	}
	from, to := asString(op.Input["fromGatewayId"]), asString(op.Input["toGatewayId"])
	for _, prefix := range []string{"source gateway " + from + " is not migration-ready (", "source gateway " + from + " has no durable placement", "target gateway " + to + " is not migration-ready (", "target gateway " + to + " has no durable placement", "placement rejected for " + to + ": "} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return (strings.HasPrefix(msg, "/scheduler/"+from+": 500 ") || strings.HasPrefix(msg, "/scheduler/"+to+": 500 ")) && strings.Contains(msg, "OpenClaw workspace identities are not initialized for this boot")
}

func rearmableReturn(op *platformstate.OperationRecord, uid, from string) bool {
	if op == nil || op.Kind != "migrate-user" || op.Status != "failed" && op.Status != "rolled-back" || op.RolledBack == nil || op.UserMigrationV2 != nil || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil || op.SupersededBy != nil {
		return false
	}
	to := asString(op.Input["toGatewayId"])
	return ptrStringValue(op.Origin) == "automatic" && ptrStringValue(op.CreatedBy) == "glm-controller-placement-policy" && ptrStringValue(op.InputUID) == uid && to != "" && to != from && ptrStringValue(op.GatewayID) == to && op.Input["uid"] == uid && op.Input["fromGatewayId"] == from && op.Input["source"] == "builder-activation-lease" && (*op.RolledBack || beforeQuiesce(op))
}

// A rollback restores the original serving assignment. Check that it still
// belongs to this lease both at operator request and at placement admission.
func verifiedReturnRollback(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, a *platformstate.GatewayAssignment, op *platformstate.OperationRecord) bool {
	epoch, ok := parseJSONNumberInt64(u.ActivationLease["sourceAssignmentEpoch"])
	return ok && epoch >= 0 && epoch == int64(a.Epoch)-1 && root.RetirementClaim == nil &&
		ptrStringValue(a.UpdatedByOperationID) == op.ID && a.SharedSurgeForwardRecovery == nil &&
		migration.VerifyDisklessReturnRollback(ctx, tx, *root, op, u.UID, a.Slug) == nil
}

func handleReturnRetry(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]any{"error": "Authenticated operator required"})
			return
		}
		body, err := decodeJSONObjectBody(r)
		id, uid := asString(body["operationId"]), r.PathValue("uid")
		if err != nil || len(body) != 1 || strings.TrimSpace(id) == "" {
			writeJSON(w, 400, map[string]any{"error": "operationId is required"})
			return
		}
		apply := func(dry bool) error {
			ctx := r.Context()
			return deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.retryActivationLeaseReturn", ReadOnly: dry}, func(tx *platformstate.Store) error {
				conflict := func(msg string) error { return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": msg}} }
				u, err := tx.Users.Get(ctx, uid)
				if err != nil {
					return err
				}
				if u == nil {
					return &HTTPRefusalError{Status: 404, Body: map[string]any{"error": errUserNotFound, "uid": uid}}
				}
				ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
				if err != nil {
					return err
				}
				if len(ops) > 0 {
					return conflict("A migration for this user is already pending or running")
				}
				lease := u.ActivationLease
				from := asString(lease["targetGatewayId"])
				gen, valid := parseJSONNumberInt64(lease["generation"])
				if !valid || gen < 1 || gen > 9007199254740991 || from == "" || lease["status"] != "returning" || lease["returnOperationId"] != id || id != fmt.Sprintf("builder-return-%s-g%d", from, gen) || u.Gateway == nil || u.Gateway.GatewayID != from {
					return conflict("User return is no longer retryable")
				}
				root, err := tx.Gateways.GetRoot(ctx, from)
				if err != nil {
					return err
				}
				a, err := tx.Gateways.GetAssignment(ctx, from, uid)
				if err != nil {
					return err
				}
				op, err := tx.Journal.GetOperation(ctx, id)
				if err != nil {
					return err
				}
				if root == nil || root.GatewayClass != "isolated" || root.RetirementClaim != nil || ptrStringValue(root.OwnerUID) != uid || root.Allocation == nil || root.Allocation.Kind != "disposable-builder" || root.Allocation.ClaimedByUID != uid || root.Allocation.LeaseID != lease["leaseId"] || int64(root.Allocation.Generation) != gen || a == nil || a.State != "serving" || a.Slug != ptrStringValue(u.Slug) || !rearmableReturn(op, uid, from) {
					return conflict("User return no longer matches its original lease")
				}
				if root.Allocation.EphemeralHomeGiB != nil && op.StartedAt != nil {
					if !verifiedReturnRollback(ctx, tx, root, u, a, op) {
						return conflict("Diskless return has no verified pre-flush rollback")
					}
				}
				if dry {
					return nil
				}
				return tx.Journal.PatchOperation(ctx, id, map[string]any{"retryRequestedAt": deps.Now().UnixMilli(), "retryRequestedBy": actor.UID}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}})
			})
		}
		in := MutationInput{Req: r, What: "retry user activation lease return", Why: adminFleetRequestReason, Target: map[string]any{"uid": uid, "operationId": id}, PreActionStatus: map[string]any{}, Mutation: map[string]any{"kind": "retry-return-activation-lease", "uid": uid, "operationId": id}}
		respondMutationOutcome(w, r, deps.Auditor, in, 202, func() (bool, int, any, error) { return false, 0, nil, apply(true) }, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			if err := apply(false); err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"status": "return-retried", "operationId": id}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}
