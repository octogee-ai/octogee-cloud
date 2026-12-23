package openshellservice

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	result, _, err := s.runProvider(ctx, ctx, id, renewal, nil)
	return result, err
}

// Persist ownership before opening the lifecycle transaction. A second
// replica cannot supersede a live write on session loss. Never expire a
// guard by wall time. A crashed owner requires proof of quiescence.
func (s *Service) guardWrite(ctx context.Context, id string) (string, bool, error) {
	var token string
	var creating bool
	// Do not lose the token when a request is cancelled between the
	// autocommit and the response. Dispatch still checks the caller's
	// context, and releases any acquired token on that path.
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	admission, cancel := context.WithTimeout(context.WithoutCancel(ctx), queueTimeout)
	defer cancel()
	err := s.db.QueryRow(admission, `INSERT INTO openshell_test.provider_writes(placement,realm,creating)
 SELECT id,body->>'realm',body->>'phase'='reserved' FROM openshell_test.placements
 WHERE id=$1 AND body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL
 ON CONFLICT DO NOTHING RETURNING token::text,creating`, id).Scan(&token, &creating)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return token, creating, err
}

func (s *Service) releaseWrite(id, token string) error {
	ctx, cancel := context.WithTimeout(context.Background(), queueTimeout)
	defer cancel()
	tag, err := s.db.Exec(ctx, "DELETE FROM openshell_test.provider_writes WHERE placement=$1 AND token=$2::uuid", id, token)
	if err == nil && tag.RowsAffected() != 1 {
		return pool.ErrConflict
	}
	return err
}

// stop prevents new work during queue shutdown. work gives provider calls
// already in progress time to record their outcome before cancellation.
// For queue claims the caller owns the provider slot through dispatch.
func (s *Service) runProvider(stop, work context.Context, id string, renewal *pool.Command, claim *queueClaim) (pool.Result, bool, error) {
	if id == "" || len(id) > 63 {
		return pool.Result{}, false, pool.ErrInvalid
	}
	if err := stop.Err(); err != nil {
		return pool.Result{}, false, err
	}
	timeout := 35 * time.Second
	if renewal != nil {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(work, timeout)
	defer cancel()
	// Include admission, DB acquisition and advisory locks in shutdown
	// cancellation until a provider call is ready to start.
	stopAdmission := context.AfterFunc(stop, cancel)
	defer stopAdmission()
	// A stalled check can consume only its own worker's renewal slot.
	// Unknown workers never allocate lanes.
	lane := s.provider
	if renewal != nil {
		lane = s.renewal[renewal.WorkerID]
		if lane == nil || s.routes[renewal.WorkerID].realm != renewal.Realm {
			return pool.Result{}, false, pool.ErrStale
		}
		select {
		case lane <- struct{}{}:
		default:
			return pool.Result{}, false, pool.ErrCapacity
		}
	} else if claim == nil {
		select {
		case lane <- struct{}{}:
		case <-ctx.Done():
			return pool.Result{}, false, ctx.Err()
		}
	}
	if claim == nil {
		defer func() { <-lane }()
	}
	var token string
	var creating bool
	var err error
	if renewal == nil {
		token, creating, err = s.guardWrite(ctx, id)
		if err != nil {
			return pool.Result{}, false, err
		}
	}
	var endLease context.CancelFunc
	defer func() {
		if endLease != nil {
			endLease()
		}
	}()
	var started bool
	var result pool.Result
	// Every read after a lock wait needs a fresh snapshot, regardless of
	// the session's default isolation level.
	err = s.lifecycleTx(ctx, func(tx *lifecycleTransaction) error {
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
		// A release or replacement claim can overtake a dispatcher during
		// provider admission or a realm lock wait. Never inherit that work.
		query := `SELECT body,clock_timestamp(),removed_at IS NOT NULL,
 (SELECT GREATEST(` + clockFloor + `, ` + usageFloor + `) FROM openshell_test.control WHERE singleton)
 FROM openshell_test.placements WHERE id=$1`
		args := []any{id}
		if claim != nil {
			query += ` AND xmin=$2 AND retry_after=$3 AND retry_after>clock_timestamp()
 AND removed_at IS NULL AND body->>'phase' IN ('reserved','fenced')`
			args = append(args, claim.version, claim.retryAfter)
		}
		readPlacement := func(ctx context.Context) error {
			var floor time.Time
			err := tx.QueryRow(ctx, query, args...).Scan(&p, &now, &removed, &floor)
			if errors.Is(err, pgx.ErrNoRows) {
				return pool.ErrStale
			}
			if err == nil && (p.Phase == "reserved" || p.Phase == "active") {
				if now.Before(floor) {
					return pool.ErrStale
				}
				if !now.Before(p.ExpiresAt) {
					return observeClock(ctx, tx, now, pool.ErrStale)
				}
			}
			return err
		}
		sampled := time.Now()
		if err := readPlacement(ctx); err != nil {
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
			lease, endLease = context.WithDeadline(ctx, sampled.Add(p.ExpiresAt.Sub(now)))
			tx.commitCtx = lease
			if lease.Err() != nil {
				return pool.ErrStale
			}
		}
		if p.Phase == "reserved" || (p.Phase == "fenced" && !removed) {
			if token == "" || creating != (p.Phase == "reserved") {
				return pool.ErrConflict
			}
		}
		if p.Phase == "reserved" {
			// Serialize inventory and admission per realm across replicas. Two
			// concurrent creates must not both take the last inventory slot.
			// Bound the server-side wait even if the client disconnects.
			// Restore the previous timeout before touching any other locks.
			var previous string
			if err := tx.QueryRow(lease, "SHOW lock_timeout").Scan(&previous); err != nil {
				return err
			}
			if _, err := tx.Exec(lease, "SET LOCAL lock_timeout = '750ms'"); err != nil {
				return err
			}
			if _, err := tx.Exec(lease, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", p.Realm, realmLock); err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
					return pool.ErrConflict
				}
				return err
			}
			if _, err := tx.Exec(lease, "SELECT set_config('lock_timeout',$1,true)", previous); err != nil {
				return err
			}
			if err := readPlacement(lease); err != nil {
				return err
			}
			if p.Phase != "reserved" || !now.Before(p.ExpiresAt) {
				return pool.ErrStale
			}
		}
		// Disarm shutdown cancellation only at the provider boundary.
		// If cancellation won, do not begin work on the detached context.
		if !stopAdmission() || stop.Err() != nil {
			return stop.Err()
		}
		if err := lease.Err(); err != nil {
			return err
		}
		// A successful provider response is not a lease extension. Keep
		// control and placement lock waits inside the monotonic deadline
		// even if PostgreSQL's wall clock stalls before expiry.
		finishLease := func(c pool.Command) error {
			r, err := transition(lease, tx, c)
			if err != nil {
				return err
			}
			result = r
			return lease.Err()
		}
		switch p.Phase {
		case "reserved":
			started = true
			uid, err := r.client.Ensure(lease, t)
			if err != nil {
				return err
			}
			return finishLease(pool.Command{Op: "confirm", WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, PlacementID: id, WorkspaceID: uid})
		case "fenced":
			if removed {
				return nil
			}
			started = true
			if err := r.client.Remove(ctx, t); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE openshell_test.placements SET removed_at=clock_timestamp() WHERE id=$1", id)
			return err
		case "active":
			started = true
			if err := r.client.Check(lease, t); err != nil {
				return err
			}
			// A concurrent release, drain or lease expiration wins, even when
			// the worker returned a successful observation.
			if renewal != nil {
				return finishLease(*renewal)
			}
			if err := readPlacement(lease); err != nil {
				return err
			}
			if p.Phase != "active" {
				return pool.ErrStale
			}
			return observeClock(lease, tx, now, nil)
		case "verified":
			return nil
		default:
			return pool.ErrConflict
		}
	})
	// The CLI has returned and the transaction has ended. A cleanup error
	// must be visible even when the provider also failed.
	if token != "" {
		if releaseErr := s.releaseWrite(id, token); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}
	if err != nil {
		return pool.Result{}, started, err
	}
	return result, started, nil
}

// Recheck withdraws the old removal observation before contacting the
// provider. A failed or interrupted rescan stays eligible for background
// cleanup. Verification locks the same row, so stale receipts cannot win
// after this change commits. A verified name may already have been reused.
func (s *Service) Recheck(ctx context.Context, id string, expected uint64) error {
	if id == "" || len(id) > 63 || expected > 1<<63-1 {
		return pool.ErrInvalid
	}
	// Generation zero is the original observation. Advance even if the
	// rescan later fails so a retry cannot restore the withdrawn evidence.
	tag, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET removed_at=NULL,retry_after='-infinity',
 body=jsonb_set(body,'{removalGeneration}',to_jsonb(coalesce((body->>'removalGeneration')::bigint,0)+1))
 WHERE id=$1 AND body->>'phase'='fenced' AND removed_at IS NOT NULL
 AND coalesce((body->>'removalGeneration')::numeric,0)=$2::bigint
 AND $2::bigint<9223372036854775807`, id, int64(expected))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pool.ErrStale
	}
	return s.Reconcile(ctx, id)
}
