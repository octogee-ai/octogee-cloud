package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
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

// activeCaller can end the first context derived from it, as that context's own deadline would, without
// waiting for it. Done never closes, so work that uses the caller's context directly goes on.
type activeCaller struct {
	context.Context
	limits   chan func()
	expiring atomic.Bool
}

func (c *activeCaller) AfterFunc(end func()) func() bool {
	select {
	case c.limits <- end:
	default:
	}
	return func() bool { return true }
}

func (c *activeCaller) Done() <-chan struct{} { return make(chan struct{}) }

// Err gives the derived context its reason once, before that context ends. The caller itself has none.
func (c *activeCaller) Err() error {
	if c.expiring.CompareAndSwap(true, false) {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *activeCaller) expireLimit(t *testing.T) {
	t.Helper()
	select {
	case end := <-c.limits:
		c.expiring.Store(true)
		end()
	case <-time.After(10 * time.Second):
		t.Fatal("store administration derived no limit from its caller")
	}
}

func TestPostgresGatewayStoreAdminDeadline(t *testing.T) {
	t.Parallel()
	s, blocker := loginAdminFixture(t)
	ctx := t.Context()
	start := time.Now()
	if err := s.withAdmin(ctx, commitChanges, func(ctx context.Context, _ pgx.Tx) error {
		if deadline, ok := ctx.Deadline(); !ok || deadline.Before(start.Add(30*time.Second)) || deadline.After(time.Now().Add(30*time.Second)) {
			t.Errorf("store administration deadline = %v, want 30s", deadline.Sub(start))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+s.id); err != nil {
		t.Fatal(err)
	}
	// The store's own limit must end a wait for another controller's lock while the caller is still active.
	caller := &activeCaller{Context: ctx, limits: make(chan func(), 1)}
	issued := make(chan error, 1)
	go func() {
		issued <- s.provision(caller, "fixture", func() error { return nil })
	}()
	begin := time.After(time.Minute)
	for waiting := false; !waiting; {
		select {
		case err := <-issued:
			t.Fatalf("issued a login while another controller held its lock: %v", err)
		case <-begin:
			t.Fatal("store administration did not wait for the lock")
		case <-time.After(5 * time.Millisecond):
		}
		if err := blocker.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_locks waiting JOIN pg_locks held USING (locktype, database, classid, objid, objsubid) WHERE held.pid = pg_backend_pid() AND held.granted AND waiting.locktype = 'advisory' AND NOT waiting.granted)").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	caller.expireLimit(t)
	select {
	case err := <-issued:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("store administration failed with %v, want its deadline", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("store administration outlived its deadline")
	}
	if err := caller.Err(); err != nil {
		t.Fatalf("the caller ended too: %v", err)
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
