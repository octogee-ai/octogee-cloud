package migration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestRetiredLoginWithOpenSession(t *testing.T) {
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
			if err := detachRetiredLogins(ctx, tx, OwnerBinding{Owner: owner, RetiredLogins: []string{old}}); err != nil {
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
