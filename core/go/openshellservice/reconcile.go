package openshellservice

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

// Separate advisory key spaces for provider writes and inventory admission.
const (
	placementLock int64 = 1627
	realmLock     int64 = 1628
)

// Reconcile performs only empty-workspace operations. Provider writes hold the
// per-realm advisory lock across CLI calls. The global admission row lock is
// released before calling the CLI. A concurrent release wins over late confirmation.
// An observed removal alone cannot free a slot. The independent verifier must
// establish provider quiescence even after a lost connection or process death.
func (s *Service) Reconcile(ctx context.Context, id string) error {
	if id == "" || len(id) > 63 {
		return pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	// Bound CLI concurrency across HTTP requests and the retry loop. Wait
	// outside the database pool and leave connections for independent proofs.
	select {
	case s.provider <- struct{}{}:
		defer func() { <-s.provider }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, $2))", id, placementLock).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return pool.ErrConflict
		}
		var p pool.Placement
		var now time.Time
		var removed bool
		err := tx.QueryRow(ctx, "SELECT body,clock_timestamp(),removed_at IS NOT NULL FROM openshell_test.placements WHERE id=$1", id).Scan(&p, &now, &removed)
		if errors.Is(err, pgx.ErrNoRows) {
			return pool.ErrStale
		}
		if err != nil {
			return err
		}
		r, ok := s.routes[p.WorkerID]
		if !ok || r.realm != p.Realm {
			return pool.ErrStale
		}
		t := worker.Target{Realm: p.Realm, Workspace: p.WorkspaceName, Subject: p.GatewayID, PlacementID: id, WorkspaceID: p.WorkspaceID, Generation: p.Epoch}
		switch p.Phase {
		case "reserved":
			// Serialize inventory and admission per realm across replicas. Two
			// concurrent creates must not both take the last inventory slot.
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", p.Realm, realmLock); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "SELECT body,clock_timestamp() FROM openshell_test.placements WHERE id=$1", id).Scan(&p, &now); err != nil {
				return err
			}
			if p.Phase != "reserved" || !now.Before(p.ExpiresAt) {
				return pool.ErrStale
			}
			uid, err := r.client.Ensure(ctx, t)
			if err != nil {
				return err
			}
			_, err = transition(ctx, tx, pool.Command{Op: "confirm", WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, PlacementID: id, WorkspaceID: uid})
			return err
		case "fenced":
			if removed {
				return nil
			}
			if err := r.client.Remove(ctx, t); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE openshell_test.placements SET removed_at=clock_timestamp() WHERE id=$1", id)
			return err
		case "active", "verified":
			return nil
		default:
			return pool.ErrConflict
		}
	})
}

// Recheck withdraws the old removal observation before contacting the
// provider. A failed or interrupted rescan stays eligible for background
// cleanup. Verification locks the same row, so stale receipts cannot win
// after this change commits. A verified name may already have been reused.
func (s *Service) Recheck(ctx context.Context, id string) error {
	if id == "" || len(id) > 63 {
		return pool.ErrInvalid
	}
	tag, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET removed_at=NULL,retry_after='-infinity'
 WHERE id=$1 AND body->>'phase'='fenced' AND removed_at IS NOT NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pool.ErrStale
	}
	return s.Reconcile(ctx, id)
}
