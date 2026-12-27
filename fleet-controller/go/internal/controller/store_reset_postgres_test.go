package controller

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestPostgresDisposableReset runs only in the reset database created by CI.
// Never derive a reset target from the connection string for ordinary tests.
func TestPostgresDisposableReset(t *testing.T) {
	host := os.Getenv("OCTOGEE_TEST_RESET_HOST")
	if host == "" {
		t.Skip("requires a private PostgreSQL reset fixture")
	}
	if host != "127.0.0.1" && (!filepath.IsAbs(host) || filepath.Base(host) != "socket" || !strings.HasPrefix(filepath.Base(filepath.Dir(host)), "oc-pg-")) {
		t.Fatal("expected a private test cluster")
	}
	const db = "octogee_ci_reset"
	const admin = "octogee_ci_admin"
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	config, err := pgx.ParseConfig("sslmode=disable")
	must(err)
	config.Host, config.Database, config.User = host, db, admin
	connect := func(config *pgx.ConnConfig) *pgx.Conn {
		t.Helper()
		c, err := pgx.ConnectConfig(ctx, config)
		must(err)
		t.Cleanup(func() { c.Close(t.Context()) })
		return c
	}
	execSQL := func(c *pgx.Conn, sql string) { t.Helper(); _, err := c.Exec(ctx, sql); must(err) }
	reset := func(want string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "psql", "-XqAt", "-v", "ON_ERROR_STOP=1", "-h", host, "-U", admin, "-d", db, "-f", "../../../../core/src/agent-store-reset.sql")
		out, err := cmd.CombinedOutput()
		if want != "" {
			if err == nil || !strings.Contains(string(out), want) {
				t.Fatalf("expected refusal %q, got %v: %s", want, err, out)
			}
		} else if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "OCTOGEE_AGENT_STORE_RESET="+db) {
			t.Fatalf("reset: %v: %s", err, out)
		}
	}
	c := connect(config)
	var tables int
	// The fleet must exceed the available lock table, but each slot must fit.
	const slots = 12
	must(c.QueryRow(ctx, `SELECT ceil(3.0 * current_setting('max_locks_per_transaction')::int *
 (current_setting('max_connections')::int + current_setting('autovacuum_max_workers')::int
 + current_setting('max_worker_processes')::int + current_setting('max_wal_senders')::int
 + current_setting('max_prepared_transactions')::int + 1) / (8*$1::int))::int`, slots).Scan(&tables))
	execSQL(c, "CREATE SCHEMA reset_admin")
	var sessions []*pgx.Conn
	var roles []string
	for i := range slots {
		s := gatewayStore{id: fmt.Sprintf("reset-%d", i), scope: db, owner: "shared"}
		if i == 1 {
			s.uid = "reset-builder"
			s.owner = "builder:" + s.uid
		}
		const token = "synthetic-test-only"
		must(pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error { return s.issue(ctx, tx, token, func() error { return nil }) }))
		login := config.Copy()
		login.User, login.Password = s.login(), token
		client := connect(login)
		var owner string
		must(client.QueryRow(ctx, "SELECT current_user").Scan(&owner))
		roles = append(roles, s.login(), owner)
		schema := fmt.Sprintf("reset_slot_%d", i)
		execSQL(client, "CREATE SCHEMA "+schema)
		execSQL(client, fmt.Sprintf(`DO $$ BEGIN FOR i IN 1..%d LOOP
 EXECUTE format('CREATE TABLE %s.t_%%s (id text PRIMARY KEY, payload jsonb)', i);
 END LOOP; END $$`, tables, schema))
		if i < 2 {
			sessions = append(sessions, client)
		} else {
			must(client.Close(ctx))
		}
	}
	// A grant outside the fleet must stop a partially completed reset before
	// terminating live sessions or touching the remaining stores.
	execSQL(c, "DROP SCHEMA reset_slot_11 CASCADE; CREATE ROLE reset_foreign NOLOGIN; GRANT CONNECT ON DATABASE "+db+" TO reset_foreign")
	must(c.Close(ctx))
	reset("grants roles the fleet did not create: reset_foreign")
	for i, session := range sessions {
		execSQL(session, fmt.Sprintf("SELECT * FROM reset_slot_%d.t_1", i))
	}
	c = connect(config)
	execSQL(c, "REVOKE CONNECT ON DATABASE "+db+" FROM reset_foreign; DROP ROLE reset_foreign")
	must(c.Close(ctx))
	reset("")
	for _, session := range sessions {
		if session.Ping(ctx) == nil {
			t.Fatal("reset left a gateway connected")
		}
	}
	c = connect(config)
	var clean bool
	must(c.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname=ANY($1::text[]))
 AND NOT EXISTS (SELECT FROM pg_namespace WHERE nspname LIKE 'reset_%')
 AND (SELECT count(*) FROM pg_extension WHERE extname IN ('vector','pg_trgm','unaccent'))=3
 AND (SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=current_database())=current_user`, roles).Scan(&clean))
	if !clean {
		t.Fatal("reset left fleet objects or changed the database owner or extensions")
	}
}
