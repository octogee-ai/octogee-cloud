package platformstate

import "context"

type ScheduleTransfersRepo struct{ session Session }

var scheduleTransfersTable = TableSpec{Table: "schedule_transfers", Aggregate: "schedule-transfer", KeyColumns: []string{"uid", "migration_id"}, Columns: []ColumnSpec{
	col("uid", ColText), col("migrationId", ColText), col("slug", ColText), col("sourceGatewayId", ColText), col("targetGatewayId", ColText),
	col("records", ColJSONB), col("skipped", ColJSONB), col("snapshotAt", ColBigint), col("nativeExport", ColJSONB),
	col("restoreAttemptedTo", ColText), col("restoreAttemptedAt", ColBigint), col("restoredTo", ColText), col("restoredAt", ColBigint), col("restoreFailures", ColJSONB),
}}

type ScheduleTransfer struct {
	UID, MigrationID, Slug, SourceGatewayID, TargetGatewayID string
	Records, Skipped                                         []any
	SnapshotAt                                               int64
	NativeExport                                             map[string]any
	RestoreAttemptedTo, RestoredTo                           string
	RestoreAttemptedAt, RestoredAt                           int64
	RestoreFailures                                          []any
	Revision                                                 string
}

func decodeScheduleTransfer(row map[string]any) ScheduleTransfer {
	v := ScheduleTransfer{Revision: revisionOfRow(row)}
	v.UID, _ = rowString(row, "uid")
	v.MigrationID, _ = rowString(row, "migration_id")
	v.Slug, _ = rowString(row, "slug")
	v.SourceGatewayID, _ = rowString(row, "source_gateway_id")
	v.TargetGatewayID, _ = rowString(row, "target_gateway_id")
	v.Records, _ = row["records"].([]any)
	v.Skipped, _ = row["skipped"].([]any)
	v.SnapshotAt, _ = rowInt64(row, "snapshot_at")
	v.NativeExport, _ = row["native_export"].(map[string]any)
	v.RestoreAttemptedTo, _ = rowString(row, "restore_attempted_to")
	v.RestoreAttemptedAt, _ = rowInt64(row, "restore_attempted_at")
	v.RestoredTo, _ = rowString(row, "restored_to")
	v.RestoredAt, _ = rowInt64(row, "restored_at")
	v.RestoreFailures, _ = row["restore_failures"].([]any)
	return v
}
func (v ScheduleTransfer) fields() map[string]any {
	m := map[string]any{"uid": v.UID, "slug": v.Slug, "migrationId": v.MigrationID, "sourceGatewayId": v.SourceGatewayID, "targetGatewayId": v.TargetGatewayID, "records": v.Records, "skipped": v.Skipped, "snapshotAt": v.SnapshotAt}
	if v.NativeExport != nil {
		m["nativeExport"] = v.NativeExport
	}
	if v.RestoreAttemptedTo != "" {
		m["restoreAttemptedTo"] = v.RestoreAttemptedTo
		m["restoreAttemptedAt"] = v.RestoreAttemptedAt
	}
	if v.RestoredTo != "" {
		m["restoredTo"] = v.RestoredTo
		m["restoredAt"] = v.RestoredAt
	}
	if v.RestoreFailures != nil {
		m["restoreFailures"] = v.RestoreFailures
	}
	return m
}
func transferKey(uid, migrationID string) RecordTarget {
	return RecordTarget{Table: scheduleTransfersTable, Key: []any{uid, migrationID}}
}
func (r *ScheduleTransfersRepo) Get(ctx context.Context, uid, migrationID string) (*ScheduleTransfer, error) {
	row, err := SelectByKey(ctx, r.session, "builders.scheduleTransfers.get", transferKey(uid, migrationID))
	if err != nil || row == nil {
		return nil, err
	}
	v := decodeScheduleTransfer(row)
	return &v, nil
}
func (r *ScheduleTransfersRepo) Put(ctx context.Context, transfer ScheduleTransfer) error {
	return InsertRecord(ctx, r.session, "builders.scheduleTransfers.put", scheduleTransfersTable, transfer.fields(), true)
}
func (r *ScheduleTransfersRepo) Create(ctx context.Context, transfer ScheduleTransfer) error {
	return InsertRecord(ctx, r.session, "builders.scheduleTransfers.create", scheduleTransfersTable, transfer.fields(), false)
}
func (r *ScheduleTransfersRepo) Patch(ctx context.Context, uid, migrationID string, patch map[string]any, revision string) error {
	return UpdateRecord(ctx, r.session, "builders.scheduleTransfers.patch", transferKey(uid, migrationID), patch, RevisionFence(revision))
}
func (r *ScheduleTransfersRepo) ListUnrestored(ctx context.Context) ([]ScheduleTransfer, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.scheduleTransfers.listUnrestored", "SELECT * FROM $schema.schedule_transfers WHERE restored_to IS NULL AND native_export IS NULL ORDER BY snapshot_at, uid, migration_id")
	if err != nil {
		return nil, err
	}
	out := make([]ScheduleTransfer, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeScheduleTransfer(row))
	}
	return out, nil
}

func (r *ScheduleTransfersRepo) ListUnrestoredForUID(ctx context.Context, uid string) ([]ScheduleTransfer, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.scheduleTransfers.listUnrestoredForUID", "SELECT * FROM $schema.schedule_transfers WHERE uid = $1::text AND restored_to IS NULL AND native_export IS NULL ORDER BY snapshot_at, migration_id", uid)
	if err != nil {
		return nil, err
	}
	out := make([]ScheduleTransfer, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeScheduleTransfer(row))
	}
	return out, nil
}
