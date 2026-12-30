package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestPostgresMigrationWaitsForTheCutoverImport(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := fmt.Sprintf("go_cutover_%d", time.Now().UnixNano())
	ident, ledger := pgx.Identifier{schema}.Sanitize(), pgx.Identifier{schema + "_cutover"}.Sanitize()
	defer func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE; DROP SCHEMA IF EXISTS "+ledger+" CASCADE")
	}()
	migrate := func(target, source string) error {
		_, err := RunMigratePlatformState(ctx, map[string]string{
			"OCTOGEE_TEST_POSTGRES_DSN": dsn, "PLATFORM_STATE_SCHEMA": schema, "DEPLOYMENT_TARGET_ID": target, "PLATFORM_DB_CUTOVER_IMPORT_SOURCE_PROJECT": source,
		})
		return err
	}
	refused := func(target, source, reason string) {
		t.Helper()
		if err := migrate(target, source); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("got %v, want %q", err, reason)
		}
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	refused("", "", "DEPLOYMENT_TARGET_ID is required")
	if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, Through: 44}); err != nil {
		t.Fatal(err)
	}
	store := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	rt, err := Start(ctx, Options{Store: store, K8sClient: kube.NewClient("octogee-ns", &mockKubeTransport{}), DisableListening: true, Env: map[string]string{"NAMESPACE": "octogee-ns", "POD_NAME": "ctrl-pod-0", "INTERNAL_SERVICE_KEY": "fixture"}})
	if rt != nil {
		_ = rt.Shutdown(ctx)
	}
	if err == nil || !strings.Contains(err.Error(), "transfer lease") {
		t.Fatalf("controller without validated transfer receipts: %v", err)
	}
	if err := migrate("prod-central", ""); err != nil {
		t.Fatal(err)
	}
	const waiting = "no completed platform state import for prod-central"
	refused("test-central", "source", `belongs to deployment target "prod-central"`)
	refused("prod-central", "source", waiting)
	exec("CREATE SCHEMA " + ledger)
	exec("CREATE TABLE " + ledger + ".import_ledger (singleton boolean PRIMARY KEY DEFAULT true, target_id text, source_project text, row_count bigint, completed_at bigint)")
	exec("INSERT INTO " + ledger + ".import_ledger VALUES (true, 'prod-central', 'source', 10, 1000)")
	for _, change := range []struct{ column, bad, good string }{
		{"target_id", "'test-central'", "'prod-central'"},
		{"source_project", "'another'", "'source'"},
		{"row_count", "0", "10"},
		{"completed_at", "NULL", "1000"},
	} {
		exec("UPDATE " + ledger + ".import_ledger SET " + change.column + " = " + change.bad)
		refused("prod-central", "source", waiting)
		exec("UPDATE " + ledger + ".import_ledger SET " + change.column + " = " + change.good)
	}
	if err := migrate("prod-central", "source"); err != nil {
		t.Errorf("completed import: %v", err)
	}
}
