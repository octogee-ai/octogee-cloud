package platformstate

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"time"
)

const autoIDAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func MintOperationID() string {
	var b strings.Builder
	b.Grow(20)
	max := big.NewInt(int64(len(autoIDAlphabet)))
	for range 20 {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			b.WriteByte(autoIDAlphabet[0])
			continue
		}
		b.WriteByte(autoIDAlphabet[n.Int64()])
	}
	return b.String()
}

type OperationRecord struct {
	ID                                 string           `json:"id"`
	Kind                               string           `json:"kind"`
	Status                             string           `json:"status"`
	Origin                             *string          `json:"origin,omitempty"`
	CreatedBy                          *string          `json:"createdBy,omitempty"`
	CreatedAt                          int64            `json:"createdAt"`
	StartedAt                          *int64           `json:"startedAt"`
	FirstStartedAt                     *int64           `json:"firstStartedAt,omitempty"`
	LastResumedAt                      *int64           `json:"lastResumedAt,omitempty"`
	QueuedAt                           *int64           `json:"queuedAt,omitempty"`
	CompletedAt                        *int64           `json:"completedAt"`
	LastProgressAt                     *int64           `json:"lastProgressAt,omitempty"`
	NextAttemptAt                      *int64           `json:"nextAttemptAt,omitempty"`
	WaitingOn                          *string          `json:"waitingOn,omitempty"`
	Attempts                           *int             `json:"attempts,omitempty"`
	ResumeCount                        *int             `json:"resumeCount,omitempty"`
	Error                              *string          `json:"error,omitempty"`
	RolledBack                         *bool            `json:"rolledBack,omitempty"`
	Input                              map[string]any   `json:"input,omitempty"`
	Steps                              []any            `json:"steps"`
	AttemptHistory                     []any            `json:"attemptHistory,omitempty"`
	Output                             map[string]any   `json:"output,omitempty"`
	Progress                           []any            `json:"progress,omitempty"`
	GatewayID                          *string          `json:"gatewayId,omitempty"`
	InputUID                           *string          `json:"inputUid,omitempty"`
	UserMigrationV2                    map[string]any   `json:"userMigrationV2,omitempty"`
	SourceTransferExecution            map[string]any   `json:"sourceTransferExecution,omitempty"`
	SchedulerHandoff                   map[string]any   `json:"schedulerHandoff,omitempty"`
	SchedulerHandoffReleased           *bool            `json:"schedulerHandoffReleased,omitempty"`
	SchedulerHandoffReleasedAt         *int64           `json:"schedulerHandoffReleasedAt,omitempty"`
	SchedulerHandoffLost               *string          `json:"schedulerHandoffLost,omitempty"`
	CutoverCommittedAt                 *int64           `json:"cutoverCommittedAt,omitempty"`
	CancellationRequestedAt            *int64           `json:"cancellationRequestedAt,omitempty"`
	CancelledByDeletionID              *string          `json:"cancelledByDeletionId,omitempty"`
	RetryRequestedAt                   *int64           `json:"retryRequestedAt,omitempty"`
	RetryRequestedBy                   *string          `json:"retryRequestedBy,omitempty"`
	SupersededBy                       map[string]any   `json:"supersededBy,omitempty"`
	RestoreAttempt                     map[string]any   `json:"restoreAttempt,omitempty"`
	RestoreRuntimeRecovery             map[string]any   `json:"restoreRuntimeRecovery,omitempty"`
	SourceRuntimeRecovery              map[string]any   `json:"sourceRuntimeRecovery,omitempty"`
	SourceRecoverySupersededBy         *string          `json:"sourceRecoverySupersededBy,omitempty"`
	SourceRecoveryRequestedAt          *int64           `json:"sourceRecoveryRequestedAt,omitempty"`
	SourceRecoveryRequestedBy          *string          `json:"sourceRecoveryRequestedBy,omitempty"`
	NativeReturnSourceRecoveryReceipts []map[string]any `json:"nativeReturnSourceRecoveryReceipts,omitempty"`
	ForceDrainRequest                  map[string]any   `json:"forceDrainRequest,omitempty"`
	RolloutLane                        *string          `json:"rolloutLane,omitempty"`
	StallPark                          map[string]any   `json:"stallPark,omitempty"`
	ExpireAt                           *int64           `json:"expireAt,omitempty"`
	Revision                           string           `json:"revision"`
}

type OperationFence struct {
	Revision     string
	Statuses     []string
	HasStartedAt bool
	StartedAt    *int64
}

type OperationAuditFence struct {
	Revision           string
	Statuses           []string
	HasActionClaimID   bool
	ActionClaimID      *string
	HasActionStartedAt bool
	ActionStartedAt    *int64
}

var operationsTable = TableSpec{
	Table:      "operations",
	Aggregate:  "operation",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("kind", ColText),
		col("status", ColText),
		col("origin", ColText),
		col("createdBy", ColText),
		col("createdAt", ColBigint),
		col("startedAt", ColBigint, withNullAsNull()),
		col("firstStartedAt", ColBigint),
		col("lastResumedAt", ColBigint),
		col("queuedAt", ColBigint),
		col("completedAt", ColBigint, withNullAsNull()),
		col("lastProgressAt", ColBigint),
		col("nextAttemptAt", ColBigint),
		col("waitingOn", ColText),
		col("attempts", ColInteger),
		col("resumeCount", ColInteger),
		col("error", ColText),
		col("rolledBack", ColBoolean),
		col("input", ColJSONB),
		col("steps", ColJSONB),
		col("attemptHistory", ColJSONB),
		col("output", ColJSONB),
		col("progress", ColJSONB),
		col("gatewayId", ColText),
		col("inputUid", ColText),
		col("userMigrationV2", ColJSONB, withColumn("user_migration_v2")),
		col("sourceTransferExecution", ColJSONB),
		col("schedulerHandoff", ColJSONB),
		col("schedulerHandoffReleased", ColBoolean),
		col("schedulerHandoffReleasedAt", ColBigint),
		col("schedulerHandoffLost", ColText),
		col("cutoverCommittedAt", ColBigint),
		col("cancellationRequestedAt", ColBigint),
		col("cancelledByDeletionId", ColText),
		col("retryRequestedAt", ColBigint),
		col("retryRequestedBy", ColText),
		col("supersededBy", ColJSONB),
		col("restoreAttempt", ColJSONB),
		col("restoreRuntimeRecovery", ColJSONB),
		col("sourceRuntimeRecovery", ColJSONB),
		col("sourceRecoverySupersededBy", ColText),
		col("sourceRecoveryRequestedAt", ColBigint),
		col("sourceRecoveryRequestedBy", ColText),
		col("nativeReturnSourceRecoveryReceipts", ColJSONB),
		col("forceDrainRequest", ColJSONB),
		col("rolloutLane", ColText),
		col("stallPark", ColJSONB),
		col("expireAt", ColBigint),
	},
	ImmutableFields: []string{"id", "kind", "createdAt", "createdBy"},
}

var operationAuditsTable = TableSpec{
	Table:      "operation_audits",
	Aggregate:  "operation-audit",
	KeyColumns: []string{"id"},
	Constants:  map[string]any{"recordType": "audit"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("schemaVersion", ColInteger),
		col("status", ColText),
		col("lifecycleStage", ColText),
		col("idempotencyKey", ColText),
		col("mutationFingerprint", ColText),
		col("mutation", ColJSONB),
		col("actor", ColText),
		col("forced", ColBoolean),
		col("what", ColText),
		col("why", ColText),
		col("target", ColJSONB),
		col("preActionStatus", ColJSONB),
		col("aliasPlan", ColJSONB),
		col("aliasOutcomes", ColJSONB),
		col("releaseRollout", ColJSONB),
		col("testProvenance", ColJSONB),
		col("outcome", ColText),
		col("partialOutcome", ColJSONB),
		col("createdAt", ColBigint),
		col("actionClaimId", ColText),
		col("actionStartedAt", ColBigint),
		col("actionRecoveryCount", ColInteger),
		col("completedAt", ColBigint, withNullAsNull()),
		col("error", ColText),
		col("expireAt", ColBigint),
	},
	ImmutableFields: []string{"id", "recordType", "schemaVersion", "idempotencyKey", "mutationFingerprint", "createdAt"},
}

var gatewayRecoveryReceiptsTable = TableSpec{
	Table:      "gateway_recovery_receipts",
	Aggregate:  "gateway-recovery-receipt",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("kind", ColText),
		col("status", ColText),
		col("origin", ColText),
		col("createdBy", ColText),
		col("createdAt", ColBigint),
		col("startedAt", ColBigint, withNullAsNull()),
		col("firstStartedAt", ColBigint),
		col("completedAt", ColBigint, withNullAsNull()),
		col("input", ColJSONB),
		col("steps", ColJSONB),
		col("gatewayId", ColText),
		col("inputUid", ColText),
		col("recoveryReceipt", ColJSONB),
	},
	ImmutableFields: []string{"id", "kind", "createdAt", "createdBy"},
}

var (
	opColStatus       = col("status", ColText)
	opColStartedAt    = col("startedAt", ColBigint)
	auditColStatus    = col("status", ColText)
	auditColClaimID   = col("actionClaimId", ColText)
	auditColStartedAt = col("actionStartedAt", ColBigint)
)

func normalizeOperationInputFromStored(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	prev, hasPrev := input["builderSlug"]
	if !hasPrev {
		return input
	}
	out := make(map[string]any, len(input))
	for k, v := range input {
		if k != "builderSlug" {
			out[k] = v
		}
	}
	if _, hasNew := out["userSlug"]; !hasNew {
		out["userSlug"] = prev
	}
	return out
}

func normalizeOperationInputForStore(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	if slug, ok := input["userSlug"].(string); ok {
		out := maps.Clone(input)
		out["builderSlug"] = slug
		return out
	}
	return input
}

func decodeOperationRow(row map[string]any) OperationRecord {
	var r OperationRecord
	r.ID, _ = rowString(row, "id")
	r.Kind, _ = rowString(row, "kind")
	r.Status, _ = rowString(row, "status")
	if v, ok := rowString(row, "origin"); ok {
		r.Origin = &v
	}
	if v, ok := rowString(row, "created_by"); ok {
		r.CreatedBy = &v
	}
	r.CreatedAt, _ = rowInt64(row, "created_at")
	if v, ok := rowInt64(row, "started_at"); ok {
		r.StartedAt = &v
	}
	if v, ok := rowInt64(row, "first_started_at"); ok {
		r.FirstStartedAt = &v
	}
	if v, ok := rowInt64(row, "last_resumed_at"); ok {
		r.LastResumedAt = &v
	}
	if v, ok := rowInt64(row, "queued_at"); ok {
		r.QueuedAt = &v
	}
	if v, ok := rowInt64(row, "completed_at"); ok {
		r.CompletedAt = &v
	}
	if v, ok := rowInt64(row, "last_progress_at"); ok {
		r.LastProgressAt = &v
	}
	if v, ok := rowInt64(row, "next_attempt_at"); ok {
		r.NextAttemptAt = &v
	}
	if v, ok := rowString(row, "waiting_on"); ok {
		r.WaitingOn = &v
	}
	if v, ok := rowInt(row, "attempts"); ok {
		r.Attempts = &v
	}
	if v, ok := rowInt(row, "resume_count"); ok {
		r.ResumeCount = &v
	}
	if v, ok := rowString(row, "error"); ok {
		r.Error = &v
	}
	if v, ok := rowBool(row, "rolled_back"); ok {
		r.RolledBack = &v
	}
	if m, ok := row["input"].(map[string]any); ok {
		r.Input = normalizeOperationInputFromStored(m)
	}
	if arr, ok := row["steps"].([]any); ok {
		r.Steps = arr
	} else {
		r.Steps = []any{}
	}
	if arr, ok := row["attempt_history"].([]any); ok {
		r.AttemptHistory = arr
	}
	r.Output, _ = row["output"].(map[string]any)
	if arr, ok := row["progress"].([]any); ok {
		r.Progress = arr
	}
	if v, ok := rowString(row, "gateway_id"); ok {
		r.GatewayID = &v
	}
	if v, ok := rowString(row, "input_uid"); ok {
		r.InputUID = &v
	}
	r.UserMigrationV2, _ = row["user_migration_v2"].(map[string]any)
	r.SourceTransferExecution, _ = row["source_transfer_execution"].(map[string]any)
	r.SchedulerHandoff, _ = row["scheduler_handoff"].(map[string]any)
	if v, ok := rowBool(row, "scheduler_handoff_released"); ok {
		r.SchedulerHandoffReleased = &v
	}
	if v, ok := rowInt64(row, "scheduler_handoff_released_at"); ok {
		r.SchedulerHandoffReleasedAt = &v
	}
	if v, ok := rowString(row, "scheduler_handoff_lost"); ok {
		r.SchedulerHandoffLost = &v
	}
	if v, ok := rowInt64(row, "cutover_committed_at"); ok {
		r.CutoverCommittedAt = &v
	}
	if v, ok := rowInt64(row, "cancellation_requested_at"); ok {
		r.CancellationRequestedAt = &v
	}
	if v, ok := rowString(row, "cancelled_by_deletion_id"); ok {
		r.CancelledByDeletionID = &v
	}
	if v, ok := rowInt64(row, "retry_requested_at"); ok {
		r.RetryRequestedAt = &v
	}
	if v, ok := rowString(row, "retry_requested_by"); ok {
		r.RetryRequestedBy = &v
	}
	r.SupersededBy, _ = row["superseded_by"].(map[string]any)
	r.RestoreAttempt, _ = row["restore_attempt"].(map[string]any)
	r.RestoreRuntimeRecovery, _ = row["restore_runtime_recovery"].(map[string]any)
	r.SourceRuntimeRecovery, _ = row["source_runtime_recovery"].(map[string]any)
	if v, ok := rowString(row, "source_recovery_superseded_by"); ok {
		r.SourceRecoverySupersededBy = &v
	}
	if v, ok := rowInt64(row, "source_recovery_requested_at"); ok {
		r.SourceRecoveryRequestedAt = &v
	}
	if v, ok := rowString(row, "source_recovery_requested_by"); ok {
		r.SourceRecoveryRequestedBy = &v
	}
	if arr, ok := row["native_return_source_recovery_receipts"].([]any); ok {
		receipts := make([]map[string]any, 0, len(arr))
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				receipts = append(receipts, m)
			}
		}
		r.NativeReturnSourceRecoveryReceipts = receipts
	}
	r.ForceDrainRequest, _ = row["force_drain_request"].(map[string]any)
	if v, ok := rowString(row, "rollout_lane"); ok {
		r.RolloutLane = &v
	}
	r.StallPark, _ = row["stall_park"].(map[string]any)
	if v, ok := rowInt64(row, "expire_at"); ok {
		r.ExpireAt = &v
	}
	r.Revision = revisionOfRow(row)
	return r
}

type JournalRepo struct {
	session Session
}

func (r *JournalRepo) GetOperation(ctx context.Context, operationID string) (*OperationRecord, error) {
	row, err := SelectByKey(ctx, r.session, "journal.operations.get", RecordTarget{Table: operationsTable, Key: []any{operationID}})
	if err != nil || row == nil {
		return nil, err
	}
	op := decodeOperationRow(row)
	return &op, nil
}

func (r *JournalRepo) GetOperations(ctx context.Context, operationIDs []string) (map[string]OperationRecord, error) {
	out := make(map[string]OperationRecord)
	if len(operationIDs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "journal.operations.getMany", "SELECT * FROM $schema.operations WHERE id = ANY($1::text[])", operationIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		op := decodeOperationRow(row)
		out[op.ID] = op
	}
	return out, nil
}

func (r *JournalRepo) ListOperationsByStatus(ctx context.Context, statuses []string) ([]OperationRecord, error) {
	if len(statuses) == 0 {
		return []OperationRecord{}, nil
	}
	rows, err := SelectRecords(ctx, r.session, "journal.operations.listByStatus", "SELECT * FROM $schema.operations WHERE status = ANY($1::text[]) ORDER BY id", statuses)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

func (r *JournalRepo) ListUnreleasedSchedulerHandoffs(ctx context.Context) ([]OperationRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.operations.listUnreleasedSchedulerHandoffs", `SELECT * FROM $schema.operations WHERE kind='migrate-user' AND status IN ('pending','failed') AND scheduler_handoff_released=false ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}
func (r *JournalRepo) ListFailedSourceResumes(ctx context.Context) ([]OperationRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.operations.listFailedSourceResumes", `SELECT * FROM $schema.operations WHERE kind='migrate-user' AND status='failed' AND steps @> '[{"name":"rollback:resume-ingress"}]'::jsonb ORDER BY completed_at,id`)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

// HasGatewayMigration also covers source gateways and legacy moves whose
// top-level gateway or owner indexes are absent. Include every status.
func (r *JournalRepo) HasGatewayMigration(ctx context.Context, gatewayID string) (bool, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.operations.hasGatewayMigration", `
 SELECT 1 AS present FROM $schema.operations WHERE kind = 'migrate-user'
 AND (gateway_id = $1::text OR input->>'fromGatewayId' = $1 OR input->>'toGatewayId' = $1)
 LIMIT 1`, gatewayID)
	return len(rows) != 0, err
}

// ListReleaseRollouts locates the rollout journal evidence for an immutable
// release independently of later gateway activity.
func (r *JournalRepo) ListReleaseRollouts(ctx context.Context, release GatewayRelease) ([]OperationRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.operations.releaseRollouts", `
 SELECT * FROM $schema.operations
 WHERE gateway_id = $1::text AND created_at = $2::bigint AND kind = 'rollout'
 AND input->>'targetRelease' = ($3::integer)::text`, release.GatewayID, release.CreatedAt, release.Release)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

func (r *JournalRepo) ListOperationsByGateway(ctx context.Context, gatewayID string, limit int) ([]OperationRecord, error) {
	params := &SQLParams{}
	gwSQL := params.Add(gatewayID, "text")
	limitSQL := ""
	if limit > 0 {
		limitSQL = " LIMIT " + params.Add(limit, "integer")
	}
	rows, err := SelectRecords(ctx, r.session, "journal.operations.listByGateway", fmt.Sprintf("SELECT * FROM $schema.operations WHERE gateway_id = %s ORDER BY created_at DESC, id%s", gwSQL, limitSQL), params.Values...)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

func (r *JournalRepo) ListOperationsByKind(ctx context.Context, kind string, statuses ...string) ([]OperationRecord, error) {
	var rows []map[string]any
	var err error
	if len(statuses) == 0 {
		rows, err = SelectRecords(ctx, r.session, "journal.operations.listByKind", "SELECT * FROM $schema.operations WHERE kind = $1::text ORDER BY id", kind)
	} else {
		rows, err = SelectRecords(ctx, r.session, "journal.operations.listByKind", "SELECT * FROM $schema.operations WHERE kind = $1::text AND status = ANY($2::text[]) ORDER BY id", kind, statuses)
	}
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

// ListLegacyBuilderRetirements reads the indexed original UID. The legacy
// retirement writer left input_uid empty, even when input.uid was present.
func (r *JournalRepo) ListLegacyBuilderRetirements(ctx context.Context, uid string) ([]OperationRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.operations.legacyBuilderRetirements", `SELECT * FROM $schema.operations
 WHERE input_uid_raw = $1::text AND (input_uid IS NULL OR input_uid = $1::text)
 AND kind = 'retire-gateway' AND status = 'succeeded' ORDER BY id`, uid)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

// ListActiveOperationsForUID includes legacy operations that only recorded input.uid.
func (r *JournalRepo) ListActiveOperationsForUID(ctx context.Context, uid string) ([]OperationRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.operations.activeForUID", `SELECT * FROM $schema.operations
 WHERE (input_uid = $1 OR input_uid_raw = $1) AND status IN ('pending','running') ORDER BY id`, uid)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

func (r *JournalRepo) ListOperationsForUID(ctx context.Context, uid, kind string, statuses []string) ([]OperationRecord, error) {
	params := &SQLParams{}
	conds := []string{"input_uid = " + params.Add(uid, "text")}
	if len(statuses) > 0 {
		conds = append(conds, "status = ANY("+params.Add(statuses, "text[]")+")")
	}
	if kind != "" {
		conds = append(conds, "kind = "+params.Add(kind, "text"))
	}
	rows, err := SelectRecords(ctx, r.session, "journal.operations.listForUid", "SELECT * FROM $schema.operations WHERE "+strings.Join(conds, " AND ")+" ORDER BY id", params.Values...)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}

func decodeOperationRows(rows []map[string]any) []OperationRecord {
	out := make([]OperationRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeOperationRow(row))
	}
	return out
}

// JournalExpiry matches the TypeScript operation and audit retention windows.
// All timestamps in the PostgreSQL journal are epoch milliseconds.
func JournalExpiry(completedAt int64) int64 {
	return completedAt + int64(30*24*time.Hour/time.Millisecond)
}

func prepareOperationFields(op map[string]any) map[string]any {
	out := make(map[string]any, len(op))
	maps.Copy(out, op)
	switch out["status"] {
	case "pending", "running":
		// Clear an inherited terminal deadline on retry, retaining an
		// explicit expiry from an import or operator override.
		if _, explicit := out["expireAt"]; !explicit {
			out["expireAt"] = nil
		}
	case "succeeded", "failed", "rolled-back":
		if completedAt, ok := rowInt64(out, "completedAt"); ok && out["expireAt"] == nil {
			out["expireAt"] = JournalExpiry(completedAt)
		}
	}
	if inp, ok := out["input"].(map[string]any); ok {
		out["input"] = normalizeOperationInputForStore(inp)
	}
	return out
}

func (r *JournalRepo) EnqueueOperation(ctx context.Context, operation map[string]any) (string, error) {
	id := MintOperationID()
	fields := prepareOperationFields(operation)
	fields["id"] = id
	if err := InsertRecord(ctx, r.session, "journal.operations.enqueue", operationsTable, fields, false); err != nil {
		return "", err
	}
	return id, nil
}

func (r *JournalRepo) CreateOperation(ctx context.Context, operation map[string]any) error {
	return InsertRecord(ctx, r.session, "journal.operations.create", operationsTable, prepareOperationFields(operation), false)
}

func (r *JournalRepo) PatchOperation(ctx context.Context, operationID string, patch map[string]any, fence *OperationFence) error {
	table := operationsTable
	if isClearValue(patch["createdBy"]) {
		table.ImmutableFields = []string{"id", "kind", "createdAt"}
	}
	var checks []FenceCheck
	if fence != nil {
		checks = append(checks, RevisionFence(fence.Revision)...)
		if len(fence.Statuses) > 0 {
			vals := make([]any, len(fence.Statuses))
			for i, s := range fence.Statuses {
				vals[i] = s
			}
			checks = append(checks, OneOfFence("status", opColStatus, vals)...)
		}
		if fence.HasStartedAt {
			if fence.StartedAt == nil {
				checks = append(checks, EqualsFence("startedAt", opColStartedAt, nil)...)
			} else {
				checks = append(checks, EqualsFence("startedAt", opColStartedAt, *fence.StartedAt)...)
			}
		}
	}
	return UpdateRecord(ctx, r.session, "journal.operations.patch", RecordTarget{Table: table, Key: []any{operationID}}, prepareOperationFields(patch), checks)
}

func (r *JournalRepo) DeleteOperation(ctx context.Context, operationID string) error {
	return DeleteRecord(ctx, r.session, "journal.operations.delete", RecordTarget{Table: operationsTable, Key: []any{operationID}}, nil)
}

func (r *JournalRepo) GetAudit(ctx context.Context, auditID string) (map[string]any, error) {
	return SelectByKey(ctx, r.session, "journal.audits.get", RecordTarget{Table: operationAuditsTable, Key: []any{auditID}})
}

func (r *JournalRepo) GetAuditByIdempotencyKey(ctx context.Context, key string) (map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.audits.getByIdempotencyKey", "SELECT * FROM $schema.operation_audits WHERE idempotency_key = $1::text", key)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (r *JournalRepo) CreateAudit(ctx context.Context, audit map[string]any) error {
	return InsertRecord(ctx, r.session, "journal.audits.create", operationAuditsTable, audit, false)
}

func (r *JournalRepo) PatchAudit(ctx context.Context, auditID string, patch map[string]any, fence *OperationAuditFence) error {
	var checks []FenceCheck
	if fence != nil {
		checks = append(checks, RevisionFence(fence.Revision)...)
		if len(fence.Statuses) > 0 {
			vals := make([]any, len(fence.Statuses))
			for i, s := range fence.Statuses {
				vals[i] = s
			}
			checks = append(checks, OneOfFence("status", auditColStatus, vals)...)
		}
		if fence.HasActionClaimID {
			if fence.ActionClaimID == nil {
				checks = append(checks, EqualsFence("actionClaimId", auditColClaimID, nil)...)
			} else {
				checks = append(checks, EqualsFence("actionClaimId", auditColClaimID, *fence.ActionClaimID)...)
			}
		}
		if fence.HasActionStartedAt {
			if fence.ActionStartedAt == nil {
				checks = append(checks, EqualsFence("actionStartedAt", auditColStartedAt, nil)...)
			} else {
				checks = append(checks, EqualsFence("actionStartedAt", auditColStartedAt, *fence.ActionStartedAt)...)
			}
		}
	}
	return UpdateRecord(ctx, r.session, "journal.audits.patch", RecordTarget{Table: operationAuditsTable, Key: []any{auditID}}, patch, checks)
}

func (r *JournalRepo) ListUnfinishedAudits(ctx context.Context, kind string) ([]map[string]any, error) {
	return SelectRecords(ctx, r.session, "journal.audits.listUnfinished", "SELECT * FROM $schema.operation_audits WHERE status = 'in-progress' AND mutation ->> 'kind' = $1::text ORDER BY created_at, id", kind)
}

func (r *JournalRepo) GetRecoveryReceipt(ctx context.Context, receiptID string) (map[string]any, error) {
	return SelectByKey(ctx, r.session, "journal.recoveryReceipts.get", RecordTarget{Table: gatewayRecoveryReceiptsTable, Key: []any{receiptID}})
}

func (r *JournalRepo) CreateRecoveryReceipt(ctx context.Context, receipt map[string]any) error {
	return InsertRecord(ctx, r.session, "journal.recoveryReceipts.create", gatewayRecoveryReceiptsTable, receipt, false)
}

func (r *JournalRepo) PatchRecoveryReceipt(ctx context.Context, receiptID string, patch map[string]any, revision string) error {
	return UpdateRecord(ctx, r.session, "journal.recoveryReceipts.patch", RecordTarget{Table: gatewayRecoveryReceiptsTable, Key: []any{receiptID}}, patch, RevisionFence(revision))
}

func (r *JournalRepo) DeleteRecoveryReceipt(ctx context.Context, receiptID string) error {
	return DeleteRecord(ctx, r.session, "journal.recoveryReceipts.delete", RecordTarget{Table: gatewayRecoveryReceiptsTable, Key: []any{receiptID}}, nil)
}

// RecentHistory reads only the requested window of the two journal tables.
// Rows share a stable (created_at, id) ordering, including tied timestamps.
func (r *JournalRepo) RecentHistory(ctx context.Context, status string, limit int) ([]OperationRecord, []map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.history.operations",
		"SELECT * FROM $schema.operations WHERE ($1::text='' OR status=$1) ORDER BY created_at DESC,id DESC LIMIT $2", status, limit)
	if err != nil {
		return nil, nil, err
	}
	audits, err := SelectRecords(ctx, r.session, "journal.history.audits",
		"SELECT * FROM $schema.operation_audits WHERE ($1::text='' OR status=$1) ORDER BY created_at DESC,id DESC LIMIT $2", status, limit)
	if err != nil {
		return nil, nil, err
	}
	for i, raw := range audits {
		audit := map[string]any{"recordType": "audit"}
		for _, c := range operationAuditsTable.Columns {
			if value := raw[c.Column]; value != nil || c.NullAsNull {
				audit[c.Field] = value
			}
		}
		audits[i] = audit
	}
	return decodeOperationRows(rows), audits, nil
}

// UnresolvedOperations also returns failed migrations still referenced by
// current placements, even when the active-operation window is full.
func (r *JournalRepo) UnresolvedOperations(ctx context.Context, limit int) ([]OperationRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "journal.history.unresolved", `
  (SELECT * FROM $schema.operations WHERE status IN ('pending','running')
   ORDER BY created_at DESC,id DESC LIMIT $1)
  UNION ALL
  SELECT * FROM $schema.operations o WHERE o.kind='migrate-user'
   AND o.status IN ('failed','rolled-back')
   AND EXISTS (SELECT 1 FROM $schema.gateway_assignments a WHERE a.updated_by_operation_id=o.id)
  ORDER BY created_at DESC,id DESC`, limit)
	if err != nil {
		return nil, err
	}
	return decodeOperationRows(rows), nil
}
