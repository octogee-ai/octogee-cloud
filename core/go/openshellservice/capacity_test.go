package openshellservice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestDatabaseBudgetForRenewal(t *testing.T) {
	s := queued(t, 2, 0)
	limit := func(n int32) *pgxpool.Pool {
		cfg := s.db.Config()
		cfg.MaxConns = n
		db, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	if _, err := New(t.Context(), limit(2), testRoutes()); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("admitted a pool with no renewal capacity", err)
	}
	controller, err := New(t.Context(), limit(4), testRoutes())
	if err != nil {
		t.Fatal(err)
	}
	controller.routes["node"] = route{"realm", &heldCleanup{}}
	lease := confirmedLease(t, controller)
	_, release := holdProviderSlots(t, controller)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := controller.Command(ctx, lease)
	if err != nil || result.Placement == nil || !result.Placement.ExpiresAt.After(lease.ExpiresAt) {
		t.Fatal("renewal blocked while both cleanup slots in use", err)
	}
}

func TestObservedExpirySurvivesDatabaseRollback(t *testing.T) {
	for _, op := range []string{"renew", "reconcile", "reserve"} {
		t.Run(op, func(t *testing.T) {
			s := configured(t)
			s.routes["node"] = route{"realm", &heldCleanup{}}
			c := confirmedLease(t, s)
			ctx := t.Context()
			// Advance the clock only for the observing session. A new
			// controller continues on the original clock after this attempt.
			if _, err := s.db.Exec(ctx, `CREATE FUNCTION openshell_test.clock_timestamp() RETURNS timestamptz LANGUAGE SQL VOLATILE
 AS $$ SELECT pg_catalog.clock_timestamp() + interval '5 minutes' $$`); err != nil {
				t.Fatal(err)
			}
			cfg := s.db.Config()
			cfg.ConnConfig.RuntimeParams["search_path"] = "openshell_test, pg_catalog"
			db, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			fast, err := New(ctx, db, testRoutes())
			if err != nil {
				t.Fatal(err)
			}
			fast.routes["node"] = s.routes["node"]
			switch op {
			case "renew":
				_, err = fast.Command(ctx, c)
			case "reserve":
				_, err = fast.Command(ctx, request(15))
			case "reconcile":
				err = fast.Reconcile(ctx, c.PlacementID)
			}
			if !errors.Is(err, pool.ErrStale) {
				t.Fatal("accepted expired lease", err)
			}
			if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
				t.Fatal("renewed after rollback", err)
			}
			if err := s.Reconcile(ctx, c.PlacementID); !errors.Is(err, pool.ErrStale) {
				t.Fatal("provider considered expired placement live", err)
			}
			if _, err := s.Command(ctx, request(15)); !errors.Is(err, pool.ErrStale) {
				t.Fatal("reissued expired placement", err)
			}
		})
	}
}

func TestRenewalIsolatedByWorker(t *testing.T) {
	s := configured(t)
	ctx := t.Context()
	routes := testRoutes()
	second := routes["node"]
	second.Realm, second.Endpoint = "other", "https://other.invalid:17670"
	routes["second"] = second
	cfg := s.db.Config()
	cfg.MaxConns = 4
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	if _, err := New(ctx, small, routes); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("two routes accepted without room for control operations", err)
	}
	cfg.MaxConns = 5
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	controller, err := New(ctx, db, routes)
	if err != nil {
		t.Fatal(err)
	}
	controller.routes["node"] = route{"realm", &heldCleanup{}}
	controller.routes["second"] = route{"other", &heldCleanup{}}
	a := confirmedLease(t, controller)
	if _, err := controller.Command(ctx, pool.Command{Op: "register", WorkerID: "second", Realm: "other", Region: "test", Resources: slot}); err != nil {
		t.Fatal(err)
	}
	reserve := request(16)
	reserve.TenantID = "tenant-b"
	r, err := controller.Command(ctx, reserve)
	if err != nil || r.Placement.WorkerID != "second" {
		t.Fatal("second worker unavailable", err)
	}
	if err := controller.Reconcile(ctx, reserve.PlacementID); err != nil {
		t.Fatal(err)
	}
	b := pool.Command{Op: "renew", PlacementID: reserve.PlacementID, WorkerID: "second", Realm: "other", Epoch: 1, ExpiresAt: r.Placement.ExpiresAt}
	entered := make(chan time.Time, 1)
	controller.routes["node"] = route{"realm", delayedCheck{backend: &heldCleanup{}, after: func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		entered <- deadline
		<-ctx.Done()
		return ctx.Err()
	}}}
	blocked, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = controller.Command(blocked, a) }()
	defer func() { stop(); <-done }()
	var deadline time.Time
	select {
	case deadline = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first renewal failed to start")
	}
	quick, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if r, err := controller.Command(quick, b); err != nil || !r.Placement.ExpiresAt.After(b.ExpiresAt) {
		t.Fatal("slow worker blocked second renewal", err)
	}
	if _, err := controller.Command(quick, a); !errors.Is(err, pool.ErrCapacity) {
		t.Fatal("unbounded same-worker renewal", err)
	}
	if deadline.IsZero() || time.Until(deadline) > 10*time.Second {
		t.Fatal("unbounded renewal", deadline)
	}
}
