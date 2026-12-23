package openshellservice

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

const (
	queueTimeout = 3 * time.Second
	queuePoll    = 5 * time.Second
)

type queueClaim struct {
	id         string
	retryAfter time.Time
	version    uint32
}

// Prefer cleanup on the first free slot, then alternate. A queue with no
// eligible work yields its turn. Order retries by due time alongside new
// entries, whose retry_after is initially negative infinity.
func (s *Service) due(ctx context.Context, limit int) ([]queueClaim, error) {
	return s.claim(ctx, limit, true)
}

func (s *Service) claim(ctx context.Context, limit int, cleanupFirst bool) ([]queueClaim, error) {
	if limit <= 0 || len(s.routes) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	// A newer replica may register workers after this one starts. Filter
	// before the row lock so only a matching local route can delay a retry.
	realms := make(map[string]string, len(s.routes))
	for id, r := range s.routes {
		realms[id] = r.realm
	}
	// Later picks see earlier updates in this transaction. Competing
	// replicas skip locked rows instead of double-dispatching.
	batch := new(pgx.Batch)
	for range min(limit, 4) {
		batch.Queue(`WITH candidate AS (
 SELECT id FROM openshell_test.placements
 WHERE body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL
 AND retry_after<=now() AND ($2::jsonb->>(body->>'workerId'))=body->>'realm'
 ORDER BY ((body->>'phase'='fenced')=$1) DESC,
 CASE WHEN retry_after='-infinity' THEN
 COALESCE(NULLIF((body->>'fencedAt')::timestamptz,'0001-01-01T00:00:00Z'::timestamptz),
          (body->>'reservedAt')::timestamptz)
 ELSE retry_after END,id
 LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE openshell_test.placements p SET retry_after=now()+interval '40 seconds'
 FROM candidate c WHERE p.id=c.id RETURNING p.id,p.retry_after,p.xmin`, cleanupFirst, realms)
		cleanupFirst = !cleanupFirst
	}
	// An implicit batch can commit before the client decodes its results.
	// Commit only after all claim tokens have been read and the batch closed.
	var claims []queueClaim
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		result := tx.SendBatch(ctx, batch)
		defer result.Close()
		for range batch.Len() {
			var claim queueClaim
			err := result.QueryRow().Scan(&claim.id, &claim.retryAfter, &claim.version)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			claims = append(claims, claim)
		}
		return result.Close()
	})
	return claims, err
}

func (s *Service) returnClaim(work context.Context, claim queueClaim) {
	// Grace bounds started provider work. Returning an unstarted claim
	// has its own queueTimeout even when that grace has run out.
	s.rescheduleClaim(context.WithoutCancel(work), claim, 0)
}

// Match the row version as well as the retry deadline so a concurrent
// transition or replacement claim wins even on a timestamp collision.
func (s *Service) rescheduleClaim(work context.Context, claim queueClaim, delay time.Duration) {
	ctx, cancel := context.WithTimeout(work, queueTimeout)
	defer cancel()
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// If COMMIT is still in flight, the previous row version won't
		// match the claim. Lock by ID first, then check ownership in a
		// fresh snapshot after that transaction commits or rolls back.
		if _, err := tx.Exec(ctx, "SELECT id FROM openshell_test.placements WHERE id=$1 FOR UPDATE", claim.id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE openshell_test.placements SET retry_after=
 CASE WHEN $4::bigint=0 THEN '-infinity'::timestamptz
 ELSE least(retry_after,clock_timestamp()+$4*interval '1 millisecond') END
 WHERE id=$1 AND retry_after=$2 AND xmin=$3 AND removed_at IS NULL
 AND body->>'phase' IN ('reserved','fenced')`, claim.id, claim.retryAfter, claim.version, delay.Milliseconds())
		return err
	})
	if err != nil {
		slog.Warn("OpenShell queue claim release unavailable")
	}
}

// Reserve provider slots before taking durable claims. An idle replica
// can immediately pick up work that this process has no capacity to run.
// The caller releases one slot per successful claim.
func (s *Service) claimAvailable(ctx context.Context, free int, cleanupFirst bool) ([]queueClaim, error) {
	reserved := 0
reserve:
	for reserved < free {
		select {
		case s.provider <- struct{}{}:
			reserved++
		default:
			break reserve
		}
	}
	if reserved == 0 {
		return nil, nil
	}
	claims, err := s.claim(ctx, reserved, reserved > 1 || cleanupFirst)
	used := len(claims)
	if err != nil {
		used = 0
	}
	for range reserved - used {
		<-s.provider
	}
	return claims, err
}

// Run sweeps independently of dispatch. Refill a slot on completion instead
// of waiting another poll interval. Never reserve more background work than
// the local provider can handle. Reconcile bounds each attempt separately.
func (s *Service) Run(ctx context.Context) {
	s.runQueue(ctx, 15*time.Second)
}

func (s *Service) runQueue(ctx context.Context, grace time.Duration) {
	s.dispatch(ctx, context.WithoutCancel(ctx), grace)
}

// RunOwned drains on ordinary shutdown but never outlives ownership.
func (s *Service) RunOwned(ctx, owner context.Context) {
	s.dispatch(ctx, owner, 15*time.Second)
}

func (s *Service) dispatch(ctx, owner context.Context, grace time.Duration) {
	// Stop admission and sweeps immediately. Start the provider grace
	// period on the stop signal, even if a claim batch is in flight.
	work, cancel := context.WithCancel(owner)
	defer cancel()
	stopTimer := context.AfterFunc(ctx, func() {
		select {
		case <-time.After(grace):
			cancel()
		case <-work.Done():
		}
	})
	defer stopTimer()
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		// Join foreground calls through their last release attempt. Later calls
		// handle retries independently.
		s.foreground.Lock()
		s.stopped = true
		s.foreground.Unlock()
		s.drainReleases(ctx)
	}()
	wg.Go(func() {
		ticker := time.NewTicker(queuePoll)
		defer ticker.Stop()
		for ctx.Err() == nil {
			attempt, cancel := context.WithTimeout(ctx, queueTimeout)
			_, err := s.Command(attempt, pool.Command{Op: "sweep"})
			cancel()
			retry, stop := context.WithTimeout(ctx, queueTimeout)
			s.retryReleases(retry)
			stop()
			if err != nil && ctx.Err() == nil {
				slog.Warn("OpenShell lease sweep unavailable")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	ticker := time.NewTicker(queuePoll)
	defer ticker.Stop()
	completed := make(chan struct{}, cap(s.provider))
	running := 0
	cleanupFirst := true
	for ctx.Err() == nil {
		free := cap(completed) - running
		if free > 0 {
			claims, err := s.claimAvailable(ctx, free, cleanupFirst)
			if err != nil {
				// Count uncertain commits against the same concurrency bound.
				running += len(claims)
				s.returnBatch(work, claims, &wg, completed)
				if ctx.Err() == nil {
					slog.Warn("OpenShell queue unavailable")
				}
				// Returned partial claims immediately signal completion.
				// Keep the next database attempt on the failure backoff.
				select {
				case <-ctx.Done():
					return
				case <-time.After(queuePoll):
				}
			} else {
				if len(claims)%2 != 0 {
					cleanupFirst = !cleanupFirst
				}
				// Account for the entire committed batch, even on shutdown.
				for _, claim := range claims {
					running++
					wg.Go(func() {
						defer func() { completed <- struct{}{} }()
						_, started, err := s.runProvider(ctx, work, claim.id, nil, &claim)
						<-s.provider
						if !started && ctx.Err() != nil {
							s.returnClaim(work, claim)
						} else if !started && errors.Is(err, pool.ErrConflict) {
							// A late create can briefly hold the placement
							// lock. Avoid both a tight loop and the full
							// provider-failure backoff for an unstarted call.
							s.rescheduleClaim(work, claim, time.Second)
						} else if err != nil && ctx.Err() == nil {
							slog.Warn("OpenShell placement reconciliation pending")
						}
					})
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-completed:
			running--
		case <-ticker.C:
		}
	}
}

func (s *Service) returnBatch(ctx context.Context, claims []queueClaim, wg *sync.WaitGroup, completed chan<- struct{}) {
	for _, claim := range claims {
		wg.Go(func() { s.returnClaim(ctx, claim); completed <- struct{}{} })
	}
}

func (s *Service) drainReleases(ctx context.Context) {
	// In-flight calls can fail their first release after the periodic
	// sweep has stopped. Give their tokens a separate, bounded drain.
	drain, stop := context.WithTimeout(context.WithoutCancel(ctx), queueTimeout)
	defer stop()
	for drain.Err() == nil {
		pending := false
		s.releases.Range(func(_, _ any) bool { pending = true; return false })
		if !pending {
			return
		}
		s.retryReleases(drain)
		select {
		case <-drain.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
}
