package platformstate

import (
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestPostgresMigration38PruneErasedTransferOrphans(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	settings, err := SettingsFromOS()
	if err != nil {
		t.Fatalf("SettingsFromOS: %v", err)
	}
	pool, err := NewPool(ctx, settings, "go-mig-38-test")
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	schema := fmt.Sprintf("platform_mig38_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		t.Fatalf("drop schema: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	}()

	if _, err := Migrate(ctx, pool, MigrateOptions{
		Schema:             schema,
		Through:            37,
		DeploymentTargetID: "go-ci-target",
	}); err != nil {
		t.Fatalf("Migrate through 37: %v", err)
	}

	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, Qualify(sql, schema)); err != nil {
			t.Fatalf("exec failed: %v\nSQL: %s", err, sql)
		}
	}

	exec(`
		INSERT INTO $schema.users(uid, slug, lifecycle_status)
		VALUES ('u-live', 'bob', 'active');

		INSERT INTO $schema.gateways(gateway_id, created_at, created_by, updated_at, updated_by, latest_release, desired_release, desired_status, config_schema_version, gateway_class, image_profile, owner_uid)
		VALUES
			('gw-old', 100, 'operator', 100, 'operator', 0, 0, 'running', 1, 'isolated', 'isolated', 'u-live'),
			('gw-new', 500, 'operator', 500, 'operator', 0, 0, 'running', 1, 'isolated', 'isolated', 'u-live');

		INSERT INTO $schema.operations(id, kind, created_at, started_at, status, input, created_by, input_uid)
		VALUES
			('op-reused-missing-gw', 'migrate-user', 500, 500, 'running', '{}', 'operator', 'u-live'),
			('op-reused-new-gw', 'migrate-user', 500, 500, 'running', '{}', 'operator', 'u-live'),
			('op-legit-same', 'migrate-user', 200, 200, 'succeeded', '{}', 'operator', 'u-live'),
			('op-legit-old-gw', 'migrate-user', 500, 500, 'running', '{}', 'operator', 'u-live'),
			('op-legit-unstarted', 'migrate-user', 200, NULL, 'pending', '{}', 'operator', 'u-live'),
			('op-running-reused', 'migrate-user', 500, 500, 'running', '{}', 'operator', 'u-live');

		INSERT INTO $schema.migration_transfer_tasks(id, kind, migration_id, slug, mode, source_gateway_id, target_gateway_id, status, attempt, attempt_id, created_at, updated_at, started_at)
		VALUES
			-- 1. Terminal tasks whose operation was deleted (erased user) -> DELETED
			('mig-erased-ok__keys', 'transfer', 'mig-erased-ok', 'gone', 'keys', 'shared-a', 'gw-gone', 'succeeded', 1, 'a1', 150, 160, 150),
			('mig-erased-fail__final', 'transfer', 'mig-erased-fail', 'gone', 'final', 'shared-a', 'gw-gone', 'failed', 1, 'a2', 150, 160, 150),
			-- 2. Terminal tasks colliding with newer operation and absent/newer gateway -> DELETED
			('mig-op-reused-missing-gw__keys', 'transfer', 'mig-op-reused-missing-gw', 'bob', 'keys', 'shared-a', 'gw-absent', 'succeeded', 1, 'a3', 150, 160, 150),
			('mig-op-reused-new-gw__final', 'transfer', 'mig-op-reused-new-gw', 'bob', 'final', 'shared-a', 'gw-new', 'failed', 1, 'a4', 150, 160, 150),
			-- 3. Legitimate terminal tasks -> PRESERVED
			('mig-op-legit-same__keys', 'transfer', 'mig-op-legit-same', 'bob', 'keys', 'shared-a', 'gw-old', 'succeeded', 1, 'a5', 200, 210, 200),
			('mig-op-legit-old-gw__pre', 'transfer', 'mig-op-legit-old-gw', 'bob', 'pre', 'shared-a', 'gw-old', 'succeeded', 1, 'a6', 200, 210, 200),
			('mig-op-legit-unstarted__pre', 'transfer', 'mig-op-legit-unstarted', 'bob', 'pre', 'shared-a', 'gw-absent', 'failed', 1, 'a7', 200, 210, 200),
			-- 4. Running tasks -> PRESERVED
			('mig-running-orphan__keys', 'transfer', 'mig-running-orphan', 'gone', 'keys', 'shared-a', 'gw-gone', 'running', 1, 'a8', 150, 160, 150),
			('mig-op-running-reused__final', 'transfer', 'mig-op-running-reused', 'bob', 'final', 'shared-a', 'gw-new', 'running', 1, 'a9', 150, 160, 150),
			-- Archived rollback tasks: live preserved, erased deleted
			('rollback-op-legit-same-200__keys', 'transfer', 'rollback-op-legit-same-200', 'bob', 'keys', 'shared-a', 'gw-old', 'succeeded', 1, 'a10', 200, 210, 200),
			('rollback-erased-150__keys', 'transfer', 'rollback-erased-150', 'gone', 'keys', 'shared-a', 'gw-gone', 'succeeded', 1, 'a11', 150, 160, 150);

		INSERT INTO $schema.schedule_transfers(uid, migration_id, slug, source_gateway_id, target_gateway_id, records, skipped, snapshot_at)
		VALUES ('u-live', 'mig-op-legit-same', 'bob', 'shared-a', 'gw-old', '[]', '[]', 200);
	`)

	// Insert an orphaned schedule_transfers row bypassing the FK trigger (simulating legacy/imported orphan data).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, Qualify(`
		INSERT INTO $schema.schedule_transfers(uid, migration_id, slug, source_gateway_id, target_gateway_id, records, skipped, snapshot_at)
		VALUES ('u-erased', 'mig-erased-ok', 'gone', 'shared-a', 'gw-gone', '[]', '[]', 150)`, schema)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	res, err := Migrate(ctx, pool, MigrateOptions{
		Schema:             schema,
		DeploymentTargetID: "go-ci-target",
	})
	if err != nil {
		t.Fatalf("Migrate to latest: %v", err)
	}
	if res.Version != 38 || !reflect.DeepEqual(res.Applied, []int{38}) {
		t.Fatalf("expected migration 38 applied, got %+v", res)
	}

	listIDs := func(sql string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, Qualify(sql, schema))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	gotTasks := listIDs("SELECT id FROM $schema.migration_transfer_tasks ORDER BY id")
	wantTasks := []string{
		"mig-op-legit-old-gw__pre",
		"mig-op-legit-same__keys",
		"mig-op-legit-unstarted__pre",
		"mig-op-running-reused__final",
		"mig-running-orphan__keys",
		"rollback-op-legit-same-200__keys",
	}
	if !reflect.DeepEqual(gotTasks, wantTasks) {
		t.Fatalf("remaining migration_transfer_tasks:\n got: %v\nwant: %v", gotTasks, wantTasks)
	}

	gotSchedules := listIDs("SELECT uid FROM $schema.schedule_transfers ORDER BY uid")
	wantSchedules := []string{"u-live"}
	if !reflect.DeepEqual(gotSchedules, wantSchedules) {
		t.Fatalf("remaining schedule_transfers:\n got: %v\nwant: %v", gotSchedules, wantSchedules)
	}

	res2, err := Migrate(ctx, pool, MigrateOptions{
		Schema:             schema,
		DeploymentTargetID: "go-ci-target",
	})
	if err != nil {
		t.Fatalf("Migrate idempotent: %v", err)
	}
	if res2.Version != 38 || len(res2.Applied) != 0 {
		t.Fatalf("expected idempotent migration at 38, got %+v", res2)
	}
}
