package platformstate

import "context"

func (r *UsersRepo) RecoverySchedule(ctx context.Context, uid, migrationID string) (map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "users.recovery.schedule", `SELECT uid,slug,migration_id AS "migrationId",source_gateway_id AS "sourceGatewayId",target_gateway_id AS "targetGatewayId",snapshot_at AS "snapshotAt",native_export AS "nativeExport",restored_to AS "restoredTo",restored_at AS "restoredAt" FROM $schema.schedule_transfers WHERE uid=$1 AND migration_id=$2`, uid, migrationID)
	if err != nil || len(rows) != 1 {
		return nil, err
	}
	return rows[0], nil
}
