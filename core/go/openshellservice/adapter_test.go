package openshellservice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	return processServiceAt(t, t.TempDir())
}

func processServiceAt(t testing.TB, dir string) *Service {
	t.Helper()
	// Keep the shared lease helpers available to tests using fake backends.
	if runtime.GOOS != "darwin" && !(runtime.GOOS == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")) {
		t.Skipf("no isolated OpenShell CLI launcher on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	s := configured(t)
	attachFixture(t, s, dir)
	return s
}

func attachFixture(t testing.TB, s *Service, dir string) {
	t.Helper()
	path, err := filepath.Abs("../openshellworker/testdata/fixture.sh")
	requireOK(t, err)
	client, err := worker.New(worker.Config{Realm: "realm", Binary: path, Gateway: "openshell", Endpoint: "https://worker.invalid:17670",
		ClientTLSDir: dir, AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"})
	requireOK(t, err)
	s.routes["node"] = route{"realm", client}
}

func TestRestartAfterConfirmation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := processServiceAt(t, dir)
	ctx := t.Context()
	// Check at commit, before any independent release can run.
	s.mustExec(t, ctx, `CREATE FUNCTION openshell_test.assert_released() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN IF EXISTS(SELECT FROM openshell_test.provider_writes WHERE placement=NEW.id)
 OR NOT EXISTS(SELECT FROM openshell_test.provider_identity WHERE placement=NEW.id AND workspace_id=NEW.body->>'workspaceId')
 THEN RAISE EXCEPTION 'guard retained'; END IF; RETURN NULL; END $$;
 CREATE CONSTRAINT TRIGGER released AFTER UPDATE ON openshell_test.placements DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW WHEN (NEW.body->>'phase'='active' OR NEW.removed_at IS NOT NULL) EXECUTE FUNCTION openshell_test.assert_released()`)
	s.mustCommand(t, ctx, request(0))
	requireOK(t, s.Reconcile(ctx, "p0"))
	restarted, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	attachFixture(t, restarted, dir)
	st, err := restarted.Inspect(ctx, "p0")
	if err != nil || st.Placement.Phase != "active" {
		t.Fatal(st, err)
	}
	restarted.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: "p0", WorkerID: "node", Realm: "realm", Epoch: 1})
	requireOK(t, restarted.Reconcile(ctx, "p0"))
	requireOK(t, restarted.Recheck(ctx, "p0", 0))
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
	if err := s.Reconcile(ctx, c.PlacementID); err != nil {
		t.Fatal("cleanup", err)
	}
	status, err := s.Inspect(ctx, c.PlacementID)
	if err != nil || status.RemovedAt == nil {
		t.Fatal("missing cleanup observation", err)
	}
	if check {
		if _, err := s.Command(ctx, request(i+1)); !errors.Is(err, pool.ErrCapacity) {
			t.Fatal("reused unverified capacity", err)
		}
		proof.VerifiedAt = status.RemovedAt.Add(-time.Microsecond)
		if _, err := s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("expected rejection of evidence predating cleanup", err)
		}
	}
	proof.VerifiedAt = *status.RemovedAt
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
	t.Parallel()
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

func TestReplacementAfterCreateIsNeverAdoptedOrRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := processServiceAt(t, dir)
	ctx := t.Context()
	c := request(29)
	s.mustCommand(t, ctx, c)
	requireOK(t, os.WriteFile(filepath.Join(dir, "replace-on-create"), nil, 0600))
	for range 2 {
		if err := s.Reconcile(ctx, c.PlacementID); err == nil {
			t.Fatal("adopted replacement")
		}
	}
	s.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: c.PlacementID, Epoch: 1, Realm: "realm", WorkerID: "node"})
	if err := s.Reconcile(ctx, c.PlacementID); err == nil {
		t.Fatal("removed replacement")
	}
	if _, err := os.Stat(filepath.Join(dir, "fixture-member")); !os.IsNotExist(err) {
		t.Fatal("replacement received a grant", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "fixture-workspace")); err != nil || !strings.Contains(string(data), "replacement-id") {
		t.Fatal("replacement missing", err)
	}
}

func TestLateCLIConfirmation(t *testing.T) {
	s := processService(t)
	c := request(3)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r, err := s.Command(ctx, c)
	requireOK(t, err)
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
	t.Parallel()
	dir := t.TempDir()
	s := processServiceAt(t, dir)
	ctx := t.Context()
	c := request(14)
	r, err := s.Command(ctx, c)
	requireOK(t, err)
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
	if err = s.Recheck(ctx, p.PlacementID, first.Placement.RemovalGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("accepted stale observation", err)
	}
	for _, name := range []string{"fixture-workspace", "fixture-member"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || len(data) > 0 {
			t.Fatal("provider evidence survived recheck", name, err)
		}
	}
	st, err := s.Inspect(ctx, p.PlacementID)
	if err != nil || st.RemovedAt == nil || !st.RemovedAt.After(*first.RemovedAt) {
		t.Fatal(st, err)
	}
	if err = s.Recheck(ctx, p.PlacementID, first.Placement.RemovalGeneration); !errors.Is(err, pool.ErrStale) {
		t.Fatal("retried an already completed recheck", err)
	}
	proof.VerifiedAt = *st.RemovedAt
	proof.RemovalGeneration = first.Placement.RemovalGeneration
	if _, err = s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("accepted stale removal generation at current timestamp", err)
	}
	proof.RemovalGeneration = st.Placement.RemovalGeneration
	if _, err = s.Verify(ctx, proof); err != nil {
		t.Fatal(err)
	}
	if err = s.Recheck(ctx, p.PlacementID, st.Placement.RemovalGeneration); !errors.Is(err, pool.ErrStale) {
		t.Fatal("rechecked retired generation", err)
	}
}

func confirmedLease(t *testing.T, s *Service) pool.Command {
	t.Helper()
	c := request(15)
	s.mustCommand(t, t.Context(), c)
	requireOK(t, s.Reconcile(t.Context(), c.PlacementID))
	status, err := s.Inspect(t.Context(), c.PlacementID)
	if err != nil || status.Placement.Phase != "active" {
		t.Fatal(status, err)
	}
	p := status.Placement
	return pool.Command{Op: "renew", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, ExpiresAt: p.ExpiresAt}
}

func TestRenewRequiresLiveGrantOnEveryRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := processServiceAt(t, dir)
	ctx := t.Context()
	c := confirmedLease(t, s)
	renewed, err := s.Command(ctx, c)
	if err != nil || !renewed.Placement.ExpiresAt.After(c.ExpiresAt) {
		t.Fatal(renewed, err)
	}
	if _, err = s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("replayed renewal", err)
	}
	c.ExpiresAt = renewed.Placement.ExpiresAt
	// Remove the grant at the subprocess fixture while the database is healthy.
	member := filepath.Join(dir, "fixture-member")
	if err = os.WriteFile(member, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Command(ctx, c); err == nil {
		t.Fatal("renewed despite withdrawn membership")
	}
	status, err := s.Inspect(ctx, c.PlacementID)
	if err != nil || !status.Placement.ExpiresAt.Equal(c.ExpiresAt) {
		t.Fatal("failed renewal changed the lease", status, err)
	}
	if data, err := os.ReadFile(member); err != nil || len(data) != 0 {
		t.Fatal("renewal restored a revoked grant", err)
	}
}

// Simulate a slow read returning after a concurrent release. No provider
// writes should run between the two attempts on the same placement.
type delayedCheck struct {
	backend
	after func(context.Context) error
}

func (b delayedCheck) Check(ctx context.Context, t worker.Target) error {
	if err := b.backend.Check(ctx, t); err != nil {
		return err
	}
	return b.after(ctx)
}

func TestReleaseWinsOverInFlightRenewal(t *testing.T) {
	s := processService(t)
	c := confirmedLease(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var released bool
	s.routes["node"] = route{"realm", delayedCheck{backend: s.routes["node"].client, after: func(ctx context.Context) error {
		release := c
		release.Op = "release"
		r, err := s.Command(ctx, release)
		released = err == nil && r.Placement.Phase == "fenced"
		return err
	}}}
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) || !released {
		t.Fatalf("release blocked or late renewal accepted: %v", err)
	}
	st, err := s.Inspect(ctx, c.PlacementID)
	if err != nil || st.Placement.Phase != "fenced" || !st.Placement.ExpiresAt.Equal(c.ExpiresAt) {
		t.Fatal(st, err)
	}
	if err := s.Reconcile(ctx, c.PlacementID); err != nil {
		t.Fatal("cleanup blocked after renewal", err)
	}
}

func TestExpiredPlacementCannotBeRenewedOrConfirmedLive(t *testing.T) {
	t.Parallel()
	s := processService(t)
	ctx := t.Context()
	c := confirmedLease(t, s)
	requireOK(t, s.db.QueryRow(ctx, `UPDATE openshell_test.placements
 SET body=jsonb_set(body,'{expiresAt}',to_jsonb(clock_timestamp()-interval '1 second'))
 WHERE id=$1 RETURNING (body->>'expiresAt')::timestamptz`, c.PlacementID).Scan(&c.ExpiresAt))
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("expired lease renewed", err)
	}
	if err := s.Reconcile(ctx, c.PlacementID); !errors.Is(err, pool.ErrStale) {
		t.Fatal("expired lease considered live", err)
	}
	if _, err := s.Command(ctx, request(16)); !errors.Is(err, pool.ErrCapacity) {
		t.Fatal("expired slot reused without cleanup", err)
	}
}

// Observe cancellation at the provider boundary, before the controller
// tries to commit a stale creation.
type blockedCreate struct {
	backend
	deadline time.Time
}

func (b *blockedCreate) Ensure(ctx context.Context, _ worker.Target) (string, error) {
	b.deadline, _ = ctx.Deadline()
	<-ctx.Done()
	return "", ctx.Err()
}

func TestBlockedCreateStopsAtReservationExpiry(t *testing.T) {
	s := configured(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c := request(32)
	s.mustCommand(t, ctx, c)
	provider := &blockedCreate{backend: s.routes["node"].client}
	s.routes["node"] = route{"realm", provider}
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements
 SET body=jsonb_set(body,'{expiresAt}',to_jsonb(clock_timestamp()+interval '500 milliseconds'))
 WHERE id=$1`, c.PlacementID); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	var remaining int64
	if err := s.db.QueryRow(ctx, `SELECT (extract(epoch FROM
 ((body->>'expiresAt')::timestamptz-clock_timestamp()))*1000000)::bigint
 FROM openshell_test.placements WHERE id=$1`, c.PlacementID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	budget := time.Duration(remaining) * time.Microsecond
	earliest := before.Add(budget - 100*time.Millisecond)
	latest := time.Now().Add(budget + time.Microsecond)
	if err := s.Reconcile(ctx, c.PlacementID); !errors.Is(err, context.DeadlineExceeded) || provider.deadline.Before(earliest) || provider.deadline.After(latest) {
		t.Fatalf("provider outlived remaining lease: deadline %v, latest %v, error %v", provider.deadline, latest, err)
	}
	state, err := s.Inspect(t.Context(), c.PlacementID)
	if err != nil || state.Placement.Phase != "reserved" || state.Placement.WorkspaceID != "" {
		t.Fatal(state, err)
	}
	if _, err := s.Command(t.Context(), request(33)); !errors.Is(err, pool.ErrCapacity) {
		t.Fatal("released uncertain capacity", err)
	}
}
