package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// libpq treats commas as host separators even inside socket paths.
func privateResetHost(host string) bool {
	return host == "127.0.0.1" || filepath.IsAbs(host) && !strings.Contains(host, ",") && filepath.Base(host) == "socket" && strings.HasPrefix(filepath.Base(filepath.Dir(host)), "oc-pg-")
}

func TestPostgresResetHost(t *testing.T) {
	if !privateResetHost("/tmp/oc-pg-test/socket") || privateResetHost("/tmp/a,/tmp/oc-pg-test/socket") || privateResetHost("localhost,/tmp/oc-pg-test/socket") {
		t.Fatal("expected a single private socket")
	}
}

// TestPostgresDisposableReset runs only in the reset database created by CI.
// Never derive a reset target from the connection string for ordinary tests.
func TestPostgresDisposableReset(t *testing.T) {
	host := os.Getenv("OCTOGEE_TEST_RESET_HOST")
	if host == "" {
		t.Skip("requires a private PostgreSQL reset fixture")
	}
	if !privateResetHost(host) {
		t.Fatal("expected a private test cluster")
	}
	for _, interrupted := range []bool{false, true} {
		name := "enabled logins"
		if interrupted {
			name = "interrupted reset under lock pressure"
		}
		if !t.Run(name, func(t *testing.T) { testDisposableReset(t, host, interrupted) }) {
			return
		}
	}
}
func testDisposableReset(t *testing.T, host string, interrupted bool) {
	const db = "octogee_ci_reset"
	const admin = "octogee_ci_admin"
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Neither pgx nor libpq may follow a laptop's service, address, or
	// failover list. Only the disposable TCP runner supplies a private port.
	port := "5432"
	password := ""
	if host == "127.0.0.1" {
		port = os.Getenv("OCTOGEE_TEST_RESET_PORT")
		n, err := strconv.ParseUint(port, 10, 16)
		password = os.Getenv("OCTOGEE_TEST_RESET_PASSWORD")
		if err != nil || n == 0 || password == "" {
			t.Fatal("expected a private reset port and fixture password")
		}
	}
	for _, pair := range os.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		if strings.HasPrefix(key, "PG") {
			t.Setenv(key, "")
		}
	}
	config, err := pgx.ParseConfig("sslmode=disable host=127.0.0.1 port=" + port)
	must(err)
	config.Host, config.Database, config.User = host, db, admin
	config.Password = password
	config.Fallbacks = nil
	connect := func(config *pgx.ConnConfig) *pgx.Conn {
		t.Helper()
		c, err := pgx.ConnectConfig(ctx, config)
		must(err)
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = c.Close(cleanup)
		})
		return c
	}
	execSQL := func(c *pgx.Conn, sql string) { t.Helper(); _, err := c.Exec(ctx, sql); must(err) }
	reset := func(want string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "psql", "-XqAtw", "-p", port, "-v", "ON_ERROR_STOP=1", "-h", host, "-U", admin, "-d", db, "-f", "../../../../scripts/ops/agent-store-reset.sql")
		cmd.Env = []string{"PGPASSWORD=" + password, "PGSSLMODE=disable", "LC_ALL=C"}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if want != "" {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 3 || !strings.Contains(stderr.String(), want) {
				t.Fatalf("expected psql refusal %q, got %v: %s", want, err, stderr.String())
			}
		} else if err != nil || strings.TrimSpace(string(out)) != "OCTOGEE_AGENT_STORE_RESET="+db {
			t.Fatalf("reset: %v: stdout %q stderr %s", err, out, stderr.String())
		}
	}
	// An interrupted run can leave the refusal fixture in this dedicated
	// database. Remove only our non-login role, then run the same guarded
	// reset used at the end of the test before seeding any new slots.
	c := connect(config)
	var leftover bool
	must(c.QueryRow(ctx, `SELECT EXISTS (
        SELECT FROM pg_roles r JOIN pg_auth_members m ON m.roleid=r.oid
        JOIN pg_roles a ON a.oid=m.member
        WHERE r.rolname='reset_foreign' AND NOT r.rolcanlogin
        AND a.rolname=current_user AND m.admin_option
        AND EXISTS (SELECT FROM pg_namespace WHERE nspname='reset_admin' AND nspowner=a.oid)
    )`).Scan(&leftover))
	if leftover {
		execSQL(c, "REVOKE CONNECT ON DATABASE "+db+" FROM reset_foreign; DROP ROLE reset_foreign")
	}
	must(c.Close(ctx))
	reset("")
	c = connect(config)
	var tables int
	// The fleet must exceed the available lock table, but each slot must fit.
	slots := 12
	must(c.QueryRow(ctx, `SELECT ceil(3.0 * current_setting('max_locks_per_transaction')::int *
 (current_setting('max_connections')::int + current_setting('autovacuum_max_workers')::int
 + current_setting('max_worker_processes')::int + current_setting('max_wal_senders')::int
 + current_setting('max_prepared_transactions')::int + 1) / (8*$1::int))::int`, slots).Scan(&tables))
	if !interrupted {
		slots, tables = 2, 1
	}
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
	// Existing sessions survive NOLOGIN. Verify both sessions and login
	// privileges before simulating an interrupted cleanup.
	execSQL(c, "CREATE ROLE reset_foreign NOLOGIN; GRANT CONNECT ON DATABASE "+db+" TO reset_foreign")
	must(c.Close(ctx))
	const refusal = "grants roles the fleet did not create: reset_foreign"
	reset(refusal)
	for i, session := range sessions {
		execSQL(session, fmt.Sprintf("SELECT * FROM reset_slot_%d.t_1", i))
	}
	c = connect(config)
	checkRoles := func(total, enabled int) {
		t.Helper()
		var present, logins int
		must(c.QueryRow(ctx, "SELECT count(*),count(*) FILTER (WHERE rolcanlogin) FROM pg_roles WHERE rolname=ANY($1::text[])", roles).Scan(&present, &logins))
		if present != total || logins != enabled {
			t.Fatalf("refusal left %d roles (%d logins), expected %d (%d logins)", present, logins, total, enabled)
		}
	}
	checkRoles(len(roles), slots)
	if interrupted {
		owner := pgx.Identifier{roles[len(roles)-1]}.Sanitize()
		execSQL(c, "GRANT "+owner+" TO CURRENT_USER WITH INHERIT TRUE")
		dropped := pgx.Identifier{roles[len(roles)-2]}.Sanitize()
		execSQL(c, "DROP SCHEMA reset_slot_11 CASCADE; GRANT "+dropped+" TO CURRENT_USER WITH SET TRUE; DROP OWNED BY "+dropped+" CASCADE; DROP ROLE "+dropped)
		for i := 0; i < slots-1; i++ {
			execSQL(c, "ALTER ROLE "+pgx.Identifier{roles[2*i]}.Sanitize()+" NOLOGIN")
		}
		must(c.Close(ctx))
		reset(refusal)
		c = connect(config)
		checkRoles(len(roles)-1, 0)
		for i, session := range sessions {
			execSQL(session, fmt.Sprintf("SELECT * FROM reset_slot_%d.t_1", i))
		}
		var remaining int
		must(c.QueryRow(ctx, "SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'reset_slot_%'").Scan(&remaining))
		if remaining != slots-1 {
			t.Fatalf("refusal left %d of %d schemas", remaining, slots-1)
		}
	}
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
