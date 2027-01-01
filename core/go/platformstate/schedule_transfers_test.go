package platformstate

import (
	"reflect"
	"testing"
)

func TestScheduleTransferColumns(t *testing.T) {
	t.Parallel()
	row := map[string]any{"uid": "u", "migration_id": "m", "slug": "s", "source_gateway_id": "src", "target_gateway_id": "dst", "records": []any{map[string]any{"sourceJobId": "job1"}}, "skipped": []any{}, "snapshot_at": int64(10), "restore_attempted_to": "dst", "restore_attempted_at": int64(20), "restored_to": "dst", "restored_at": int64(21), "restore_failures": []any{}, "revision": int64(1)}
	v := decodeScheduleTransfer(row)
	if v.Revision != "1" || v.MigrationID != "m" || v.SnapshotAt != 10 || v.RestoredTo != "dst" || v.NativeExport != nil {
		t.Fatalf("decoded %+v", v)
	}
	m := v.fields()
	for _, c := range scheduleTransfersTable.Columns {
		if !reflect.DeepEqual(row[c.Column], m[c.Field]) {
			t.Fatalf("field %s mismatch %v vs %v", c.Field, row[c.Column], m[c.Field])
		}
	}
}
