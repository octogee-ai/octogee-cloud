package openshellservice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

func queued(t *testing.T, fenced, reserved int) *Service {
	t.Helper()
	s := fixture(t)
	ctx := t.Context()
	capacity := pool.Resources{MilliCPU: 50000, MemoryMiB: 102400, Tasks: 51200, DiskMiB: 51200, Inodes: 500000, Slots: 98}
	for _, c := range []pool.Command{{Op: "configure", Resources: capacity}, {Op: "register", WorkerID: "node", Realm: "realm", Region: "test", Resources: capacity}} {
		s.mustCommand(t, ctx, c)
	}
	for i := range fenced + reserved {
		c := request(i)
		s.mustCommand(t, ctx, c)
		if i < fenced {
			s.mustCommand(t, ctx, pool.Command{Op: "release", Epoch: c.Epoch, PlacementID: c.PlacementID, Realm: "realm", WorkerID: "node"})
		}
	}
	return s
}

func TestConflictAfterGraceReturnsClaim(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	claims, err := s.due(t.Context(), 1)
	requireOK(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.rescheduleClaim(ctx, claims[0], time.Second)
	var short bool
	requireOK(t, s.db.QueryRow(t.Context(), "SELECT retry_after<=now()+interval '1 second' FROM openshell_test.placements WHERE id='p0'").Scan(&short))
	if !short {
		t.Fatal("unstarted work left on long backoff")
	}
}

func TestOddBatchesAlternatePriority(t *testing.T) {
	t.Parallel()
	s := queued(t, 5, 5)
	s.provider = make(chan struct{}, 3)
	for _, first := range []bool{true, false} {
		claims, err := s.claimAvailable(t.Context(), 3, first)
		requireOK(t, err)
		if len(claims) != 3 {
			t.Fatal(claims)
		}
		for i, c := range claims {
			<-s.provider
			status, err := s.Inspect(t.Context(), c.id)
			requireOK(t, err)
			if (status.Placement.Phase == "fenced") != (first == (i%2 == 0)) {
				t.Fatal(first, i, status.Placement.Phase)
			}
		}
	}
}

func TestQueueFairClaimsAndRetry(t *testing.T) {
	t.Parallel()
	s := queued(t, 32, 2)
	ctx := t.Context()
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT id FROM openshell_test.placements WHERE id='p0' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	claims, err := s.due(ctx, 4)
	var ids []string
	for _, c := range claims {
		ids = append(ids, c.id)
	}
	if err != nil || len(ids) != 4 || slices.Contains(ids, "p0") || !slices.Contains(ids, "p32") || !slices.Contains(ids, "p33") {
		t.Fatal(ids, err)
	}
	var retried int
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.placements WHERE retry_after BETWEEN now()+interval '35 seconds' AND now()+interval '40 seconds'").Scan(&retried); err != nil || retried != 4 {
		t.Fatal(retried, err)
	}
	next, err := s.due(ctx, 4)
	if err != nil || len(next) != 4 {
		t.Fatal(next, err)
	}
	for _, c := range next {
		if slices.Contains(ids, c.id) {
			t.Fatal("retried too soon", c.id)
		}
	}
}

func TestQueueClaimsOnlyLocallyRoutablePlacements(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	older := configured(t)
	if _, err := older.Command(ctx, request(0)); err != nil {
		t.Fatal(err)
	}

	// A newer deployment registers another realm while the first replica
	// is still running with the original route table.
	routes := testRoutes()
	second := routes["node"]
	second.Realm, second.Endpoint = "other", "https://other.invalid:17670"
	routes["second"] = second
	// Two routes require two renewal slots beyond the base three.
	// The one-route pool on small CI runners defaults to only four.
	cfg := older.db.Config()
	cfg.MaxConns = 5
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	newer, err := New(ctx, db, routes)
	requireOK(t, err)
	if _, err := newer.Command(ctx, pool.Command{Op: "register", WorkerID: "second", Realm: "other", Region: "test", Resources: slot}); err != nil {
		t.Fatal(err)
	}
	reserve := request(1)
	reserve.TenantID = "tenant-b"
	if r, err := newer.Command(ctx, reserve); err != nil || r.Placement.WorkerID != "second" {
		t.Fatal("second worker unavailable", err)
	}
	if claims, err := older.due(ctx, 2); err != nil || len(claims) != 1 || claims[0].id != "p0" {
		t.Fatal("older replica claimed unconfigured reservation", claims, err)
	}
	if claims, err := newer.due(ctx, 1); err != nil || len(claims) != 1 || claims[0].id != "p1" {
		t.Fatal("reservation stranded on retry delay", claims, err)
	}

	if _, err := newer.Command(ctx, pool.Command{Op: "release", PlacementID: "p1", WorkerID: "second", Realm: "other", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	// Knowing a worker ID alone cannot authorize dispatch to a different realm.
	older.routes["second"] = older.routes["node"]
	if claims, err := older.due(ctx, 1); err != nil || len(claims) != 0 {
		t.Fatal("wrong realm claimed cleanup", claims, err)
	}
	if claims, err := newer.due(ctx, 1); err != nil || len(claims) != 1 || claims[0].id != "p1" {
		t.Fatal("cleanup stranded on retry delay", claims, err)
	}
}

func TestQueuePartialClaimScanRollsBack(t *testing.T) {
	t.Parallel()
	s := queued(t, 1, 1)
	ctx := t.Context()
	// The database can commit both UPDATEs before the client discovers
	// that the second timestamp cannot be scanned into a time.Time.
	if _, err := s.db.Exec(ctx, `
CREATE SEQUENCE openshell_test.scans;
CREATE FUNCTION openshell_test.break_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM nextval('openshell_test.scans');
 NEW.retry_after := 'infinity';
 RETURN NEW;
END $$;
CREATE TRIGGER break_claim BEFORE UPDATE ON openshell_test.placements
 FOR EACH ROW WHEN (NEW.id='p1') EXECUTE FUNCTION openshell_test.break_claim();`); err != nil {
		t.Fatal(err)
	}
	partial, err := s.due(ctx, 2)
	if err == nil {
		t.Fatal("accepted undecodable claim")
	}
	stop, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(stop) }()
	waitQueueState(t, s, "SELECT last_value>=2 FROM openshell_test.scans")
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done
	var count int
	requireOK(t, s.db.QueryRow(ctx, "SELECT last_value FROM openshell_test.scans").Scan(&count))
	if count != 2 {
		t.Fatal("unbounded retries", count)
	}
	s.mustExec(t, ctx, "DROP TRIGGER break_claim ON openshell_test.placements")
	if claims, err := s.due(ctx, 2); err != nil || len(claims) != 2 {
		t.Fatalf("failed batch stranded pending work: %v, %v", claims, err)
	}
	if len(partial) != 1 || partial[0].id != "p0" {
		t.Fatal("lost already-scanned claim", partial)
	}
}

func TestQueueReturnClaimWhileCommitPending(t *testing.T) {
	t.Parallel()
	s := queued(t, 1, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(context.Background())
	var claim queueClaim
	err = tx.QueryRow(ctx, `UPDATE openshell_test.placements SET retry_after=now()+interval '1 minute'
 WHERE id='p0' RETURNING id,retry_after,xmin`).Scan(&claim.id, &claim.retryAfter, &claim.version)
	requireOK(t, err)
	// Simulate the controller losing the commit acknowledgment. The
	// queue has the scanned token while the transaction is still open.
	done := make(chan struct{})
	go func() {
		s.returnClaim(ctx, claim)
		close(done)
	}()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	requireOK(t, tx.Commit(ctx))
	<-done
	if claims, err := s.due(ctx, 1); err != nil || len(claims) != 1 || claims[0].id != claim.id {
		t.Fatal("committed claim remained unavailable", claims, err)
	}
}

func TestQueueOldRetryPrecedesFreshReservation(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 3)
	ctx := t.Context()
	// Older writers serialized zero time rather than omitting fencedAt.
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{fencedAt}','"0001-01-01T00:00:00Z"'::jsonb) WHERE id='p0';
 UPDATE openshell_test.placements SET retry_after=now()-interval '1 hour' WHERE id='p2'`); err != nil {
		t.Fatal(err)
	}
	ids, err := s.due(ctx, 1)
	if err != nil || len(ids) != 1 || ids[0].id != "p2" {
		t.Fatal(ids, err)
	}
}

type observedQueue struct {
	running chan string
}

func (q observedQueue) Check(context.Context, worker.Target) error {
	return errors.New("offline")
}
func (q observedQueue) Ensure(ctx context.Context, t worker.Target) (string, error) {
	q.running <- t.PlacementID
	return "", errors.New("offline")
}
func (q observedQueue) Remove(ctx context.Context, t worker.Target) error {
	q.running <- t.PlacementID
	<-ctx.Done()
	return ctx.Err()
}

func TestQueueRefillAndShutdown(t *testing.T) {
	s := queued(t, 1, 6)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	q := observedQueue{make(chan string, 10)}
	s.routes["node"] = route{"realm", q}
	go func() {
		defer close(done)
		s.runQueue(ctx, 100*time.Millisecond)
	}()
	// One slow cleanup cannot prevent all six failed reservations being
	// attempted promptly, before the five-second expiry ticker fires.
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	want := map[string]bool{}
	for i := range 7 {
		want[fmt.Sprintf("p%d", i)] = true
	}
	for len(want) > 0 {
		select {
		case id := <-q.running:
			if !want[id] {
				t.Fatal("duplicate", id)
			}
			delete(want, id)
		case <-deadline.C:
			t.Fatal("backlog stalled", want)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not cancel slow provider after 100ms grace")
	}
	if len(s.provider) != 0 {
		t.Fatal("shutdown left provider operations running")
	}
}

type heldCleanup struct {
	unexpected *testing.T
	started    chan string
	resume     chan struct{}
}

func (b *heldCleanup) Ensure(context.Context, worker.Target) (string, error) {
	return "provider-id", nil
}
func (b *heldCleanup) Check(context.Context, worker.Target) error { return nil }
func (b *heldCleanup) Remove(ctx context.Context, t worker.Target) error {
	if b.started == nil {
		err := fmt.Errorf("unexpected removal of %s", t.PlacementID)
		if b.unexpected != nil {
			b.unexpected.Error(err)
		}
		return err
	}
	select {
	case b.started <- t.PlacementID:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-b.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRenewUnderCleanupPressureAndFinishStartedWork(t *testing.T) {
	t.Parallel()
	s := queued(t, 4, 0)
	b := &heldCleanup{started: make(chan string, 4), resume: make(chan struct{})}
	s.routes["node"] = route{"realm", b}
	renewal := confirmedLease(t, s)
	stop, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { s.Run(stop) })
	finish := sync.OnceFunc(func() { cancel(); close(b.resume); wg.Wait() })
	defer finish()
	var started []string
	for range 2 {
		select {
		case id := <-b.started:
			started = append(started, id)
		case <-time.After(3 * time.Second):
			t.Fatal("cleanup queue stalled", started)
		}
	}
	result, err := s.Command(t.Context(), renewal)
	if err != nil || !result.Placement.ExpiresAt.After(renewal.ExpiresAt) {
		t.Fatal("cleanup backlog prevented renewal", err)
	}
	finish()
	if len(b.started) != 0 {
		t.Fatal("queue dispatched unstarted work after cancellation")
	}
	for _, id := range started {
		r, err := s.Inspect(t.Context(), id)
		if err != nil || r.RemovedAt == nil {
			t.Fatal("dropped in-flight cleanup", id, err)
		}
	}
}

func waitQueueState(t *testing.T, s *Service, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		var ready bool
		requireOK(t, s.db.QueryRow(ctx, query, args...).Scan(&ready))
		if ready {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func holdProviderSlots(t *testing.T, s *Service) (*heldCleanup, func()) {
	t.Helper()
	ctx := t.Context()
	// Saturate provider admission with foreground cleanup requests.
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET retry_after=now()+interval '1 minute' WHERE id IN ('p0','p1')")
	b := &heldCleanup{started: make(chan string, 4), resume: make(chan struct{})}
	s.routes["node"] = route{"realm", b}
	var foreground sync.WaitGroup
	resume := sync.OnceFunc(func() { close(b.resume); foreground.Wait() })
	t.Cleanup(resume)
	for _, id := range []string{"p0", "p1"} {
		foreground.Go(func() {
			if err := s.Reconcile(ctx, id); err != nil {
				t.Error(err)
			}
		})
		select {
		case <-b.started:
		case <-time.After(3 * time.Second):
			t.Fatal("foreground cleanup stalled")
		}
	}
	return b, resume
}

func TestUnrelatedAdmissionDoesNotWaitForReleaseRetry(t *testing.T) {
	s := queued(t, 2, 0)
	ctx := t.Context()
	token, _, err := s.guardWrite(ctx, "p0")
	if err != nil || token == "" {
		t.Fatal(err)
	}
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT FROM openshell_test.provider_writes WHERE placement='p0' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	s.releases.Store(token, completedWrite{id: "p0"})
	deadline, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	other, _, err := s.guardWrite(deadline, "p1")
	if err != nil || other == "" {
		t.Fatal("unrelated admission blocked", err)
	}
	requireOK(t, s.releaseWrite("p1", other))
}

func TestCancelledGuardAdmissionDoesNotOutliveRequest(t *testing.T) {
	s := queued(t, 0, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var held []*pgxpool.Conn
	defer func() {
		for _, c := range held {
			c.Release()
		}
	}()
	for range s.db.Config().MaxConns {
		c, err := s.db.Acquire(ctx)
		requireOK(t, err)
		held = append(held, c)
	}
	entered, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, _, err := s.guardWriteUsing(ctx, "p0", func(ctx context.Context, token string, fn func(pgx.Tx) error) error {
			close(entered)
			return s.withGuardLock(ctx, token, fn)
		})
		done <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("guard waited after cancellation")
	}
}

func TestShutdownDrainsReleaseAfterProviderReturns(t *testing.T) {
	for _, foreground := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreground=%t", foreground), func(t *testing.T) {
			s := queued(t, 1, 0)
			ctx := t.Context()
			if _, err := s.db.Exec(ctx, `CREATE SEQUENCE openshell_test.release_attempt;
 CREATE FUNCTION openshell_test.fail_once() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN IF nextval('openshell_test.release_attempt')<=2 THEN RAISE EXCEPTION 'retry'; END IF; RETURN OLD;END $$;
 CREATE TRIGGER fail_once BEFORE DELETE ON openshell_test.provider_writes FOR EACH ROW EXECUTE FUNCTION openshell_test.fail_once()`); err != nil {
				t.Fatal(err)
			}
			b := &heldCleanup{started: make(chan string, 1), resume: make(chan struct{})}
			s.routes["node"] = route{"realm", b}
			stop, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan struct{})
			var call sync.WaitGroup
			if foreground {
				s.mustExec(t, ctx, "UPDATE openshell_test.placements SET retry_after='infinity'")
				call.Go(func() {
					if s.Reconcile(ctx, "p0") == nil {
						t.Error("lost release error")
					}
				})
			}
			go func() { defer close(done); s.Run(stop) }()
			select {
			case <-b.started:
			case <-time.After(3 * time.Second):
				t.Fatal("missing removal")
			}
			cancel()
			if foreground {
				select {
				case <-done:
					t.Error("queue stopped before foreground cleanup")
				case <-time.After(100 * time.Millisecond):
				}
			}
			close(b.resume)
			call.Wait()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown stalled")
			}
			var recovered bool
			if err := s.db.QueryRow(ctx, `SELECT last_value>=3 AND NOT EXISTS (SELECT FROM openshell_test.provider_writes) FROM openshell_test.release_attempt`).Scan(&recovered); err != nil || !recovered {
				t.Fatal("release not retried", err)
			}
		})
	}
}

func TestQueueLeavesWorkForIdleReplica(t *testing.T) {
	t.Parallel()
	s := queued(t, 2, 2)
	_, resume := holdProviderSlots(t, s)
	defer resume()
	ctx := t.Context()
	if claims, err := s.claimAvailable(ctx, 2, true); err != nil || len(claims) != 0 {
		t.Fatal("busy replica claimed work", claims, err)
	}
	other, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	claims, err := other.claimAvailable(ctx, 2, true)
	if err != nil || len(claims) != 2 || len(other.provider) != 2 {
		t.Fatal("idle replica did not reserve both slots", claims, err)
	}
	for range claims {
		<-other.provider
	}
	resume()
	if empty, err := s.claimAvailable(ctx, 2, true); err != nil || len(empty) != 0 || len(s.provider) != 0 {
		t.Fatal("unused slots retained", empty, err)
	}
}

func TestQueueShutdownReturnsOnlyUnstartedOwnedClaims(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 4)
	ctx := t.Context()
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET retry_after=now()+interval '1 minute' WHERE id IN ('p0','p1')")
	batch, err := s.claimAvailable(ctx, 2, true)
	if err != nil || len(batch) != 2 {
		t.Fatal(batch, err)
	}
	// A concurrent release supersedes p3's reservation and a different
	// dispatcher takes its cleanup before this queue stops.
	s.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: "p3", WorkerID: "node", Realm: "realm", Epoch: 1})
	if claims, err := s.due(ctx, 1); err != nil || len(claims) != 1 {
		t.Fatal("second dispatcher failed to claim cleanup", claims, err)
	}
	// Even equal deadlines are insufficient evidence of ownership.
	s.mustExec(t, ctx, `UPDATE openshell_test.placements SET retry_after=
 (SELECT retry_after FROM openshell_test.placements WHERE id='p2') WHERE id='p3'`)
	stop, cancel := context.WithCancel(ctx)
	cancel()
	for _, claim := range batch {
		_, started, err := s.runProvider(stop, ctx, claim.id, nil, &claim)
		<-s.provider
		if started || !errors.Is(err, context.Canceled) {
			t.Fatal("started after shutdown", err)
		}
		s.returnClaim(ctx, claim)
	}
	var returned, retained bool
	if err := s.db.QueryRow(ctx, `SELECT
  (SELECT retry_after<=now() FROM openshell_test.placements WHERE id='p2'),
  (SELECT retry_after>now() FROM openshell_test.placements WHERE id='p3')`).Scan(&returned, &retained); err != nil || !returned || !retained {
		t.Fatalf("returned own reservation %v, retained replacement cleanup %v: %v", returned, retained, err)
	}
}

func holdRealm(t *testing.T, s *Service) pgx.Tx {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	t.Cleanup(func() { tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('realm', $1))", realmLock); err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestQueueShutdownInterruptsRealmWait(t *testing.T) {
	t.Parallel()
	for _, grace := range []time.Duration{0, 4 * time.Second} {
		t.Run(grace.String(), func(t *testing.T) { checkRealmShutdown(t, grace) })
	}
}

func checkRealmShutdown(t *testing.T, grace time.Duration) {
	s := queued(t, 0, 1)
	ctx := t.Context()
	tx := holdRealm(t, s)
	q := observedQueue{make(chan string, 1)}
	s.routes["node"] = route{"realm", q}
	stop, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		s.runQueue(stop, grace)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	waitQueueState(t, s, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", tx.Conn().PgConn().PID())
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("realm wait consumed provider drain time")
	}
	if len(q.running) != 0 || len(s.provider) != 0 {
		t.Fatal("provider started or slot retained after shutdown")
	}
	// A disconnected client can leave PostgreSQL waiting on the realm,
	// still holding the placement lock another controller needs.
	waitQueueState(t, s, "SELECT pg_try_advisory_xact_lock(hashtextextended('p0', $1))", placementLock)
	if claims, err := s.due(ctx, 1); err != nil || len(claims) != 1 {
		t.Fatal("blocked reservation unavailable to next dispatcher", claims, err)
	}
}

func TestQueueSupersededReservationDoesNotRetryFailedCleanup(t *testing.T) {
	s := queued(t, 0, 1)
	ctx := t.Context()
	batch, err := s.claimAvailable(ctx, 1, true)
	if err != nil || len(batch) != 1 {
		t.Fatal(batch, err)
	}
	defer func() { <-s.provider }()
	s.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: "p0", WorkerID: "node", Realm: "realm", Epoch: 1})
	other, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	next, err := other.claimAvailable(ctx, 1, true)
	if err != nil || len(next) != 1 {
		t.Fatal(next, err)
	}
	defer func() { <-other.provider }()
	q := observedQueue{make(chan string, 2)}
	other.routes["node"] = route{"realm", q}
	s.routes["node"] = route{"realm", q}
	attempt, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, started, err := other.runProvider(attempt, attempt, "p0", nil, &next[0]); !started || err == nil {
		t.Fatal("expected replacement cleanup failure", err)
	}
	if _, started, err := s.runProvider(ctx, ctx, "p0", nil, &batch[0]); started || !errors.Is(err, pool.ErrStale) {
		t.Fatal("old claim retried cleanup", err)
	}
	s.returnClaim(ctx, batch[0])
	var retained bool
	if err := s.db.QueryRow(ctx, "SELECT removed_at IS NULL AND retry_after>now() FROM openshell_test.placements WHERE id='p0'").Scan(&retained); err != nil || !retained || len(q.running) != 1 {
		t.Fatal("replacement backoff lost", err)
	}
}

func TestDisconnectedRealmWaiterReleasesPlacement(t *testing.T) {
	s := queued(t, 0, 1)
	ctx := t.Context()
	holder := holdRealm(t, s)
	// Close the waiting client's socket without sending a cancel request.
	cfg := s.db.Config()
	cfg.MaxConns = 1
	isolated, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer isolated.Close()
	conn, err := isolated.Acquire(ctx)
	requireOK(t, err)
	socket := conn.Conn().PgConn().Conn()
	pid := conn.Conn().PgConn().PID()
	conn.Release()
	other := Service{db: isolated, provider: make(chan struct{}, 2), routes: s.routes}
	done := make(chan error, 1)
	go func() { done <- other.Reconcile(ctx, "p0") }()
	waitQueueState(t, s, "SELECT $1=ANY(pg_blocking_pids($2))", int32(holder.Conn().PgConn().PID()), int32(pid))
	requireOK(t, socket.Close())
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("disconnected client succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client still waiting")
	}
	s.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: "p0", WorkerID: "node", Realm: "realm", Epoch: 1})
	waitQueueState(t, s, "SELECT pg_try_advisory_xact_lock(hashtextextended('p0', $1))", placementLock)
}

func TestProviderGuardSurvivesDatabaseSessionLoss(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	replica, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	created, resume := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(resume) })
	defer finish()
	s.routes["node"] = route{"realm", delayedConfirmation{backend: &heldCleanup{}, onCreated: func(ctx context.Context) error {
		close(created)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}}
	done := make(chan error, 1)
	go func() { done <- s.Reconcile(ctx, "p0") }()
	select {
	case <-created:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Only terminate our own disposable test session holding the exact
	// placement advisory lock in this database.
	var killed bool
	if err := s.db.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
 WHERE locktype='advisory' AND granted AND objsubid=1 AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND classid=(hashtextextended('p0',$1)>>32)::oid AND objid=(hashtextextended('p0',$1)&4294967295)::oid`, placementLock).Scan(&killed); err != nil || !killed {
		t.Fatal("session not terminated", err)
	}
	waitQueueState(t, s, "SELECT pg_try_advisory_xact_lock(hashtextextended('p0',$1))", placementLock)
	if _, err := replica.Command(ctx, pool.Command{Op: "release", PlacementID: "p0", Epoch: 1, Realm: "realm", WorkerID: "node"}); err != nil {
		t.Fatal(err)
	}
	q := observedQueue{make(chan string, 2)}
	replica.routes["node"] = route{"realm", q}
	for _, id := range []string{"p1", "p0"} {
		if err := replica.Reconcile(ctx, id); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("write overlapped live create", id, err)
		}
	}
	if len(q.running) != 0 {
		t.Fatal("replica reached provider")
	}
	finish()
	if err := <-done; err == nil {
		t.Fatal("lost session confirmed create")
	}
	if err := replica.Reconcile(ctx, "p1"); err == nil || len(q.running) != 1 {
		t.Fatal("guard retained after return", err)
	}
}

func TestQueueRechecksClaimAfterRealmLock(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	ctx := t.Context()
	tx := holdRealm(t, s)
	q := observedQueue{make(chan string, 2)}
	s.routes["node"] = route{"realm", q}
	stop, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { s.Run(stop) })
	defer func() { cancel(); wg.Wait() }()
	waitQueueState(t, s, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", tx.Conn().PgConn().PID())
	// A replacement owns the same reservation and retry deadline but
	// a different row version while the first dispatcher waits.
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET retry_after=retry_after WHERE id='p0'")
	s.mustCommand(t, ctx, request(1))
	requireOK(t, tx.Commit(ctx))
	select {
	case id := <-q.running:
		if id != "p1" {
			t.Fatal("started superseded reservation after realm wait", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not refill")
	}
}

func TestQueueRetriesCleanupAfterCreateLockConflict(t *testing.T) {
	t.Parallel()
	first := queued(t, 0, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	second, err := New(ctx, first.db, testRoutes())
	requireOK(t, err)
	created := make(chan struct{})
	resume := make(chan struct{})
	finish := sync.OnceFunc(func() { close(resume) })
	first.routes["node"] = route{"realm", delayedConfirmation{backend: &heldCleanup{unexpected: t}, onCreated: func(ctx context.Context) error {
		close(created)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}}
	removal := &heldCleanup{started: make(chan string, 1), resume: resume}
	second.routes["node"] = route{"realm", removal}
	stop, halt := context.WithCancel(ctx)
	var dispatch sync.WaitGroup
	dispatch.Go(func() { first.Run(stop) })
	defer func() { finish(); halt(); dispatch.Wait() }()
	select {
	case <-created:
	case <-ctx.Done():
		t.Fatal("creation never started")
	}
	if _, err := first.Command(ctx, pool.Command{Op: "release", PlacementID: "p0", WorkerID: "node", Realm: "realm", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	dispatch.Go(func() { second.Run(stop) })
	// The second dispatcher loses the advisory lock before it can
	// start removal. Back off briefly without consuming a full retry.
	waitQueueState(t, first, "SELECT retry_after BETWEEN now() AND now()+interval '2 seconds' FROM openshell_test.placements WHERE id='p0'")
	if len(removal.started) != 0 {
		t.Fatal("second dispatcher removed a workspace while creation held the lock")
	}
	finish()
	halt()
	dispatch.Wait()
	var retry time.Time
	requireOK(t, first.db.QueryRow(ctx, "SELECT retry_after FROM openshell_test.placements WHERE id='p0'").Scan(&retry))
	awaitDBTime(t, ctx, first, retry)
	if claims, err := second.due(ctx, 1); err != nil || len(claims) != 1 || claims[0].id != "p0" {
		t.Fatal("cleanup still delayed", claims, err)
	}
	requireOK(t, second.Reconcile(ctx, "p0"))
	status, err := second.Inspect(ctx, "p0")
	if err != nil || status.RemovedAt == nil {
		t.Fatal("cleanup never completed", status, err)
	}
}

func TestReleaseRetrySurvivesSweepTimeout(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	ctx := t.Context()
	token, _, err := s.guardWrite(ctx, "p0")
	if err != nil || token == "" {
		t.Fatal(err)
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET retry_after=now()+interval '1 hour'")
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT FROM openshell_test.control WHERE singleton FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	s.releases.Store(token, completedWrite{id: "p0"})
	stop, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(stop) }()
	defer func() { cancel(); <-done }()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	deadline := time.Now().Add(queueTimeout + 2*time.Second)
	for {
		if _, loaded := s.releases.Load(token); !loaded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completed guard stranded by stalled sweep")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var exists bool
	if err := s.db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM openshell_test.provider_writes WHERE placement='p0')").Scan(&exists); err != nil || exists {
		t.Fatal(exists, err)
	}
}

func TestReturnBatchSkipsBlockedClaim(t *testing.T) {
	s := queued(t, 0, 2)
	ctx := t.Context()
	batch, err := s.due(ctx, 2)
	requireOK(t, err)
	if len(batch) != 2 {
		t.Fatal(batch)
	}
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "SELECT FROM openshell_test.placements WHERE id=$1 FOR UPDATE", batch[0].id)
	requireOK(t, err)
	done := make(chan struct{}, 2)
	s.returnBatch(ctx, batch, &wg, done)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("second claim blocked")
	}
	next, err := s.due(ctx, 1)
	requireOK(t, err)
	if len(next) != 1 || next[0].id != batch[1].id {
		t.Fatal(next)
	}
}
