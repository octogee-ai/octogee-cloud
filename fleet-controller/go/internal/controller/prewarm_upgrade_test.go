package controller

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Exercise the Helm hook, including a new installation and a retry after the
// incumbent controller finishes its own work.
func TestPostgresPrewarmUpgrade(t *testing.T) {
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
	schema := fmt.Sprintf("go_prewarm_upgrade_%d", time.Now().UnixNano())
	ident := pgx.Identifier{schema}.Sanitize()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	defer exec("DROP SCHEMA IF EXISTS " + ident + " CASCADE")
	migrate := func() error {
		_, err := RunMigratePlatformState(ctx, map[string]string{
			"OCTOGEE_TEST_POSTGRES_DSN": dsn, "PLATFORM_STATE_SCHEMA": schema, "DEPLOYMENT_TARGET_ID": "fleet-fixture",
		})
		return err
	}
	if err := migrate(); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO ` + ident + `.operations (id,kind,status,created_by,created_at,input,steps,output) VALUES
		('pending','prewarm-gateway','pending','fixture',1,'{"mode":"guest-release"}','[]',null),
		('done','prewarm-gateway','succeeded','fixture',1,'{"mode":"guest-release"}','[]',null),
		('other','rollout','running','fixture',1,'{"mode":"guest-release"}','[]',null),
		('other-mode','prewarm-gateway','running','fixture',1,'{"mode":"other"}','[]',null),
		('current','prewarm-gateway','running','fixture',1,'{"mode":"guest-release","sourceSha":"fixture"}','[]','{"retainedVersion":"1"}')`)
	if err := migrate(); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO ` + ident + `.operations (id,kind,status,created_by,created_at,input,steps,output) VALUES
		('legacy','prewarm-gateway','running','fixture',1,'{"mode":"guest-release"}','[]','{"prewarmState":"booting"}'),
		('missing','prewarm-gateway','running','fixture',1,'{"mode":"guest-release"}','[]',null),
		('numeric','prewarm-gateway','running','fixture',1,'{"mode":"guest-release"}','[]','{"retainedVersion":1}'),
		('unknown','prewarm-gateway','running','fixture',1,'{"mode":"guest-release"}','[]','{"retainedVersion":"2"}')`)
	for range 2 {
		if err := migrate(); err == nil || !strings.Contains(err.Error(), "incompatible running guest-release prewarms (count=4)") {
			t.Fatalf("expected the same upgrade refusal on retry, got %v", err)
		}
	}
	exec(`UPDATE ` + ident + `.operations SET status='succeeded' WHERE id IN ('legacy','missing','numeric','unknown')`)
	if err := migrate(); err != nil {
		t.Fatal(err)
	}
}
