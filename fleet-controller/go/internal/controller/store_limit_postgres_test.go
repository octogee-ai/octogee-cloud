package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func loginAdminFixture(t *testing.T) (gatewayStore, *pgx.Conn) {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	conn, err := connectAgentStore(t.Context(), dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return gatewayStore{id: fmt.Sprintf("fixture-%d", time.Now().UnixNano()), admin: dsn, scope: conn.Config().Database, owner: "shared"}, conn
}

func TestPostgresGatewayStoreAdminDeadline(t *testing.T) {
	t.Parallel()
	s, blocker := loginAdminFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	if _, err := blocker.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+s.id); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := s.provision(ctx, "fixture", func() error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || time.Since(start) < 29*time.Second {
		t.Fatalf("expected store deadline before caller deadline, elapsed=%v caller=%v err=%v", time.Since(start), ctx.Err(), err)
	}
}

// Deliver a concurrent operator change after PostgreSQL has returned the
// first limit, before the controller can act on it.
type afterBudgetRead struct {
	pgx.Tx
	change func() error
}

type budgetRow struct {
	pgx.Row
	after func() error
}

func (r budgetRow) Scan(dest ...any) error {
	if err := r.Row.Scan(dest...); err != nil {
		return err
	}
	return r.after()
}

func (tx *afterBudgetRead) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	row := tx.Tx.QueryRow(ctx, q, args...)
	if tx.change == nil {
		return row
	}
	after := tx.change
	tx.change = nil
	return budgetRow{row, after}
}

func TestPostgresGatewayStoreConcurrentHold(t *testing.T) {
	ctx := t.Context()
	s, admin := loginAdminFixture(t)
	login := pgx.Identifier{s.login()}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE ROLE "+login+" LOGIN CONNECTION LIMIT 40"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "DROP ROLE "+login); err != nil {
			t.Error(err)
		}
	}()
	conn, err := connectAgentStore(ctx, s.admin)
	if err != nil {
		t.Fatal("second connection unavailable")
	}
	defer conn.Close(ctx)
	var observed int
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		probe := &afterBudgetRead{Tx: tx, change: func() error {
			bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := admin.Exec(bounded, "ALTER ROLE "+login+" CONNECTION LIMIT 0")
			return err
		}}
		var e error
		observed, e = s.capLogin(ctx, probe)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := admin.QueryRow(ctx, "SELECT rolconnlimit FROM pg_roles WHERE rolname=$1", s.login()).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if observed != 0 || stored != 0 {
		t.Fatalf("operator hold lost: returned %d, committed %d", observed, stored)
	}
}
