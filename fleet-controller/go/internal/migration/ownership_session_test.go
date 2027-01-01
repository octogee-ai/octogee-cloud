package migration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPostgresRetiredLoginWithOpenSession(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL fixture unavailable")
	}
	ctx := t.Context()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("PostgreSQL fixture unavailable")
	}
	defer db.Close(ctx)
	suffix := fmt.Sprintf("%024x", time.Now().UnixNano())
	old := "octogee_gateway_" + suffix
	owner := "octogee_builder_" + suffix
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE ROLE " + owner + " NOLOGIN")
	defer exec("DROP ROLE " + owner)
	exec("CREATE ROLE " + old + " LOGIN PASSWORD 'local-test-only'")
	defer exec("DROP ROLE " + old)
	exec("GRANT " + owner + " TO " + old)
	cfg := db.Config().Copy()
	cfg.User, cfg.Password = old, "local-test-only"
	active, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("fixture session failed")
	}
	defer active.Close(ctx)
	exec("ALTER ROLE " + old + " NOLOGIN")
	check := func(ctx context.Context, want bool) {
		t.Helper()
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if err := detachRetiredLogins(ctx, tx, OwnerBinding{Owner: owner, RetiredLogins: []string{old}}, ""); err != nil {
				return err
			}
			var got bool
			if err := tx.QueryRow(ctx, "SELECT pg_has_role($1::name,$2::name,'MEMBER')", old, owner).Scan(&got); err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("membership=%t want %t", got, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// PostgreSQL exposes the session owner's OID even when it hides the
	// session's query text. Exercise the guard as an unrelated ordinary role.
	observer := "fixture_observer_" + suffix
	exec("CREATE ROLE " + observer + " NOLOGIN NOSUPERUSER")
	defer exec("DROP ROLE " + observer)
	exec("GRANT " + observer + " TO CURRENT_USER")
	exec("SET ROLE " + observer)
	var visible bool
	err = db.QueryRow(ctx, `SELECT NOT pg_has_role(current_user,'pg_read_all_stats','USAGE')
      AND NOT pg_has_role(current_user,$1::name,'MEMBER')
      AND EXISTS(SELECT FROM pg_stat_activity WHERE pid=$2 AND usesysid=$1::name::regrole::oid)`, old, active.PgConn().PID()).Scan(&visible)
	if err != nil || !visible {
		t.Fatalf("ordinary session visibility: %v %v", visible, err)
	}
	check(ctx, true)
	exec("RESET ROLE")
	check(ctx, true)
	if err := active.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		var gone bool
		if err := db.QueryRow(ctx, "SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE usename=$1)", old).Scan(&gone); err != nil {
			t.Fatal(err)
		}
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture session still visible")
		}
		time.Sleep(10 * time.Millisecond)
	}
	check(ctx, false)
}
