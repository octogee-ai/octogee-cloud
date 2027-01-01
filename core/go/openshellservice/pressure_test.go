package openshellservice

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

// The oldest realm is unavailable. Its outstanding creates and removals
// must not disappear, release capacity, or consume every later claim.
func TestMultiWorkerOutageAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := fixture(t)
	cfg := base.db.Config()
	cfg.MaxConns = 7
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	routes := testRoutes()
	for _, id := range []string{"second", "third"} {
		r := routes["node"]
		r.Realm = id
		r.Endpoint = "https://" + id + ".invalid:17670"
		routes[id] = r
	}
	s, err := New(ctx, db, routes)
	requireOK(t, err)
	cap := pool.Resources{MilliCPU: 12000, MemoryMiB: 24576, Tasks: 12288, DiskMiB: 12288, Inodes: 120000, Slots: 24}
	s.mustCommand(t, ctx, pool.Command{Op: "configure", Resources: slot})
	for id, route := range routes {
		s.mustCommand(t, ctx, pool.Command{Op: "register", WorkerID: id, Realm: route.Realm, Region: "test", Resources: cap})
	}
	var offline pool.Placement
	var reserve pool.Command
	for i := range 72 {
		c := request(i)
		c.TenantID = fmt.Sprintf("tenant-%d", i)
		r, err := s.Command(ctx, c)
		requireOK(t, err)
		p := *r.Placement
		if i == 0 {
			offline = p
			reserve = c
		}
		if i%2 == 0 {
			s.mustCommand(t, ctx, pool.Command{Op: "release", WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, PlacementID: p.PlacementID})
		}
	}
	if err := s.Reconcile(ctx, offline.PlacementID); err == nil {
		t.Fatal("offline cleanup succeeded")
	}
	excess := request(73)
	if _, err := s.Command(ctx, excess); !errors.Is(err, pool.ErrCapacity) {
		t.Fatalf("outage freed capacity: %v", err)
	}
	// Alternate provision and cleanup across many batches. Outstanding claims
	// stay on backoff across a controller replacement.
	seen := make(map[string]bool)
	workers := make(map[string]int)
	for batch := range 36 {
		if batch == 6 {
			s, err = New(ctx, db, routes)
			requireOK(t, err)
		}
		claims, err := s.due(ctx, 2)
		requireOK(t, err)
		if len(claims) != 2 {
			t.Fatalf("batch %d got %d", batch, len(claims))
		}
		phases := map[string]bool{}
		for _, claim := range claims {
			if seen[claim.id] {
				t.Fatal("duplicate claim", claim.id)
			}
			seen[claim.id] = true
			st, err := s.Inspect(ctx, claim.id)
			requireOK(t, err)
			workers[st.Placement.WorkerID]++
			phases[st.Placement.Phase] = true
		}
		if !phases["fenced"] || !phases["reserved"] {
			t.Fatal("queue starvation", phases)
		}
	}
	for id := range routes {
		if workers[id] != 24 {
			t.Fatal("worker starvation", id, workers)
		}
	}
	s.mustCommand(t, ctx, pool.Command{Op: "drain", WorkerID: offline.WorkerID, Realm: offline.Realm})
	reserve.Epoch++
	reserve.PlacementID = "move"
	if _, err := s.Command(ctx, reserve); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("moved before verified cleanup", err)
	}
	if _, err := s.Command(ctx, pool.Command{Op: "retire", WorkerID: offline.WorkerID, Realm: offline.Realm}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("retired occupied realm", err)
	}
}
