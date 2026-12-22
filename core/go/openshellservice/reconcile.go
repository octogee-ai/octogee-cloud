package openshellservice

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

// Reconcile performs only empty-workspace operations. Never hold the admission
// lock while talking to the CLI. A concurrent release wins over late confirmation.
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
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1,1627))", id).Scan(&locked); err != nil {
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
			if !now.Before(p.ExpiresAt) {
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

// Schedule a bounded batch across replicas. A crash leaves the reservation
// durable and retryable. Prioritize cleanup without monopolizing admission.
func (s *Service) due(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.db.Query(ctx, `WITH candidates AS (
 SELECT id FROM openshell_test.placements
 WHERE body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL
 AND retry_after<=now() ORDER BY (body->>'phase'='fenced') DESC,retry_after,id LIMIT $1 FOR UPDATE SKIP LOCKED)
 UPDATE openshell_test.placements p SET retry_after=now()+interval '40 seconds'
 FROM candidates c WHERE p.id=c.id RETURNING p.id`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Run owns expiration and best-effort retries. Operators can explicitly
// request reconciliation without waiting for a retry tick.
func (s *Service) Run(ctx context.Context) {
	sweep := time.NewTicker(5 * time.Second)
	defer sweep.Stop()
	slots := make(chan struct{}, 4)
	for {
		if _, err := s.Command(ctx, pool.Command{Op: "sweep"}); err != nil && ctx.Err() == nil {
			slog.Warn("OpenShell lease sweep unavailable")
		}
		if free := cap(slots) - len(slots); free > 0 {
			ids, err := s.due(ctx, free)
			if err != nil && ctx.Err() == nil {
				slog.Warn("OpenShell queue unavailable")
			}
			for _, id := range ids {
				slots <- struct{}{}
				go func() {
					defer func() { <-slots }()
					if err := s.Reconcile(ctx, id); err != nil && ctx.Err() == nil {
						slog.Warn("OpenShell placement reconciliation pending")
					}
				}()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
		}
	}
}
