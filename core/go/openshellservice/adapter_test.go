package openshellservice

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

// Use the production subprocess client with a disposable single-workspace
// provider. This measures PostgreSQL, client and process costs on this host,
// excluding real OpenShell and network latency.
func processService(t testing.TB) *Service {
	t.Helper()
	s := configured(t)
	path, err := filepath.Abs("../openshellworker/testdata/fixture.sh")
	if err != nil {
		t.Fatal(err)
	}
	client, err := worker.New(worker.Config{Realm: "realm", Binary: path, Gateway: "openshell", Endpoint: "https://worker.invalid:17670",
		ClientTLSDir: t.TempDir(), AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"})
	if err != nil {
		t.Fatal(err)
	}
	s.routes["node"] = route{"realm", client}
	return s
}

func roundTrip(t testing.TB, s *Service, i int, check bool) {
	t.Helper()
	ctx := t.Context()
	c := request(i)
	r, err := s.Command(ctx, c)
	if err != nil || r.Placement == nil || r.Placement.Phase != "reserved" {
		t.Fatal("reserve", r, err)
	}
	if err := s.Reconcile(ctx, c.PlacementID); err != nil {
		t.Fatal("provision", err)
	}
	r, err = s.Command(ctx, c)
	if err != nil || r.Placement == nil || r.Placement.Phase != "active" || r.Placement.WorkspaceID != "opaque-id" {
		t.Fatal("confirmation", r, err)
	}
	p := r.Placement
	release := pool.Command{Op: "release", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch}
	r, err = s.Command(ctx, release)
	if err != nil || r.Placement == nil || r.Placement.Phase != "fenced" {
		t.Fatal("release", r, err)
	}
	proof := pool.Receipt{ID: "receipt-" + p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID,
		WorkspaceName: p.WorkspaceName, WorkspaceID: p.WorkspaceID, Epoch: p.Epoch, AdminScope: true, Complete: true, Absent: true, Quiesced: true}
	before := time.Now().UTC()
	if err := s.Reconcile(ctx, c.PlacementID); err != nil {
		t.Fatal("cleanup", err)
	}
	if check {
		if _, err := s.Command(ctx, request(i+1)); !errors.Is(err, pool.ErrCapacity) {
			t.Fatal("reused unverified capacity", err)
		}
		proof.VerifiedAt = before
		if _, err := s.Verify(ctx, proof); err == nil {
			t.Fatal("accepted evidence predating cleanup")
		}
	}
	proof.VerifiedAt = time.Now().UTC()
	r, err = s.Verify(ctx, proof)
	if err != nil || r.Placement == nil || r.Placement.Phase != "verified" {
		t.Fatal("verification", r, err)
	}
	if check {
		if _, err := s.Verify(ctx, proof); err != nil {
			t.Fatal("receipt replay", err)
		}
		if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
			t.Fatal("reused retired placement", err)
		}
	}
}

func TestCLIReconciliation(t *testing.T) {
	s := processService(t)
	roundTrip(t, s, 1, true)
	if _, err := s.Command(t.Context(), request(2)); err != nil {
		t.Fatal("did not release verified capacity", err)
	}
}

func BenchmarkCLIReconciliation(b *testing.B) {
	s := processService(b)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		i++
		roundTrip(b, s, i, false)
	}
}

// Fence the durable placement while the successful create response is still
// in flight. No sleep or timing assumptions about provider latency.
type delayedConfirmation struct {
	backend
	onCreated func(context.Context) error
}

func (c delayedConfirmation) Ensure(ctx context.Context, t worker.Target) (string, error) {
	id, err := c.backend.Ensure(ctx, t)
	if err != nil {
		return "", err
	}
	return id, c.onCreated(ctx)
}

func TestLateCLIConfirmation(t *testing.T) {
	s := processService(t)
	c := request(3)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r, err := s.Command(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	p := r.Placement
	var fenced bool
	s.routes["node"] = route{"realm", delayedConfirmation{
		backend: s.routes["node"].client,
		onCreated: func(ctx context.Context) error {
			if err := s.Reconcile(ctx, p.PlacementID); !errors.Is(err, pool.ErrConflict) {
				return errors.New("concurrent writer admitted")
			}
			r, err := s.Command(ctx, pool.Command{Op: "release", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch})
			fenced = err == nil && r.Placement.Phase == "fenced" && r.Placement.WorkspaceID == ""
			return err
		},
	}}
	if err := s.Reconcile(ctx, c.PlacementID); !errors.Is(err, pool.ErrStale) || !fenced {
		t.Fatal("late confirmation accepted or release blocked", err)
	}
	if err := s.Reconcile(ctx, c.PlacementID); err != nil {
		t.Fatal("orphan cleanup", err)
	}
	if _, err := s.Command(ctx, request(4)); !errors.Is(err, pool.ErrCapacity) {
		t.Fatal("consumed quarantined slot", err)
	}
}

// A provider can finish creating a workspace after an initial inventory
// already showed absence. A new scan must invalidate the previous evidence.
func TestLateProviderMaterialization(t *testing.T) {
	s := processService(t)
	ctx := t.Context()
	c := request(14)
	r, err := s.Command(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	p := r.Placement
	if _, err = s.Command(ctx, pool.Command{Op: "release", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch}); err != nil {
		t.Fatal(err)
	}
	if err = s.Reconcile(ctx, p.PlacementID); err != nil {
		t.Fatal(err)
	}
	first, err := s.Inspect(ctx, p.PlacementID)
	if err != nil || first.RemovedAt == nil {
		t.Fatal(err)
	}
	proof := pool.Receipt{ID: "proof", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, WorkspaceName: p.WorkspaceName, Epoch: p.Epoch, AdminScope: true, Complete: true, Absent: true, Quiesced: true, VerifiedAt: *first.RemovedAt}
	target := worker.Target{Realm: p.Realm, Workspace: p.WorkspaceName, Subject: p.GatewayID, PlacementID: p.PlacementID, Generation: p.Epoch}
	if _, err = s.routes["node"].client.Ensure(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err = s.Recheck(ctx, p.PlacementID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("accepted stale observation", err)
	}
	st, err := s.Inspect(ctx, p.PlacementID)
	if err != nil || st.RemovedAt == nil || !st.RemovedAt.After(*first.RemovedAt) {
		t.Fatal(st, err)
	}
	proof.VerifiedAt = *st.RemovedAt
	if _, err = s.Verify(ctx, proof); err != nil {
		t.Fatal(err)
	}
	if err = s.Recheck(ctx, p.PlacementID); !errors.Is(err, pool.ErrStale) {
		t.Fatal("rechecked retired generation", err)
	}
}
