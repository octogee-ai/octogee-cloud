package internalroutes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const retentionMs = int64(90 * 24 * time.Hour / time.Millisecond)

type deletionResult struct {
	code       int
	reason, id string
	eraseAfter int64
}

func (d PlatformStateAPIDeps) scheduleSelfDeletion(w http.ResponseWriter, r *http.Request) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	uid := r.PathValue("uid")
	product, _ := body["productContext"].(map[string]any)
	if product == nil {
		product = map[string]any{}
	}
	now := d.millis()
	result, err := d.Store.ScheduleDeletion(r.Context(), uid, product, now)
	if err != nil {
		var conflict *platformstate.FenceMismatchError
		if errors.As(err, &conflict) {
			server.WriteError(w, 409, "conflict")
			return
		}
		server.WriteError(w, 503, "deletion_schedule_failed")
		return
	}
	if result.code != 200 {
		server.WriteError(w, result.code, result.reason)
		return
	}
	if d.RevokeConnectorGrants != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if err := d.RevokeConnectorGrants(ctx, uid); err != nil {
			slog.Warn("connector provider revocation failed during self deletion", "deletionId", result.id)
		}
	}
	server.WriteJSON(w, 200, map[string]any{"status": "scheduled", "uid": uid, "deletionId": result.id, "scheduledAt": now, "eraseAfter": result.eraseAfter, "executeAfter": result.eraseAfter, "incompleteStep": nil})
}

func (a *FullPlatformStateAdapter) ScheduleDeletion(ctx context.Context, uid string, product map[string]any, now int64) (deletionResult, error) {
	id, suspend, erase := leaseUUID(), leaseUUID(), leaseUUID()
	after := now + retentionMs
	var out deletionResult
	err := a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.claimCustomerDeletion"}, func(tx *platformstate.Store) error {
		u, err := tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if u == nil {
			out = deletionResult{code: 404, reason: "not_found"}
			return nil
		}
		var previous any
		if u.AccountLifecycle != nil {
			previous = u.AccountLifecycle.Status
		}
		if previous == "deletion_scheduled" || previous == "erasing" {
			out = deletionResult{code: 409, reason: "conflict"}
			return nil
		}
		if u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil {
			out = deletionResult{code: 409, reason: "workspace_busy"}
			return nil
		}
		ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
		if err != nil {
			return err
		}
		for _, op := range ops {
			if op.MigrationBlocksDeletion() {
				out = deletionResult{code: 409, reason: "workspace_busy"}
				return nil
			}
			if op.Kind == "suspend-user" || op.Kind == "erase-user" {
				out = deletionResult{code: 409, reason: "conflict"}
				return nil
			}
		}
		if err := tx.CancelQueuedMigrations(ctx, uid, id, now); err != nil {
			return err
		}
		var gateway, slug any
		if u.Slug != nil {
			slug = *u.Slug
		}
		patch := map[string]any{"accountLifecycle": map[string]any{"status": "deletion_scheduled", "deletionId": id, "suspendedAt": now, "eraseAfter": after}}
		if u.Gateway != nil && u.Gateway.GatewayID != "" {
			gateway = u.Gateway.GatewayID
			patch["gateway"] = map[string]any{"gatewayId": platformstate.Clear, "gatewayAssignedAt": platformstate.Clear, "gatewayProfile": platformstate.Clear, "controlUiEnabled": platformstate.Clear}
		}
		if err := tx.Users.Patch(ctx, uid, patch, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			return err
		}
		if gateway != nil {
			if err := tx.Gateways.DeleteAssignment(ctx, u.Gateway.GatewayID, uid, nil); err != nil {
				return err
			}
		}
		job := map[string]any{"deletionId": id, "version": 1, "uid": uid, "slug": slug, "status": "suspension_pending", "requestedBy": uid, "requestedAt": now, "eraseAfter": after, "currentGatewayId": gateway, "suspensionOperationId": suspend, "erasureOperationId": erase, "productContext": product}
		if err := tx.Jobs.CreateDeletion(ctx, job); err != nil {
			return err
		}
		for _, item := range []struct{ kind, id string }{{"suspend-user", suspend}, {"erase-user", erase}} {
			op := map[string]any{"id": item.id, "kind": item.kind, "status": "pending", "createdBy": uid, "createdAt": now, "startedAt": nil, "completedAt": nil, "input": map[string]any{"uid": uid, "deletionId": id}, "inputUid": uid, "steps": []any{}}
			if item.kind == "erase-user" {
				op["nextAttemptAt"] = after
			}
			if err := tx.Journal.CreateOperation(ctx, op); err != nil {
				return err
			}
		}
		mutation := map[string]any{"kind": "schedule-user-deletion", "uid": uid, "eraseNow": false}
		raw, _ := json.Marshal(mutation)
		key := "self-deletion:" + id
		audit := map[string]any{
			"id": fmt.Sprintf("audit-%x", sha256.Sum256([]byte(key))), "idempotencyKey": key, "recordType": "audit", "schemaVersion": 1,
			"actor": uid, "forced": false, "what": "schedule user deletion", "why": "User account deletion request",
			"target": map[string]any{"uid": uid}, "preActionStatus": map[string]any{"lifecycleStatus": previous},
			"mutation": mutation, "mutationFingerprint": fmt.Sprintf("%x", sha256.Sum256(raw)), "aliasPlan": []any{},
			"actionClaimId": id, "actionStartedAt": now, "actionRecoveryCount": 0,
			"status": "completed", "lifecycleStage": "action-completed", "outcome": "completed",
			"createdAt": now, "completedAt": now, "expireAt": platformstate.JournalExpiry(now),
		}
		if err := tx.Journal.CreateAudit(ctx, audit); err != nil {
			return err
		}
		out = deletionResult{code: 200, id: id, eraseAfter: after}
		return nil
	})
	return out, err
}
