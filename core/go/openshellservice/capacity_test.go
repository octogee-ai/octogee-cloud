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
