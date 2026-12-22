package openshellservice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

func queued(t *testing.T, fenced, reserved int) *Service {
	t.Helper()
	s := fixture(t)
	ctx := t.Context()
	capacity := pool.Resources{MilliCPU: 50000, MemoryMiB: 102400, Tasks: 51200, DiskMiB: 51200, Inodes: 500000, Slots: 98}
	for _, c := range []pool.Command{{Op: "configure", Resources: capacity}, {Op: "register", WorkerID: "node", Realm: "realm", Region: "test", Resources: capacity}} {
		if _, err := s.Command(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	for i := range fenced + reserved {
		c := request(i)
		if _, err := s.Command(ctx, c); err != nil {
			t.Fatal(err)
		}
		if i < fenced {
			if _, err := s.Command(ctx, pool.Command{Op: "release", Epoch: c.Epoch, PlacementID: c.PlacementID, Realm: "realm", WorkerID: "node"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func TestQueueFairClaimsAndRetry(t *testing.T) {
	s := queued(t, 32, 2)
	ctx := t.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT id FROM openshell_test.placements WHERE id='p0' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	ids, err := s.due(ctx, 4)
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
	for _, id := range next {
		if slices.Contains(ids, id) {
			t.Fatal("retried too soon", id)
		}
	}
}

func TestQueueOldRetryPrecedesFreshReservation(t *testing.T) {
	s := queued(t, 0, 3)
	ctx := t.Context()
	if _, err := s.db.Exec(ctx, "UPDATE openshell_test.placements SET retry_after=now()-interval '1 hour' WHERE id='p2'"); err != nil {
		t.Fatal(err)
	}
	ids, err := s.due(ctx, 1)
	if err != nil || len(ids) != 1 || ids[0] != "p2" {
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
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	q := observedQueue{make(chan string, 10)}
	s.routes["node"] = route{"realm", q}
	wg.Go(func() { s.runQueue(ctx, 100*time.Millisecond) })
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
	wg.Wait()
	if len(s.provider) != 0 {
		t.Fatal("shutdown left provider operations running")
	}
}

type heldCleanup struct {
	started chan string
	resume  chan struct{}
}

func (b *heldCleanup) Ensure(context.Context, worker.Target) (string, error) {
	return "provider-id", nil
}
func (b *heldCleanup) Check(context.Context, worker.Target) error { return nil }
func (b *heldCleanup) Remove(ctx context.Context, t worker.Target) error {
	b.started <- t.PlacementID
	select {
	case <-b.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRenewUnderCleanupPressureAndFinishStartedWork(t *testing.T) {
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
