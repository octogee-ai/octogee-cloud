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

// Reconcile performs only empty-workspace operations. Workspace creation holds the
// per-realm advisory lock across CLI calls. The global admission row lock is
// acquired only after the provider returns. A concurrent release wins over late confirmation.
// An observed removal alone cannot free a slot. The independent verifier must
// establish provider quiescence even after a lost connection or process death.
func (s *Service) Reconcile(ctx context.Context, id string) error {
	_, err := s.reconcile(ctx, id, nil)
	return err
}

func (s *Service) reconcile(ctx context.Context, id string, renewal *pool.Command) (pool.Result, error) {
	return s.runProvider(ctx, ctx, id, renewal)
}

// stop prevents new work during queue shutdown. work gives provider calls
// already in progress time to record their outcome before cancellation.
func (s *Service) runProvider(stop, work context.Context, id string, renewal *pool.Command) (pool.Result, error) {
	if id == "" || len(id) > 63 {
		return pool.Result{}, pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(work, 35*time.Second)
	defer cancel()
	// One additional read-only check can run even when the two background
	// slots are full. A queue backlog must not silently expire healthy leases.
	lane := s.provider
	if renewal != nil {
		lane = s.renewal
		select {
		case lane <- struct{}{}:
		default:
			return pool.Result{}, pool.ErrCapacity
		}
	} else {
		select {
		case lane <- struct{}{}:
		case <-stop.Done():
			return pool.Result{}, stop.Err()
		case <-ctx.Done():
			return pool.Result{}, ctx.Err()
		}
	}
	defer func() { <-lane }()
	if err := stop.Err(); err != nil {
		return pool.Result{}, err
	}
	var result pool.Result
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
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
		sampled := time.Now()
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
		if renewal != nil && (p.Phase != "active" || renewal.WorkerID != p.WorkerID || renewal.Realm != p.Realm ||
			renewal.Epoch != p.Epoch || !renewal.ExpiresAt.Equal(p.ExpiresAt)) {
			return pool.ErrStale
		}
		// Convert the DB-clock lease to a local monotonic deadline before any
		// realm lock wait. Sample before sending the query, so query latency
		// can only shorten available time. Fenced cleanup has no lease limit.
		lease := ctx
		if p.Phase == "reserved" || p.Phase == "active" {
			var endLease context.CancelFunc
			lease, endLease = context.WithDeadline(ctx, sampled.Add(p.ExpiresAt.Sub(now)))
			defer endLease()
			if lease.Err() != nil {
				return pool.ErrStale
			}
		}
		if p.Phase == "reserved" {
			// Serialize inventory and admission per realm across replicas. Two
			// concurrent creates must not both take the last inventory slot.
			if _, err := tx.Exec(lease, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", p.Realm, realmLock); err != nil {
				return err
			}
			if err := tx.QueryRow(lease, "SELECT body,clock_timestamp() FROM openshell_test.placements WHERE id=$1", id).Scan(&p, &now); err != nil {
				return err
			}
			if p.Phase != "reserved" || !now.Before(p.ExpiresAt) {
				return pool.ErrStale
			}
		}
		if err := stop.Err(); err != nil {
			return err
		}
		if err := lease.Err(); err != nil {
			return err
		}
		switch p.Phase {
		case "reserved":
			uid, err := r.client.Ensure(lease, t)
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
		case "active":
			if err := r.client.Check(lease, t); err != nil {
				return err
			}
			// A concurrent release, drain or lease expiration wins, even when
			// the worker returned a successful observation.
			if renewal != nil {
				result, err = transition(ctx, tx, *renewal)
				return err
			}
			var live bool
			if err := tx.QueryRow(ctx, `SELECT body->>'phase'='active' AND
 (body->>'expiresAt')::timestamptz > clock_timestamp()
 FROM openshell_test.placements WHERE id=$1`, id).Scan(&live); err != nil {
				return err
			}
			if !live {
				return pool.ErrStale
			}
			return nil
		case "verified":
			return nil
		default:
			return pool.ErrConflict
		}
	})
	if err != nil {
		return pool.Result{}, err
	}
	return result, nil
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
