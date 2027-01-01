package platformstate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
)

type DeletionRequest struct {
	UID, Actor     string
	ProductContext map[string]any
	Now            int64
	EraseNow       bool
}

type DeletionPlan struct {
	Status                string  `json:"status"`
	DeletionID            string  `json:"deletionId"`
	SuspensionOperationID string  `json:"suspensionOperationId,omitempty"`
	ErasureOperationID    string  `json:"erasureOperationId"`
	EraseAfter            int64   `json:"eraseAfter"`
	Slug                  *string `json:"slug"`
}

var (
	ErrDeletionMissing  = errors.New("user not found")
	ErrDeletionConflict = errors.New("Cleanup already in progress")
)

const stoppedTeardownRefusal = "a cloud teardown of this user stopped part way and left it erasing; retry its deprovision-user operation to finish it"

type DeletionConflictError struct {
	Reason        string
	WorkspaceBusy bool
	Details       map[string]any
}

func (e *DeletionConflictError) Error() string {
	if e.Reason == "" {
		return ErrDeletionConflict.Error()
	}
	return e.Reason
}

func (e *DeletionConflictError) Unwrap() error {
	return ErrDeletionConflict
}

func optionalDeletionID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func VerificationOwnerDigest(deletionID, uid string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]string{deletionID, uid})
	return fmt.Sprintf("%x", sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n"))))
}

func (j UserDeletionJob) ReceiptFor(uid string) string {
	if uid == "" || j.DeletionID == "" {
		return ""
	}
	if j.Status != "verified" {
		if j.UID != nil && *j.UID == uid {
			return "pending"
		}
		return ""
	}
	if j.VerificationOwnerDigest == nil || *j.VerificationOwnerDigest != VerificationOwnerDigest(j.DeletionID, uid) || j.ArchiveID == nil || *j.ArchiveID == "" || j.CompletedAt == nil || j.VerifiedAt == nil {
		return ""
	}
	return "verified"
}

func (s *Store) ScheduleCustomerDeletion(ctx context.Context, q DeletionRequest) (DeletionPlan, error) {
	if q.UID == "" || q.Actor == "" || q.Now <= 0 {
		return DeletionPlan{}, ErrDeletionConflict
	}
	id, suspend, erase := MintOperationID(), MintOperationID(), MintOperationID()
	if q.ProductContext == nil {
		q.ProductContext = map[string]any{}
	}
	var plan DeletionPlan
	err := s.Transaction(ctx, TransactionOptions{Label: "admin.fleet.claimCustomerDeletion"}, func(tx *Store) error {
		u, err := tx.Users.Get(ctx, q.UID)
		if err != nil {
			return err
		}
		if u == nil {
			return ErrDeletionMissing
		}
		if u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
			return ErrDeletionConflict
		}
		if lc := u.AccountLifecycle; lc != nil && (lc.Status == "deletion_scheduled" || lc.Status == "erasing") {
			if q.EraseNow && lc.Status == "deletion_scheduled" {
				if lc.DeletionID == "" {
					return &DeletionConflictError{Reason: "Scheduled deletion is missing its deletion id"}
				}
				plan, err = tx.accelerateErasure(ctx, q, u)
				return err
			}
			conflict := &DeletionConflictError{Details: map[string]any{"deletionId": optionalDeletionID(lc.DeletionID)}}
			if lc.Status == "erasing" && lc.DeletionID == "" {
				conflict.Reason = stoppedTeardownRefusal
			}
			return conflict
		}
		after := q.Now
		if !q.EraseNow {
			after += 90 * 86400000
		}
		plan = DeletionPlan{Status: "deletion_scheduled", DeletionID: id, SuspensionOperationID: suspend, ErasureOperationID: erase, EraseAfter: after, Slug: u.Slug}
		return tx.ClaimDeletion(ctx, u, q, plan)
	})
	if err != nil {
		return DeletionPlan{}, err
	}
	return plan, nil
}

// ClaimDeletion applies an admitted admin or self-service deletion in the
// caller's transaction, preserving the prior gateway for suspension.
func (tx *Store) ClaimDeletion(ctx context.Context, u *PlatformUserRecord, q DeletionRequest, plan DeletionPlan) error {
	if !tx.Transactional() || u.UID != q.UID {
		return ErrDeletionConflict
	}
	ops, err := tx.Journal.ListActiveOperationsForUID(ctx, u.UID)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.Kind == "suspend-user" || op.Kind == "erase-user" || op.Kind == "deprovision-user" {
			return &DeletionConflictError{Details: map[string]any{"operationId": op.ID}}
		}
	}
	var gateway *string
	if u.Gateway != nil {
		gateway = &u.Gateway.GatewayID
	} else {
		root, err := tx.Gateways.SettledGateway(ctx, u)
		if errors.Is(err, ErrUnsettledPlacement) {
			return ErrDeletionConflict
		}
		if err != nil {
			return err
		}
		if root != nil {
			gateway = &root.GatewayID
		}
	}
	id, suspend, erase, after := plan.DeletionID, plan.SuspensionOperationID, plan.ErasureOperationID, plan.EraseAfter
	if err := tx.cancelQueuedMigrations(ctx, ops, id, q.Now); err != nil {
		return err
	}
	patch := map[string]any{"accountLifecycle": map[string]any{"status": "deletion_scheduled", "deletionId": id, "suspendedAt": q.Now, "eraseAfter": after}}
	if gateway != nil {
		patch["gateway"] = map[string]any{"gatewayId": Clear, "gatewayAssignedAt": Clear, "gatewayProfile": Clear, "controlUiEnabled": Clear}
		if err := tx.Gateways.DeleteAssignment(ctx, *gateway, u.UID, nil); err != nil {
			return err
		}
	}
	if err := tx.Users.Patch(ctx, u.UID, patch, &UserFence{Revision: u.Revision}); err != nil {
		return err
	}
	job := map[string]any{"deletionId": id, "version": 1, "uid": u.UID, "slug": u.Slug, "status": "suspension_pending", "requestedBy": q.Actor, "requestedAt": q.Now, "eraseAfter": after, "currentGatewayId": gateway, "suspensionOperationId": suspend, "erasureOperationId": erase, "productContext": q.ProductContext}
	if err := tx.Jobs.CreateDeletion(ctx, job); err != nil {
		return err
	}
	for _, item := range []struct{ kind, key string }{{"suspend-user", suspend}, {"erase-user", erase}} {
		rec := map[string]any{"id": item.key, "kind": item.kind, "status": "pending", "createdBy": q.Actor, "createdAt": q.Now, "startedAt": nil, "completedAt": nil, "input": map[string]any{"uid": u.UID, "deletionId": id}, "inputUid": u.UID, "steps": []any{}}
		if item.kind == "erase-user" {
			rec["nextAttemptAt"] = after
		}
		if err := tx.Journal.CreateOperation(ctx, rec); err != nil {
			return err
		}
	}
	return nil
}

func (tx *Store) accelerateErasure(ctx context.Context, q DeletionRequest, u *PlatformUserRecord) (DeletionPlan, error) {
	var empty DeletionPlan
	lc := u.AccountLifecycle
	job, err := tx.Jobs.GetDeletion(ctx, lc.DeletionID)
	if err != nil {
		return empty, err
	}
	if job == nil || job.ErasureOperationID == nil {
		return empty, &DeletionConflictError{Reason: "Scheduled deletion is missing its durable erasure operation", Details: map[string]any{"deletionId": lc.DeletionID}}
	}
	if job.UID == nil || *job.UID != q.UID || lc.SuspendedAt == nil {
		return empty, &DeletionConflictError{Details: map[string]any{"deletionId": lc.DeletionID}}
	}
	op, err := tx.Journal.GetOperation(ctx, *job.ErasureOperationID)
	if err != nil {
		return empty, err
	}
	if op == nil || op.Kind != "erase-user" || op.Input["uid"] != q.UID || op.Input["deletionId"] != job.DeletionID || (op.Status != "pending" && op.Status != "running") {
		return empty, &DeletionConflictError{Reason: "Scheduled erasure operation is not runnable", Details: map[string]any{"deletionId": lc.DeletionID, "erasureOperationId": *job.ErasureOperationID}}
	}
	after := min(job.EraseAfter, q.Now)
	lifecycle := map[string]any{"status": lc.Status, "deletionId": job.DeletionID, "eraseAfter": after, "suspendedAt": *lc.SuspendedAt}
	if err := tx.Users.Patch(ctx, q.UID, map[string]any{"accountLifecycle": lifecycle}, &UserFence{Revision: u.Revision}); err != nil {
		return empty, err
	}
	if err := tx.Jobs.PatchDeletion(ctx, job.DeletionID, map[string]any{"eraseAfter": after, "updatedAt": q.Now}, &UserDeletionJobFence{Revision: job.Revision}); err != nil {
		return empty, err
	}
	if err := tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"nextAttemptAt": q.Now}, &OperationFence{Revision: op.Revision}); err != nil {
		return empty, err
	}
	return DeletionPlan{Status: "erasure_requested", DeletionID: job.DeletionID, ErasureOperationID: op.ID, EraseAfter: after, Slug: u.Slug}, nil
}

// SuspendPlatformAccess runs inside the same transaction as the deletion
// claim. Never cancel a migration that crossed its handoff boundary.
func (s *Store) SuspendPlatformAccess(ctx context.Context, uid, deletionID string, now int64) error {
	tx := s.Users.session
	if !tx.Transactional() || uid == "" || deletionID == "" {
		return ErrDeletionConflict
	}
	u, err := s.Users.Get(ctx, uid)
	if err != nil {
		return err
	}
	if u == nil || u.Gateway != nil || u.AccountLifecycle == nil || u.AccountLifecycle.Status != "deletion_scheduled" || u.AccountLifecycle.DeletionID != deletionID || u.Fences.RestoreFence != nil {
		return ErrDeletionConflict
	}
	ops, err := s.Journal.ListActiveOperationsForUID(ctx, uid)
	if err != nil {
		return err
	}
	if err := s.cancelQueuedMigrations(ctx, ops, deletionID, now); err != nil {
		return err
	}
	for _, q := range []string{
		"UPDATE $schema.workspaces SET owner_active=false WHERE owner_uid=$1 AND owner_active",
		"UPDATE $schema.workspace_projects SET owner_active=false WHERE owner_uid=$1 AND owner_active",
		"DELETE FROM $schema.model_broker_gateway_tokens WHERE owner_uid=$1",
	} {
		if _, err := tx.ExecRaw(ctx, q, uid); err != nil {
			return err
		}
	}
	_, err = tx.ExecRaw(ctx, "UPDATE $schema.model_broker_tokens SET revoked=true, revoked_at=$2 WHERE owner_uid=$1 AND NOT revoked", uid, now)
	return err
}

func (s *Store) ArtifactWorkersDrained(ctx context.Context, uid string) (bool, error) {
	var ok bool
	err := s.Users.session.QueryRow(ctx, "customer-erasure.artifacts", `SELECT NOT EXISTS(
 SELECT 1 FROM $schema.chat_artifact_jobs WHERE owner_uid=$1 AND status='processing' AND
 (lease_expires_at IS NULL OR lease_expires_at::timestamptz > current_timestamp))`, uid).Scan(&ok)
	return ok, err
}

func (s *Store) cancelQueuedMigrations(ctx context.Context, ops []OperationRecord, deletionID string, now int64) error {
	for _, op := range ops {
		if op.Kind != "migrate-user" {
			continue
		}
		raw, _ := op.Input["uid"].(string)
		if op.MigrationBlocksDeletion() || (op.InputUID != nil && raw != "" && *op.InputUID != raw) {
			return &DeletionConflictError{WorkspaceBusy: true, Details: map[string]any{"operationId": op.ID}}
		}
		if err := s.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "completedAt": now, "error": "cancelled for account deletion", "cancelledByDeletionId": deletionID}, &OperationFence{Revision: op.Revision}); err != nil {
			return err
		}
	}
	return nil
}
