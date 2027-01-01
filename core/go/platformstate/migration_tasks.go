package platformstate

import (
	"context"
	"errors"
	"regexp"
)

type MigrationTransferLeasePod struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

type MigrationTransferTask struct {
	ID                string                     `json:"id"`
	Kind              string                     `json:"kind"`
	MigrationID       string                     `json:"migrationId"`
	Slug              string                     `json:"slug"`
	Mode              string                     `json:"mode"`
	SourceGatewayID   string                     `json:"sourceGatewayId"`
	TargetGatewayID   string                     `json:"targetGatewayId"`
	Status            string                     `json:"status"`
	Attempt           int                        `json:"attempt"`
	AttemptID         string                     `json:"attemptId"`
	LeaseOwner        *string                    `json:"leaseOwner"`
	LeasePod          *MigrationTransferLeasePod `json:"leasePod"`
	LeaseExpiresAt    *int64                     `json:"leaseExpiresAt"`
	LeaseRestartCount *int                       `json:"leaseRestartCount"`
	CreatedAt         int64                      `json:"createdAt"`
	UpdatedAt         int64                      `json:"updatedAt"`
	StartedAt         int64                      `json:"startedAt"`
	CompletedAt       *int64                     `json:"completedAt"`
	Error             *string                    `json:"error"`
	Revision          string                     `json:"revision"`
}

type MigrationTransferClaim struct {
	Attempt    int
	AttemptID  string
	LeaseOwner string
}

var migrationTaskSanitizeRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func MigrationTransferTaskID(migrationID, mode string) string {
	if mode == "" {
		mode = "pre"
	}
	return migrationTaskSanitizeRe.ReplaceAllString(migrationID, "_") + "__" + mode
}

var migrationTasksTable = TableSpec{
	Table:      "migration_transfer_tasks",
	Aggregate:  "migration-transfer-task",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("kind", ColText),
		col("migrationId", ColText),
		col("slug", ColText),
		col("mode", ColText),
		col("sourceGatewayId", ColText),
		col("targetGatewayId", ColText),
		col("status", ColText),
		col("attempt", ColInteger),
		col("attemptId", ColText),
		col("leaseOwner", ColText, withNullAsNull()),
		col("leasePodName", ColText),
		col("leasePodUid", ColText),
		col("leaseExpiresAt", ColBigint, withNullAsNull()),
		col("leaseRestartCount", ColInteger, withNullAsNull()),
		col("createdAt", ColBigint),
		col("updatedAt", ColBigint),
		col("startedAt", ColBigint),
		col("completedAt", ColBigint, withNullAsNull()),
		col("error", ColText, withNullAsNull()),
	},
}

func decodeMigrationTaskRow(row map[string]any) MigrationTransferTask {
	var t MigrationTransferTask
	t.ID, _ = rowString(row, "id")
	t.Kind, _ = rowString(row, "kind")
	t.MigrationID, _ = rowString(row, "migration_id")
	t.Slug, _ = rowString(row, "slug")
	t.Mode, _ = rowString(row, "mode")
	t.SourceGatewayID, _ = rowString(row, "source_gateway_id")
	t.TargetGatewayID, _ = rowString(row, "target_gateway_id")
	t.Status, _ = rowString(row, "status")
	t.Attempt, _ = rowInt(row, "attempt")
	t.AttemptID, _ = rowString(row, "attempt_id")
	if v, ok := rowString(row, "lease_owner"); ok {
		t.LeaseOwner = &v
	}
	if podName, ok := rowString(row, "lease_pod_name"); ok {
		podUID, _ := rowString(row, "lease_pod_uid")
		t.LeasePod = &MigrationTransferLeasePod{Name: podName, UID: podUID}
	}
	if v, ok := rowInt64(row, "lease_expires_at"); ok {
		t.LeaseExpiresAt = &v
	}
	if v, ok := rowInt(row, "lease_restart_count"); ok {
		t.LeaseRestartCount = &v
	}
	t.CreatedAt, _ = rowInt64(row, "created_at")
	t.UpdatedAt, _ = rowInt64(row, "updated_at")
	t.StartedAt, _ = rowInt64(row, "started_at")
	if v, ok := rowInt64(row, "completed_at"); ok {
		t.CompletedAt = &v
	}
	if v, ok := rowString(row, "error"); ok {
		t.Error = &v
	}
	t.Revision = revisionOfRow(row)
	return t
}

func taskToFields(task MigrationTransferTask) map[string]any {
	var podName, podUID any
	if task.LeasePod != nil {
		podName = task.LeasePod.Name
		podUID = task.LeasePod.UID
	}
	return map[string]any{
		"id":                task.ID,
		"kind":              task.Kind,
		"migrationId":       task.MigrationID,
		"slug":              task.Slug,
		"mode":              task.Mode,
		"sourceGatewayId":   task.SourceGatewayID,
		"targetGatewayId":   task.TargetGatewayID,
		"status":            task.Status,
		"attempt":           task.Attempt,
		"attemptId":         task.AttemptID,
		"leaseOwner":        task.LeaseOwner,
		"leasePodName":      podName,
		"leasePodUid":       podUID,
		"leaseExpiresAt":    task.LeaseExpiresAt,
		"leaseRestartCount": task.LeaseRestartCount,
		"createdAt":         task.CreatedAt,
		"updatedAt":         task.UpdatedAt,
		"startedAt":         task.StartedAt,
		"completedAt":       task.CompletedAt,
		"error":             task.Error,
	}
}

type MigrationTasksRepo struct {
	session Session
}

func (r *MigrationTasksRepo) Get(ctx context.Context, taskID string) (*MigrationTransferTask, error) {
	row, err := SelectByKey(ctx, r.session, "migrationTasks.get", RecordTarget{Table: migrationTasksTable, Key: []any{taskID}})
	if err != nil || row == nil {
		return nil, err
	}
	t := decodeMigrationTaskRow(row)
	return &t, nil
}

// GetModes reads a move's task keys in one snapshot. IDs normalize punctuation,
// so a matching row still needs the caller's raw migration identity check.
func (r *MigrationTasksRepo) GetModes(ctx context.Context, migrationID string, modes []string) (map[string]*MigrationTransferTask, error) {
	ids := make([]string, len(modes))
	for i, mode := range modes {
		ids[i] = MigrationTransferTaskID(migrationID, mode)
	}
	rows, err := SelectRecords(ctx, r.session, "migrationTasks.getModes", "SELECT * FROM $schema.migration_transfer_tasks WHERE id = ANY($1::text[])", ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*MigrationTransferTask, len(rows))
	for _, row := range rows {
		task := decodeMigrationTaskRow(row)
		out[task.Mode] = &task
	}
	return out, nil
}

// InFlight checks both endpoints and the tenant in the caller's snapshot.
// A nil argument omits that dimension. Only running tasks can hold a lease.
func (r *MigrationTasksRepo) InFlight(ctx context.Context, gatewayID, slug *string) (bool, error) {
	if gatewayID == nil && slug == nil {
		return false, errors.New("transfer check requires a gateway or tenant")
	}
	var busy bool
	err := r.session.QueryRow(ctx, "migrationTasks.inFlight", `SELECT EXISTS (
		SELECT 1 FROM $schema.migration_transfer_tasks WHERE status = 'running'
		AND ($1::text IN (source_gateway_id, target_gateway_id) OR slug = $2::text)
	)`, gatewayID, slug).Scan(&busy)
	return busy, err
}

func (r *MigrationTasksRepo) ListRunning(ctx context.Context) ([]MigrationTransferTask, error) {
	rows, err := SelectRecords(ctx, r.session, "migrationTasks.listRunning", "SELECT * FROM $schema.migration_transfer_tasks WHERE status = 'running' ORDER BY id")
	if err != nil {
		return nil, err
	}
	out := make([]MigrationTransferTask, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeMigrationTaskRow(row))
	}
	return out, nil
}

func (r *MigrationTasksRepo) Claim(ctx context.Context, task MigrationTransferTask, expectedRevision string, absent bool) error {
	fields := taskToFields(task)
	key := RecordKey{Aggregate: "migration-transfer-task", Key: task.ID}
	if absent {
		return r.session.Atomically(ctx, "migrationTasks.claim", func(fenced Session) error {
			affected, err := UpsertRecord(ctx, fenced, "migrationTasks.claim", migrationTasksTable, fields, map[string]any{})
			if err != nil {
				return err
			}
			if affected > 0 {
				return nil
			}
			rowsRaw, err := fenced.QueryRaw(ctx, "SELECT revision FROM $schema.migration_transfer_tasks WHERE id = $1::text", task.ID)
			if err != nil {
				return err
			}
			rows, err := scanRows(rowsRaw)
			if err != nil {
				return err
			}
			var actual any
			if len(rows) > 0 {
				actual = revisionOfRow(rows[0])
			}
			return &FenceMismatchError{Record: key, Fence: "absent", Expected: "absent", Actual: actual}
		})
	}
	delete(fields, "id")
	return UpdateRecord(ctx, r.session, "migrationTasks.claim", RecordTarget{Table: migrationTasksTable, Key: []any{task.ID}}, fields, RevisionFence(expectedRevision))
}

func (r *MigrationTasksRepo) Finish(ctx context.Context, taskID string, claim MigrationTransferClaim, completedAt int64, errMsg *string) error {
	key := RecordKey{Aggregate: "migration-transfer-task", Key: taskID}
	status := "succeeded"
	if errMsg != nil {
		status = "failed"
	}
	return r.session.Atomically(ctx, "migrationTasks.finish", func(fenced Session) error {
		tag, err := fenced.Exec(
			ctx, "migrationTasks.finish", key,
			`UPDATE $schema.migration_transfer_tasks
			 SET status = $2::text, completed_at = $3::bigint, updated_at = $3::bigint, error = $4::text,
			     lease_owner = NULL, lease_pod_name = NULL, lease_pod_uid = NULL, lease_restart_count = NULL, lease_expires_at = NULL
			 WHERE id = $1::text AND status = 'running' AND attempt = $5::integer AND attempt_id = $6::text AND lease_owner = $7::text
			 RETURNING revision`,
			taskID, status, completedAt, errMsg, claim.Attempt, claim.AttemptID, claim.LeaseOwner,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		rowsRaw, err := fenced.QueryRaw(ctx, "SELECT status, attempt, attempt_id, lease_owner FROM $schema.migration_transfer_tasks WHERE id = $1::text", taskID)
		if err != nil {
			return err
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return &MissingRecordError{Record: key}
		}
		cur := rows[0]
		if curStatus, _ := rowString(cur, "status"); curStatus != "running" {
			return &FenceMismatchError{Record: key, Fence: "status", Expected: []string{"running"}, Actual: curStatus}
		}
		return &FenceMismatchError{Record: key, Fence: "attemptId", Expected: claim, Actual: cur}
	})
}

// ArchiveRolledBackReturn preserves the completed receipts under a separate
// key so a new claim must copy again and take a fresh schedule snapshot.
// Call only in the serializable transaction that proved rollback and rearms
// the operation. A collision or unexpected row count aborts that transaction.
func (r *MigrationTasksRepo) ArchiveRolledBackReturn(ctx context.Context, uid, migrationID, archiveID, source string) error {
	if !r.session.Transactional() || archiveID == migrationID || archiveID == "" {
		return errors.New("return archive requires a transaction and distinct key")
	}
	tag, err := r.session.Exec(ctx, "migrationTasks.archiveReturn", RecordKey{Aggregate: "migration-transfer-task", Key: migrationID}, `UPDATE $schema.migration_transfer_tasks
		SET migration_id=$2, id=$2 || '__' || mode
		WHERE migration_id=$1 AND mode IN ('keys','pre') AND status='succeeded' AND source_gateway_id=$3`, migrationID, archiveID, source)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 2 {
		return errors.New("missing completed return transfers")
	}
	tag, err = r.session.Exec(ctx, "scheduleTransfers.archiveReturn", RecordKey{Aggregate: "schedule-transfer", Key: migrationID}, `UPDATE $schema.schedule_transfers SET migration_id=$3
		WHERE uid=$1 AND migration_id=$2 AND source_gateway_id=$4 AND restored_to=$4`, uid, migrationID, archiveID, source)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("missing restored return schedule")
	}
	return nil
}
