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

// Prefer cleanup on the first free slot, then alternate. A queue with no
// eligible work yields its turn. Order retries by due time alongside new
// entries, whose retry_after is initially negative infinity.
func (s *Service) due(ctx context.Context, limit int) ([]string, error) {
	return s.claim(ctx, limit, true)
}

func (s *Service) claim(ctx context.Context, limit int, cleanupFirst bool) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	// One transaction and round trip. Later picks see the earlier updates,
	// while competing replicas skip locked rows instead of double-dispatching.
	batch := new(pgx.Batch)
	for range min(limit, 4) {
		batch.Queue(`WITH candidate AS (
 SELECT id FROM openshell_test.placements
 WHERE body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL
 AND retry_after<=now()
 ORDER BY ((body->>'phase'='fenced')=$1) DESC,
 CASE WHEN retry_after='-infinity' THEN
 (COALESCE(body->>'fencedAt',body->>'reservedAt'))::timestamptz
 ELSE retry_after END,id
 LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE openshell_test.placements p SET retry_after=now()+interval '40 seconds'
 FROM candidate c WHERE p.id=c.id RETURNING p.id`, cleanupFirst)
		cleanupFirst = !cleanupFirst
	}
	result := s.db.SendBatch(ctx, batch)
	defer result.Close()
	var ids []string
	for range batch.Len() {
		var id string
		err := result.QueryRow().Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, result.Close()
}

// Run sweeps independently of dispatch. Refill a slot on completion instead
// of waiting another poll interval. Never reserve more background work than
// the local provider can handle. Reconcile bounds each attempt separately.
func (s *Service) Run(ctx context.Context) {
	s.runQueue(ctx, 15*time.Second)
}

func (s *Service) runQueue(ctx context.Context, grace time.Duration) {
	// Cancel claims and sweeps immediately. Let started provider calls
	// finish or time out within the same grace period as the HTTP server.
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	var wg sync.WaitGroup
	defer func() {
		deadline := time.AfterFunc(grace, cancel)
		defer deadline.Stop()
		wg.Wait()
	}()
	wg.Go(func() {
		ticker := time.NewTicker(queuePoll)
		defer ticker.Stop()
		for ctx.Err() == nil {
			attempt, cancel := context.WithTimeout(ctx, queueTimeout)
			_, err := s.Command(attempt, pool.Command{Op: "sweep"})
			cancel()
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
			var ids []string
			var err error
			if free >= 2 || cleanupFirst {
				ids, err = s.due(ctx, free)
			} else {
				ids, err = s.claim(ctx, free, false)
			}
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("OpenShell queue unavailable")
				}
			} else {
				if len(ids)%2 != 0 {
					cleanupFirst = !cleanupFirst
				}
				for _, id := range ids {
					if ctx.Err() != nil {
						return
					}
					running++
					wg.Go(func() {
						defer func() { completed <- struct{}{} }()
						if _, err := s.runProvider(ctx, work, id, nil); err != nil && ctx.Err() == nil {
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
