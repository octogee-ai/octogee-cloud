package platformstate

import (
	"context"
	"fmt"
	"regexp"
)

var gatewayIDSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type UserDeletionJob struct {
	DeletionID                string                    `json:"deletionId"`
	Version                   int                       `json:"version"`
	UID                       *string                   `json:"uid,omitempty"`
	Slug                      *string                   `json:"slug,omitempty"`
	Status                    string                    `json:"status"`
	RequestedBy               *string                   `json:"requestedBy,omitempty"`
	RequestedAt               int64                     `json:"requestedAt"`
	EraseAfter                int64                     `json:"eraseAfter"`
	CurrentGatewayID          *string                   `json:"currentGatewayId,omitempty"`
	ErasureOperationID        *string                   `json:"erasureOperationId,omitempty"`
	SuspensionOperationID     *string                   `json:"suspensionOperationId,omitempty"`
	CleanupContext            map[string]any            `json:"cleanupContext,omitempty"`
	PostgresAgentStoreTargets []map[string]any          `json:"postgresAgentStoreTargets,omitempty"`
	SharedAgentStoreCleanup   map[string]any            `json:"sharedAgentStoreCleanup,omitempty"`
	RetiredGatewayProofs      map[string]map[string]any `json:"retiredGatewayProofs,omitempty"`
	ArchiveID                 *string                   `json:"archiveId,omitempty"`
	ProductContext            map[string]any            `json:"productContext,omitempty"`
	SuspendedAt               *int64                    `json:"suspendedAt,omitempty"`
	CloudErasedAt             *int64                    `json:"cloudErasedAt,omitempty"`
	VerifiedAt                *int64                    `json:"verifiedAt,omitempty"`
	CompletedAt               *int64                    `json:"completedAt,omitempty"`
	VerificationOwnerDigest   *string                   `json:"verificationOwnerDigest,omitempty"`
	UpdatedAt                 *int64                    `json:"updatedAt,omitempty"`
	Revision                  string                    `json:"revision"`
}

type UserDeletionJobFence struct {
	Revision string
	Statuses []string
}

type AnonymousOperationalArchive struct {
	ID         string         `json:"id"`
	ArchivedAt int64          `json:"archivedAt"`
	Record     map[string]any `json:"record"`
}

type AgentImportRecord struct {
	UID          string         `json:"uid"`
	ImportID     string         `json:"importId"`
	Kind         string         `json:"kind"`
	Slug         *string        `json:"slug"`
	Status       string         `json:"status"`
	ImportCommit *string        `json:"importCommit"`
	CleanupAt    *int64         `json:"cleanupAt"`
	CreatedAt    int64          `json:"createdAt"`
	UpdatedAt    int64          `json:"updatedAt"`
	Record       map[string]any `json:"record"`
	Revision     string         `json:"revision"`
}

type AgentImportPointer struct {
	ImportID  string  `json:"importId"`
	Slug      *string `json:"slug"`
	UpdatedAt *int64  `json:"updatedAt"`
	Revision  string  `json:"revision"`
}

var deletionJobsTable = TableSpec{
	Table:      "user_deletion_jobs",
	Aggregate:  "customer-deletion-job",
	KeyColumns: []string{"deletion_id"},
	Columns: []ColumnSpec{
		col("deletionId", ColText),
		col("version", ColInteger),
		col("uid", ColText),
		col("slug", ColText, withNullAsNull()),
		col("status", ColText),
		col("requestedBy", ColText),
		col("requestedAt", ColBigint),
		col("eraseAfter", ColBigint),
		col("currentGatewayId", ColText, withNullAsNull()),
		col("erasureOperationId", ColText),
		col("suspensionOperationId", ColText),
		col("cleanupContext", ColJSONB),
		col("postgresAgentStoreTargets", ColJSONB),
		col("sharedAgentStoreCleanup", ColJSONB),
		col("retiredGatewayProofs", ColJSONB),
		col("archiveId", ColText),
		col("productContext", ColJSONB),
		col("suspendedAt", ColBigint),
		col("cloudErasedAt", ColBigint),
		col("verifiedAt", ColBigint),
		col("completedAt", ColBigint),
		col("verificationOwnerDigest", ColText),
		col("updatedAt", ColBigint),
	},
	ImmutableFields: []string{"deletionId", "version", "requestedAt"},
}

var archivesTable = TableSpec{
	Table:      "anonymous_operational_archives",
	Aggregate:  "anonymous-operational-archive",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("archivedAt", ColBigint),
		col("record", ColJSONB),
	},
}

var agentImportsTable = TableSpec{
	Table:      "agent_imports",
	Aggregate:  "agent-import",
	KeyColumns: []string{"uid", "import_id"},
	Columns: []ColumnSpec{
		col("uid", ColText),
		col("importId", ColText),
		col("kind", ColText),
		col("slug", ColText, withNullAsNull()),
		col("status", ColText),
		col("importCommit", ColText, withNullAsNull()),
		col("cleanupAt", ColBigint, withNullAsNull()),
		col("createdAt", ColBigint),
		col("updatedAt", ColBigint),
		col("record", ColJSONB),
	},
}

var agentImportPointersTable = TableSpec{
	Table:      "agent_import_pointers",
	Aggregate:  "agent-import-pointer",
	KeyColumns: []string{"uid", "pointer"},
	Columns: []ColumnSpec{
		col("uid", ColText),
		col("pointer", ColText),
		col("importId", ColText),
		col("slug", ColText, withNullAsNull()),
		col("updatedAt", ColBigint, withNullAsNull()),
	},
}

var deletionColStatus = col("status", ColText)

type JobsRepo struct {
	session Session
}

func decodeDeletionJobRow(row map[string]any) UserDeletionJob {
	var j UserDeletionJob
	j.DeletionID, _ = rowString(row, "deletion_id")
	j.Version, _ = rowInt(row, "version")
	if v, ok := rowString(row, "uid"); ok {
		j.UID = &v
	}
	if v, ok := rowString(row, "slug"); ok {
		j.Slug = &v
	}
	j.Status, _ = rowString(row, "status")
	if v, ok := rowString(row, "requested_by"); ok {
		j.RequestedBy = &v
	}
	j.RequestedAt, _ = rowInt64(row, "requested_at")
	j.EraseAfter, _ = rowInt64(row, "erase_after")
	if v, ok := rowString(row, "current_gateway_id"); ok {
		j.CurrentGatewayID = &v
	}
	if v, ok := rowString(row, "erasure_operation_id"); ok {
		j.ErasureOperationID = &v
	}
	if v, ok := rowString(row, "suspension_operation_id"); ok {
		j.SuspensionOperationID = &v
	}
	j.CleanupContext, _ = row["cleanup_context"].(map[string]any)
	if arr, ok := row["postgres_agent_store_targets"].([]any); ok {
		j.PostgresAgentStoreTargets = make([]map[string]any, 0, len(arr))
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				j.PostgresAgentStoreTargets = append(j.PostgresAgentStoreTargets, m)
			}
		}
	}
	j.SharedAgentStoreCleanup, _ = row["shared_agent_store_cleanup"].(map[string]any)
	if m, ok := row["retired_gateway_proofs"].(map[string]any); ok {
		proofs := make(map[string]map[string]any, len(m))
		for k, v := range m {
			if pm, ok := v.(map[string]any); ok {
				proofs[k] = pm
			}
		}
		j.RetiredGatewayProofs = proofs
	}
	if v, ok := rowString(row, "archive_id"); ok {
		j.ArchiveID = &v
	}
	j.ProductContext, _ = row["product_context"].(map[string]any)
	if v, ok := rowInt64(row, "suspended_at"); ok {
		j.SuspendedAt = &v
	}
	if v, ok := rowInt64(row, "cloud_erased_at"); ok {
		j.CloudErasedAt = &v
	}
	if v, ok := rowInt64(row, "verified_at"); ok {
		j.VerifiedAt = &v
	}
	if v, ok := rowInt64(row, "completed_at"); ok {
		j.CompletedAt = &v
	}
	if v, ok := rowString(row, "verification_owner_digest"); ok {
		j.VerificationOwnerDigest = &v
	}
	if v, ok := rowInt64(row, "updated_at"); ok {
		j.UpdatedAt = &v
	}
	j.Revision = revisionOfRow(row)
	return j
}

func (r *JobsRepo) GetDeletion(ctx context.Context, deletionID string) (*UserDeletionJob, error) {
	row, err := SelectByKey(ctx, r.session, "jobs.deletions.get", RecordTarget{Table: deletionJobsTable, Key: []any{deletionID}})
	if err != nil || row == nil {
		return nil, err
	}
	j := decodeDeletionJobRow(row)
	return &j, nil
}

func (r *JobsRepo) ListDeletionsForUID(ctx context.Context, uid string) ([]UserDeletionJob, error) {
	rows, err := SelectRecords(ctx, r.session, "jobs.deletions.listForUid", "SELECT * FROM $schema.user_deletion_jobs WHERE uid = $1::text ORDER BY deletion_id", uid)
	if err != nil {
		return nil, err
	}
	out := make([]UserDeletionJob, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeDeletionJobRow(row))
	}
	return out, nil
}

func (r *JobsRepo) CreateDeletion(ctx context.Context, job map[string]any) error {
	return InsertRecord(ctx, r.session, "jobs.deletions.create", deletionJobsTable, job, false)
}

func (r *JobsRepo) PatchDeletion(ctx context.Context, deletionID string, patch map[string]any, fence *UserDeletionJobFence) error {
	var checks []FenceCheck
	if fence != nil {
		checks = append(checks, RevisionFence(fence.Revision)...)
		if len(fence.Statuses) > 0 {
			vals := make([]any, len(fence.Statuses))
			for i, s := range fence.Statuses {
				vals[i] = s
			}
			checks = append(checks, OneOfFence("status", deletionColStatus, vals)...)
		}
	}
	return UpdateRecord(ctx, r.session, "jobs.deletions.patch", RecordTarget{Table: deletionJobsTable, Key: []any{deletionID}}, patch, checks)
}

func (r *JobsRepo) CreateArchive(ctx context.Context, archivedAt int64, record map[string]any) (string, error) {
	id := MintOperationID()
	if err := InsertRecord(ctx, r.session, "jobs.archives.create", archivesTable, map[string]any{
		"id":         id,
		"archivedAt": archivedAt,
		"record":     record,
	}, false); err != nil {
		return "", err
	}
	return id, nil
}

func (r *JobsRepo) GetAgentImport(ctx context.Context, uid, importID string) (*AgentImportRecord, error) {
	row, err := SelectByKey(ctx, r.session, "jobs.agentImports.get", RecordTarget{Table: agentImportsTable, Key: []any{uid, importID}})
	if err != nil || row == nil {
		return nil, err
	}
	return decodeAgentImportRow(row), nil
}

func (r *JobsRepo) ListExpiredAgentImports(ctx context.Context, now int64, limit int) ([]AgentImportRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "jobs.agentImports.listExpired", "SELECT * FROM $schema.agent_imports WHERE cleanup_at IS NOT NULL AND cleanup_at < $1::bigint ORDER BY cleanup_at, uid, import_id LIMIT $2::integer", now, limit)
	if err != nil {
		return nil, err
	}
	out := make([]AgentImportRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, *decodeAgentImportRow(row))
	}
	return out, nil
}

func (r *JobsRepo) DeleteAgentImportPointer(ctx context.Context, uid, pointer string) error {
	return DeleteRecord(ctx, r.session, "jobs.agentImports.deletePointer", RecordTarget{Table: agentImportPointersTable, Key: []any{uid, pointer}}, nil)
}

func decodeAgentImportRow(row map[string]any) *AgentImportRecord {
	var rec AgentImportRecord
	rec.UID, _ = rowString(row, "uid")
	rec.ImportID, _ = rowString(row, "import_id")
	rec.Kind, _ = rowString(row, "kind")
	if v, ok := rowString(row, "slug"); ok {
		rec.Slug = &v
	}
	rec.Status, _ = rowString(row, "status")
	if v, ok := rowString(row, "import_commit"); ok {
		rec.ImportCommit = &v
	}
	if v, ok := rowInt64(row, "cleanup_at"); ok {
		rec.CleanupAt = &v
	}
	rec.CreatedAt, _ = rowInt64(row, "created_at")
	rec.UpdatedAt, _ = rowInt64(row, "updated_at")
	rec.Record, _ = row["record"].(map[string]any)
	rec.Revision = revisionOfRow(row)
	return &rec
}

func (r *JobsRepo) PutAgentImport(ctx context.Context, rec AgentImportRecord) error {
	return InsertRecord(ctx, r.session, "jobs.agentImports.put", agentImportsTable, map[string]any{
		"uid":          rec.UID,
		"importId":     rec.ImportID,
		"kind":         rec.Kind,
		"slug":         rec.Slug,
		"status":       rec.Status,
		"importCommit": rec.ImportCommit,
		"cleanupAt":    rec.CleanupAt,
		"createdAt":    rec.CreatedAt,
		"updatedAt":    rec.UpdatedAt,
		"record":       rec.Record,
	}, true)
}

func (r *JobsRepo) DeleteAgentImport(ctx context.Context, uid, importID string) error {
	return DeleteRecord(ctx, r.session, "jobs.agentImports.delete", RecordTarget{Table: agentImportsTable, Key: []any{uid, importID}}, nil)
}

func (r *JobsRepo) GetAgentImportPointer(ctx context.Context, uid, pointer string) (*AgentImportPointer, error) {
	row, err := SelectByKey(ctx, r.session, "jobs.agentImports.getPointer", RecordTarget{Table: agentImportPointersTable, Key: []any{uid, pointer}})
	if err != nil || row == nil {
		return nil, err
	}
	importID, _ := rowString(row, "import_id")
	var slug *string
	if v, ok := rowString(row, "slug"); ok {
		slug = &v
	}
	var updatedAt *int64
	if v, ok := rowInt64(row, "updated_at"); ok {
		updatedAt = &v
	}
	return &AgentImportPointer{
		ImportID:  importID,
		Slug:      slug,
		UpdatedAt: updatedAt,
		Revision:  revisionOfRow(row),
	}, nil
}

func (r *JobsRepo) PutAgentImportPointer(ctx context.Context, uid, pointer string, val AgentImportPointer) error {
	return InsertRecord(ctx, r.session, "jobs.agentImports.putPointer", agentImportPointersTable, map[string]any{
		"uid":       uid,
		"pointer":   pointer,
		"importId":  val.ImportID,
		"slug":      val.Slug,
		"updatedAt": val.UpdatedAt,
	}, true)
}

var _ = fmt.Sprintf
var _ = gatewayIDSegmentRe
