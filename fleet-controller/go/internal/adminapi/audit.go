package adminapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	AdminAPICapabilitiesHeader = "Admin-Api-Capabilities"
	AdminAPIDryRunCapability   = "dry-run"
	adminFleetRequestReason    = "admin fleet request"
)

type DryRunPlan struct {
	What            string         `json:"what"`
	Why             string         `json:"why"`
	Kind            *string        `json:"kind"`
	Target          map[string]any `json:"target"`
	PreActionStatus map[string]any `json:"preActionStatus"`
	Mutation        map[string]any `json:"mutation"`
	Forced          bool           `json:"forced"`
}

type MutationInput struct {
	Req              *http.Request
	What             string
	Why              string
	Target           map[string]any
	PreActionStatus  map[string]any
	Mutation         map[string]any
	Forced           bool
	IdempotencyScope string
}

type AuditClaim struct {
	AuditID                string
	ClaimID                string
	ExternalIdempotencyKey string
}

type IdempotencyError struct {
	AuditID string
	Status  string
	Message string
}

func (e *IdempotencyError) Error() string { return e.Message }

type MutationClassification struct {
	Outcome string
	Error   string
	Partial map[string]any
}

type HTTPRefusalError struct {
	Status int
	Body   map[string]any
}

func (e *HTTPRefusalError) Error() string {
	if msg, ok := e.Body["error"].(string); ok && msg != "" {
		return msg
	}
	return fmt.Sprintf("request refused (%d)", e.Status)
}

func IsDryRunRequest(r *http.Request) bool {
	return r.URL.Query().Get("dryRun") == "true"
}

func DryRunAdmitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(AdminAPICapabilitiesHeader, AdminAPIDryRunCapability)
		marker := r.URL.Query().Get("dryRun")
		if r.URL.Query().Has("dryRun") && marker != "true" && marker != "false" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dryRun must be true or false"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func refuseDryRun(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if IsDryRunRequest(r) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "this route does not answer dry runs"})
			return
		}
		next(w, r)
	}
}

func BuildDryRunPlan(input MutationInput) DryRunPlan {
	var kindPtr *string
	if kind, ok := input.Mutation["kind"].(string); ok && kind != "" {
		k := kind
		kindPtr = &k
	}
	target := input.Target
	if target == nil {
		target = map[string]any{}
	}
	pre := input.PreActionStatus
	if pre == nil {
		pre = map[string]any{}
	}
	mut := input.Mutation
	if mut == nil {
		mut = map[string]any{}
	}
	return DryRunPlan{
		What:            input.What,
		Why:             input.Why,
		Kind:            kindPtr,
		Target:          target,
		PreActionStatus: pre,
		Mutation:        mut,
		Forced:          input.Forced,
	}
}

func WriteDryRunResponse(w http.ResponseWriter, plan DryRunPlan) {
	writeJSON(w, http.StatusOK, map[string]any{
		"dryRun": true,
		"plans":  []DryRunPlan{plan},
	})
}

func newUUIDLike() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func auditDocumentID(idempotencyKey string) string {
	sum := sha256.Sum256([]byte(idempotencyKey))
	return "audit-" + hex.EncodeToString(sum[:])
}

type MutationAuditor struct {
	Store *platformstate.Store
	Now   func() time.Time
}

func RunAuditedMutation[T any](
	ctx context.Context,
	auditor *MutationAuditor,
	input MutationInput,
	dryRunCheck func(ctx context.Context) (handled bool, status int, body any, err error),
	action func(ctx context.Context, claim AuditClaim) (T, MutationClassification, error),
) (dryRunHandled bool, out T, err error) {
	if IsDryRunRequest(input.Req) {
		if dryRunCheck != nil {
			handled, status, body, err := dryRunCheck(ctx)
			if err != nil {
				return true, out, err
			}
			if handled {
				return true, out, &HTTPRefusalError{Status: status, Body: asMapOrWrap(body)}
			}
		}
		return true, out, nil
	}

	headerKey := strings.TrimSpace(input.Req.Header.Get("Idempotency-Key"))
	actorUID := "unknown"
	if actor, ok := ActorFromRequest(input.Req); ok && actor.UID != "" {
		actorUID = actor.UID
	}

	return recordMutation(ctx, auditor, input, actorUID, headerKey, action)
}
func auditFingerprint(input MutationInput) (string, error) {
	var mutation bytes.Buffer
	encoder := json.NewEncoder(&mutation)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(nonNilMap(input.Mutation)); err != nil {
		return "", err
	}
	mutSum := sha256.Sum256(bytes.TrimSuffix(mutation.Bytes(), []byte("\n")))
	return hex.EncodeToString(mutSum[:]), nil
}

func createAuditClaim(ctx context.Context, tx *platformstate.Store, input MutationInput, actorUID, scopedKey string, claim AuditClaim, nowMs int64) error {
	auditID, claimID := claim.AuditID, claim.ClaimID
	mutDigest, err := auditFingerprint(input)
	if err != nil {
		return err
	}
	existing, getErr := tx.Journal.GetAudit(ctx, auditID)
	if getErr != nil {
		return getErr
	}
	if existing != nil {
		existingStatus, _ := existing["status"].(string)
		existingHash, _ := existing["mutation_fingerprint"].(string)
		if existingHash != "" && existingHash != mutDigest {
			return &IdempotencyError{
				AuditID: auditID,
				Status:  existingStatus,
				Message: fmt.Sprintf("operation audit %s conflicts with its deterministic idempotency key", auditID),
			}
		}
		return &IdempotencyError{
			AuditID: auditID,
			Status:  existingStatus,
			Message: fmt.Sprintf("operation audit %s is already %s", auditID, existingStatus),
		}
	}

	doc := map[string]any{
		"id":             auditID,
		"recordType":     "audit",
		"lifecycleStage": "action-started", "aliasPlan": []any{},
		"schemaVersion":       1,
		"actor":               actorUID,
		"forced":              input.Forced,
		"what":                input.What,
		"why":                 input.Why,
		"target":              nonNilMap(input.Target),
		"preActionStatus":     nonNilMap(input.PreActionStatus),
		"mutation":            nonNilMap(input.Mutation),
		"mutationFingerprint": mutDigest,
		"status":              "in-progress",
		"actionClaimId":       claimID,
		"actionRecoveryCount": 0,
		"actionStartedAt":     nowMs,
		"createdAt":           nowMs,
	}
	if scopedKey != "" {
		doc["idempotencyKey"] = scopedKey
	}
	return tx.Journal.CreateAudit(ctx, doc)
}

func recordMutation[T any](ctx context.Context, auditor *MutationAuditor, input MutationInput, actorUID, headerKey string, action func(context.Context, AuditClaim) (T, MutationClassification, error)) (bool, T, error) {
	var out T
	var err error
	nowFn := time.Now
	if auditor != nil && auditor.Now != nil {
		nowFn = auditor.Now
	}
	nowMs := nowFn().UnixMilli()

	scopedKey := newUUIDLike()
	if headerKey != "" {
		scope := input.IdempotencyScope
		if scope == "" {
			scope = input.What
		}
		scopedKey = headerKey + ":" + scope
	}
	auditID := auditDocumentID(scopedKey)
	claimID := newUUIDLike()
	claim := AuditClaim{
		AuditID:                auditID,
		ClaimID:                claimID,
		ExternalIdempotencyKey: auditID,
	}

	if auditor == nil || auditor.Store == nil {
		res, _, err := action(ctx, claim)
		return false, res, err
	}

	err = auditor.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.audit.claim"}, func(tx *platformstate.Store) error {
		return createAuditClaim(ctx, tx, input, actorUID, scopedKey, claim, nowMs)
	})
	if err != nil {
		return false, out, err
	}

	res, classification, actionErr := action(ctx, claim)
	finishedMs := nowFn().UnixMilli()
	status := classification.Outcome
	if status == "" {
		if actionErr != nil {
			status = "failed"
		} else {
			status = "completed"
		}
	}
	outcome := status
	stage := "action-completed"
	if status == "partial" {
		stage = "action-partial"
		status = "completed"
	} else if status == "failed" {
		stage = "action-failed"
	}
	patch := map[string]any{"status": status, "lifecycleStage": stage, "outcome": outcome, "completedAt": finishedMs, "expireAt": finishedMs + int64(30*24*time.Hour/time.Millisecond)}
	if actionErr != nil && classification.Error == "" {
		patch["error"] = actionErr.Error()
	} else if classification.Error != "" {
		patch["error"] = classification.Error
	}
	if classification.Partial != nil {
		patch["partialOutcome"] = classification.Partial
	}
	finishErr := auditor.Store.Journal.PatchAudit(ctx, auditID, patch, &platformstate.OperationAuditFence{
		Statuses: []string{"in-progress"}, HasActionClaimID: true,
		ActionClaimID: &claimID,
	})

	return false, res, errors.Join(actionErr, finishErr)
}

func asMapOrWrap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{"result": v}
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func RespondAuditOrRefusalError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var refusal *HTTPRefusalError
	if errors.As(err, &refusal) {
		writeJSON(w, refusal.Status, refusal.Body)
		return true
	}
	var idem *IdempotencyError
	if errors.As(err, &idem) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   idem.Message,
			"auditId": idem.AuditID,
			"status":  idem.Status,
		})
		return true
	}
	return false
}
