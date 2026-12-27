package openshellservice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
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
	guardLock     int64 = 1631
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
	if err := ctx.Err(); err != nil {
		return pool.Result{}, err
	}
	// Run's shutdown writer joins already admitted work. New calls
	// must not wait behind a provider holding the drain open.
	if !s.foreground.TryRLock() {
		return pool.Result{}, pool.ErrCapacity
	}
	defer s.foreground.RUnlock()
	result, _, err := s.runProvider(ctx, ctx, id, renewal, nil)
	// Callers may still use foreground reconciliation after Run exits.
	// Without the periodic sweep a failed release needs its own retry.
	if s.stopped && err != nil {
		s.drainReleases(ctx)
	}
	return result, err
}

// Persist ownership before opening the lifecycle transaction. A second
// replica cannot supersede a live write on session loss. Never expire a
// guard by wall time. A crashed owner requires proof of quiescence.
func (s *Service) guardWrite(ctx context.Context, id string) (string, bool, error) {
	return s.guardWriteUsing(ctx, id, s.withGuardLock)
}

func newToken() string {
	var nonce [16]byte
	rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:])
}

type admissionTx func(context.Context, string, func(pgx.Tx) error) error

// While holding the placement row, use a fresh snapshot of observer
// admission. A live database session cannot prove that the observer's
// monotonic lease still holds while a canceled provider call unwinds.
func checkObserver(ctx context.Context, tx pgx.Tx, id string) error {
	var blocked bool
	err := tx.QueryRow(ctx, "SELECT blocked FROM openshell_test.check_intents WHERE placement=$1", id).Scan(&blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if blocked {
		return pool.ErrStale
	}
	return pool.ErrConflict
}

func (s *Service) guardLease(ctx context.Context, c *pool.Command, run admissionTx) (string, error) {
	token := newToken()
	owned := false
	err := run(ctx, token, func(tx pgx.Tx) error {
		if c.Op == "check" {
			var active bool
			err := tx.QueryRow(ctx, `WITH claimed AS (
 INSERT INTO openshell_test.check_intents(placement,token,blocked)
 SELECT id,$2::text::uuid,false FROM openshell_test.placements
 WHERE id=$1 AND body->>'phase'='active' FOR UPDATE ON CONFLICT DO NOTHING RETURNING 1)
 SELECT EXISTS(SELECT FROM claimed),EXISTS(SELECT FROM openshell_test.placements
 WHERE id=$1 AND body->>'phase'='active')`, c.PlacementID, token).Scan(&owned, &active)
			if err == nil && active && !owned {
				// A fence can win after the first snapshot saw active.
				// Pending observers, including those between transactions,
				// are retryable until a terminal observation is recorded.
				var busy bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM openshell_test.placements p LEFT JOIN openshell_test.check_intents i ON i.placement=p.id
 WHERE p.id=$1 AND p.body->>'phase'='active' AND NOT coalesce(i.blocked,false))`, c.PlacementID).Scan(&busy); err != nil {
					return err
				}
				if busy {
					return pool.ErrConflict
				}
				return pool.ErrStale
			}
			return err
		}
		// Compare fleet ownership before admitting any provider observation.
		owner := map[string]string{}
		if c.FleetBinding != "" {
			// Serialize admission with claim rotation. The commit-time
			// check below still fences a takeover during the provider call.
			var current bool
			err := tx.QueryRow(ctx, `SELECT true FROM openshell_test.fleet_claims WHERE workspace=$1 AND token=$2 FOR UPDATE`,
				pool.WorkspaceName(c.AgentID), fleetDigest(*c, c.FleetClaim)).Scan(&current)
			if errors.Is(err, pgx.ErrNoRows) {
				return pool.ErrStale
			}
			if err != nil {
				return err
			}
			owner = map[string]string{"tenantId": c.TenantID, "builderId": c.BuilderID, "agentId": c.AgentID, "gatewayId": c.GatewayID}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO openshell_test.lease_intents(placement,token,blocked)
 SELECT id,$6::text::uuid,false FROM openshell_test.placements
 WHERE id=$1 AND body->>'phase'='active'
 AND (body->>'expiresAt')::timestamptz=$2 AND body->>'workerId'=$3
 AND body->>'realm'=$4 AND (body->>'epoch')::numeric=$5::numeric
 AND coalesce(body->>'fleetBinding','')=$7::text
 AND body @> $8::jsonb FOR UPDATE
 ON CONFLICT DO NOTHING`, c.PlacementID, c.ExpiresAt, c.WorkerID, c.Realm, c.Epoch, token,
			c.FleetBinding, owner)
		if err != nil {
			return err
		}
		owned = tag.RowsAffected() == 1
		if !owned {
			// The binding may have changed during the lock wait. A
			// competing renewal is retryable. Only the intent owner
			// may sample expiry, as it can preserve the observation.
			var busy bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM openshell_test.placements p LEFT JOIN openshell_test.lease_intents i ON i.placement=p.id
 WHERE p.id=$1 AND p.body->>'phase'='active' AND NOT coalesce(i.blocked,false)
 AND (p.body->>'expiresAt')::timestamptz=$2 AND p.body->>'workerId'=$3
 AND p.body->>'realm'=$4 AND (p.body->>'epoch')::numeric=$5::numeric
 AND coalesce(p.body->>'fleetBinding','')=$6::text
 AND p.body @> $7::jsonb)`,
				c.PlacementID, c.ExpiresAt, c.WorkerID, c.Realm, c.Epoch,
				c.FleetBinding, owner).Scan(&busy)
			if err != nil {
				return err
			}
			if busy {
				return pool.ErrConflict
			}
			return pool.ErrStale
		}
		return checkObserver(ctx, tx, c.PlacementID)
	})
	if err != nil {
		if owned {
			err = errors.Join(err, s.completeWrite(token, completedWrite{id: c.PlacementID, checking: c.Op == "check"}))
		}
		return "", err
	}
	if !owned {
		return "", nil
	}
	return token, nil
}

func (s *Service) guardWriteUsing(ctx context.Context, id string, run admissionTx) (string, bool, error) {
	token := newToken()
	var creating, owned bool
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	admission, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	err := run(admission, token, func(tx pgx.Tx) error {
		err := tx.QueryRow(admission, `INSERT INTO openshell_test.provider_writes(placement,realm,creating,token)
 SELECT id,body->>'realm',body->>'phase'='reserved',$2::text::uuid FROM openshell_test.placements
 WHERE id=$1 AND body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL FOR UPDATE
 ON CONFLICT DO NOTHING RETURNING creating`, id, token).Scan(&creating)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err == nil && creating {
			tag, e := tx.Exec(admission, "INSERT INTO openshell_test.lease_intents(placement,token,blocked) VALUES($1,$2::text::uuid,false) ON CONFLICT DO NOTHING", id, token)
			if e != nil {
				return e
			}
			if tag.RowsAffected() != 1 {
				return pool.ErrStale
			}
		}
		owned = err == nil
		return err
	})
	if err != nil {
		// Resolve a lost COMMIT response by the token generated before INSERT.
		if owned {
			err = errors.Join(err, s.releaseWrite(id, token))
		}
		return "", false, err
	}
	if !owned {
		return "", false, nil
	}
	return token, creating, nil
}

// A new read-committed snapshot after the advisory wait sees the outcome
// even if the first connection disappeared during commit.
func (s *Service) withGuardLock(ctx context.Context, token string, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", token, guardLock); err != nil {
			return err
		}
		return fn(tx)
	})
}

type completedWrite struct {
	id, workspace string
	uncertain     bool
	checking      bool
}

func releaseIntent(ctx context.Context, tx pgx.Tx, id, token string) error {
	_, err := tx.Exec(ctx, "DELETE FROM openshell_test.lease_intents WHERE placement=$1 AND token=$2::text::uuid AND NOT blocked", id, token)
	return err
}

func (s *Service) releaseWrite(id, token string) error {
	return s.completeWrite(token, completedWrite{id: id})
}
func (s *Service) completeWrite(token string, write completedWrite) error {
	ctx, cancel := context.WithTimeout(context.Background(), queueTimeout)
	defer cancel()
	return s.finishRelease(ctx, write, token)
}
func (s *Service) finishRelease(ctx context.Context, write completedWrite, token string) error {
	err := s.withGuardLock(ctx, token, func(tx pgx.Tx) error {
		return releaseToken(ctx, tx, write, token)
	})
	// Only failed releases are eligible for retry. Publishing earlier
	// lets a sweep consume a second connection waiting on our own lock.
	if err != nil {
		s.releases.Store(token, write)
	} else {
		s.releases.Delete(token)
	}
	return err
}
func releaseToken(ctx context.Context, tx pgx.Tx, write completedWrite, token string) error {
	// The release and identity pin commit together. On uncertain
	// completion retain the guard until this exact release can be replayed.
	if write.workspace != "" {
		if _, err := tx.Exec(ctx, `INSERT INTO openshell_test.provider_identity(placement,workspace_id)
    SELECT placement,$3 FROM openshell_test.provider_writes WHERE placement=$1 AND token=$2::text::uuid
    ON CONFLICT (placement) DO NOTHING`, write.id, token, write.workspace); err != nil {
			return err
		}
	}
	if write.checking {
		sql := "DELETE FROM openshell_test.check_intents WHERE placement=$1 AND token=$2::text::uuid AND NOT blocked"
		if write.uncertain {
			sql = "UPDATE openshell_test.check_intents SET blocked=true WHERE placement=$1 AND token=$2::text::uuid"
		}
		_, err := tx.Exec(ctx, sql, write.id, token)
		return err
	}
	if write.uncertain {
		if _, err := tx.Exec(ctx, "UPDATE openshell_test.lease_intents SET blocked=true WHERE placement=$1 AND token=$2::text::uuid", write.id, token); err != nil {
			return err
		}
	} else {
		if err := releaseIntent(ctx, tx, write.id, token); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "DELETE FROM openshell_test.provider_writes WHERE placement=$1 AND token=$2::text::uuid", write.id, token)
	return err
}
func (s *Service) retryReleases(ctx context.Context) {
	// Give slow statements the same budget as the initial release. A
	// second slot lets unrelated guards clear behind a blocked deletion.
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	slots := make(chan struct{}, 2)
	var wg sync.WaitGroup
	s.releases.Range(func(key, value any) bool {
		select {
		case <-ctx.Done():
			return false
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				// Concurrent drains must also skip already claimed tokens.
				if value != nil && s.releases.CompareAndSwap(key, value, nil) {
					_ = s.finishRelease(ctx, value.(completedWrite), key.(string))
				}
			})
			return ctx.Err() == nil
		}
	})
	wg.Wait()
}

// stop prevents new work during queue shutdown. work gives provider calls
// already in progress time to record their outcome before cancellation.
// For queue claims the caller owns the provider slot through dispatch.
func (s *Service) runProvider(stop, work context.Context, id string, renewal *pool.Command, claim *queueClaim) (pool.Result, bool, error) {
	return s.providerCall(stop, work, id, renewal, claim, nil)
}

// CheckWorkspace verifies the exact active lease against the live provider
// before a trusted workload starts. A fence racing the read may never turn
// this operation into a create, a grant, a renewal or a removal.
func (a *PlacementAuthority) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	current, err := a.Admit(ctx, p.PlacementID, p.Epoch)
	if err != nil {
		return err
	}
	if current != p {
		return pool.ErrStale
	}
	s := a.service
	if !s.foreground.TryRLock() {
		return pool.ErrCapacity
	}
	defer s.foreground.RUnlock()
	if s.stopped {
		return pool.ErrStale
	}
	_, _, err = s.providerCall(ctx, ctx, p.PlacementID, nil, nil, &p)
	return err
}

func (s *Service) providerCall(stop, work context.Context, id string, renewal *pool.Command, claim *queueClaim, expected *pool.Placement) (pool.Result, bool, error) {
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
	if renewal == nil && expected == nil {
		token, creating, err = s.guardWrite(ctx, id)
		if err != nil {
			return pool.Result{}, false, err
		}
	}
	// Commit intent independently of the deferred expiry check. Only the
	// successful transition may clear it once commit has become possible.
	// If we lose the result, release and sweep still work, but no replica
	// can renew the old lease even after a database clock rollback.
	checking := renewal == nil && token == "" && claim == nil
	if renewal != nil || checking {
		intent := renewal
		if checking {
			intent = &pool.Command{Op: "check", PlacementID: id}
		}
		token, err = s.guardLease(ctx, intent, s.withGuardLock)
		if err != nil {
			return pool.Result{}, false, err
		}
	}
	if token == "" {
		if expected != nil {
			return pool.Result{}, false, pool.ErrStale
		}
		// Another placement may own the realm's create guard. Without
		// a durable intent we cannot safely observe lease expiry.
		st, err := s.Inspect(ctx, id)
		if err != nil {
			return pool.Result{}, false, err
		}
		if r, ok := s.routes[st.Placement.WorkerID]; !ok || r.realm != st.Placement.Realm {
			return pool.Result{}, false, pool.ErrStale
		}
		phase := st.Placement.Phase
		if phase == "reserved" || phase == "fenced" && st.RemovedAt == nil {
			return pool.Result{}, false, pool.ErrConflict
		}
		if claim == nil && (phase == "verified" || phase == "fenced" && st.RemovedAt != nil) {
			return pool.Result{}, false, nil
		}
		return pool.Result{}, false, pool.ErrStale
	}
	var observedExpiry time.Time
	var endLease context.CancelFunc
	defer func() {
		if endLease != nil {
			endLease()
		}
	}()
	write := completedWrite{id: id, checking: checking}
	var started, released bool
	var leaseTx *lifecycleTransaction
	var leaseEnd time.Time
	expired := false
	var result pool.Result
	// Every read after a lock wait needs a fresh snapshot, regardless of
	// the session's default isolation level.
	err = s.lifecycleTx(ctx, func(tx *lifecycleTransaction) error {
		var locked bool
		lockSQL := "SELECT pg_try_advisory_xact_lock(hashtextextended($1, $2))"
		if checking || renewal != nil {
			// Both operations only read provider state. The renewal
			// intent serializes writers, and removal remains exclusive.
			lockSQL = "SELECT pg_try_advisory_xact_lock_shared(hashtextextended($1, $2))"
		}
		if err := tx.QueryRow(ctx, lockSQL, id, placementLock).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return pool.ErrConflict
		}
		var p pool.Placement
		var now time.Time
		var removed, blocked bool
		// A release or replacement claim can overtake a dispatcher during
		// provider admission or a realm lock wait. Never inherit that work.
		query := `SELECT body,clock_timestamp(),removed_at IS NOT NULL,
 EXISTS (SELECT FROM openshell_test.lease_intents WHERE placement=$1 AND blocked),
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
			err := tx.QueryRow(ctx, query, args...).Scan(&p, &now, &removed, &blocked, &floor)
			if errors.Is(err, pgx.ErrNoRows) {
				return pool.ErrStale
			}
			if err == nil && expected != nil && p != *expected {
				return pool.ErrStale
			}
			if err == nil && checking && p.Phase == "active" {
				if blocked || !observedExpiry.IsZero() && !p.ExpiresAt.Equal(observedExpiry) {
					return pool.ErrStale
				}
				observedExpiry = p.ExpiresAt
			}
			if err == nil && renewal == nil && checking != (p.Phase == "active") {
				return pool.ErrStale
			}
			if err == nil && (p.Phase == "reserved" || p.Phase == "active") {
				if now.Before(floor) {
					return pool.ErrStale
				}
				if !now.Before(p.ExpiresAt) {
					expired = true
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
		if t.WorkspaceID == "" {
			err := tx.QueryRow(ctx, "SELECT workspace_id FROM openshell_test.provider_identity WHERE placement=$1", id).Scan(&t.WorkspaceID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if t.WorkspaceID == "" {
				t.ObserveWorkspace = func(uid string) {
					if write.workspace == "" {
						write.workspace = uid
					}
				}
			}
		}
		if renewal != nil && (p.Phase != "active" || renewal.WorkerID != p.WorkerID || renewal.Realm != p.Realm ||
			renewal.Epoch != p.Epoch || !renewal.ExpiresAt.Equal(p.ExpiresAt)) {
			return pool.ErrStale
		}
		// Convert the DB-clock lease to a local monotonic deadline before any
		// realm lock wait. Sample before sending the query, so query latency
		// can only shorten available time. Fenced cleanup has no lease limit.
		lease := ctx
		if p.Phase == "reserved" || p.Phase == "active" {
			leaseEnd = sampled.Add(p.ExpiresAt.Sub(now))
			lease, endLease = context.WithDeadline(ctx, leaseEnd)
			tx.commitCtx = lease
			if lease.Err() != nil {
				return pool.ErrStale
			}
		}
		if p.Phase == "reserved" || (p.Phase == "fenced" && !removed) {
			if creating != (p.Phase == "reserved") {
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
			sampled = time.Now()
			if err := readPlacement(lease); err != nil {
				return err
			}
			if p.Phase != "reserved" || !now.Before(p.ExpiresAt) {
				return pool.ErrStale
			}
			// A clock step during admission can reduce remaining time.
			// Nest the refreshed budget so it can never extend the first.
			cancelFirst := endLease
			var cancelRefresh context.CancelFunc
			if refreshed := sampled.Add(p.ExpiresAt.Sub(now)); refreshed.Before(leaseEnd) {
				leaseEnd = refreshed
			}
			lease, cancelRefresh = context.WithDeadline(lease, leaseEnd)
			endLease = func() { cancelRefresh(); cancelFirst() }
			tx.commitCtx = lease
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
			leaseTx = tx
			r, err := s.transitionAt(lease, tx, c, func(now time.Time) {
				expired = expired || !now.Before(p.ExpiresAt)
			})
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
			if write.workspace == "" {
				write.workspace = uid
			}
			if write.workspace != uid || t.WorkspaceID != "" && t.WorkspaceID != uid {
				return pool.ErrConflict
			}
			if err := finishLease(pool.Command{Op: "confirm", WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, PlacementID: id, WorkspaceID: uid}); err != nil {
				return err
			}
			if err := recordAllocation(lease, tx, id, true, result.Placement.ConfirmedAt); err != nil {
				return err
			}
			// Confirmation must never outlive its guard release, even if
			// the controller exits as soon as PostgreSQL commits.
			released = true
			return releaseToken(lease, tx, completedWrite{id: id, workspace: uid}, token)
		case "fenced":
			if removed {
				return nil
			}
			started = true
			if err := r.client.Remove(ctx, t); err != nil {
				return err
			}
			var at time.Time
			if err := tx.QueryRow(ctx, "UPDATE openshell_test.placements SET removed_at=clock_timestamp() WHERE id=$1 RETURNING removed_at", id).Scan(&at); err != nil {
				return err
			}
			if err := recordAllocation(ctx, tx, id, false, at); err != nil {
				return err
			}
			released = true
			return releaseToken(ctx, tx, write, token)
		case "active":
			started = true
			if err := r.client.Check(lease, t); err != nil {
				return err
			}
			// A concurrent release, drain or lease expiration wins, even when
			// the worker returned a successful observation.
			if renewal != nil {
				if err := finishLease(*renewal); err != nil {
					return err
				}
				// A check may have started during our provider call. Only
				// the observer or a fence may clear its durable intent.
				if err := checkObserver(lease, tx, id); err != nil {
					return err
				}
				if err := releaseIntent(lease, tx, id, token); err != nil {
					return err
				}
				released = true
				return nil
			}
			// Take a fresh snapshot after a concurrent fence commits.
			if _, err := tx.Exec(lease, "SELECT FROM openshell_test.control WHERE singleton FOR UPDATE"); err != nil {
				return err
			}
			if err := readPlacement(lease); err != nil {
				return err
			}
			if p.Phase != "active" {
				return pool.ErrStale
			}
			leaseTx = tx
			if err := observeClock(lease, tx, now, nil); err != nil {
				return err
			}
			released = true
			return releaseToken(lease, tx, write, token)
		case "verified":
			return nil
		default:
			return pool.ErrConflict
		}
	})
	// The CLI has returned and the transaction has ended. A cleanup error
	// must be visible even when the provider also failed.
	// A lost rejection cannot reopen a lease after clock rollback.
	// Preserve expiry even when recording the clock floor failed, or the
	// local monotonic lease ended while the database clock stood still.
	write.uncertain = expired || (!leaseEnd.IsZero() && !time.Now().Before(leaseEnd)) || leaseTx != nil && leaseTx.uncertainCommit
	if !released || err != nil {
		if releaseErr := s.completeWrite(token, write); releaseErr != nil {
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
