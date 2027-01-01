package openshellservice

import (
	"context"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func runtimeController(t *testing.T) *Service {
	t.Helper()
	s, err := NewWithAllocationMeter(t.Context(), configured(t).db, testRoutes(), true)
	requireOK(t, err)
	attachFixture(t, s, t.TempDir())
	return s
}

func TestPlacementAuthorityRetainsExactAttribution(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := runtimeController(t)
	a, err := s.PlacementAuthority("node", "realm")
	requireOK(t, err)
	c := request(1)
	s.mustCommand(t, ctx, c)
	if _, err := a.Admit(ctx, c.PlacementID, c.Epoch); !errors.Is(err, pool.ErrStale) {
		t.Fatal("unconfirmed reservation", err)
	}
	if _, err := a.Placement(ctx, c.PlacementID, c.Epoch, 1); !errors.Is(err, pool.ErrStale) {
		t.Fatal("reservation supplied ownership", err)
	}
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	first, err := a.Admit(ctx, c.PlacementID, c.Epoch)
	requireOK(t, err)
	if first.WorkspaceID != "opaque-id" || first.TenantID != c.TenantID || first.BuilderID != c.BuilderID || first.Phase != "active" || first.Resources != slot {
		t.Fatal(first)
	}
	if _, err := a.Placement(ctx, c.PlacementID, c.Epoch, 0); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("zero sequence", err)
	}
	if _, err := a.Admit(ctx, c.PlacementID, c.Epoch+1); !errors.Is(err, pool.ErrStale) {
		t.Fatal("admitted stale epoch", err)
	}
	if _, err := a.Placement(ctx, c.PlacementID, c.Epoch+1, 1); !errors.Is(err, pool.ErrStale) {
		t.Fatal("wrong epoch", err)
	}
	renew := pool.Command{Op: "renew", WorkerID: first.WorkerID, Realm: first.Realm, PlacementID: c.PlacementID, Epoch: c.Epoch, ExpiresAt: first.ExpiresAt}
	refreshed, err := s.Command(ctx, renew)
	requireOK(t, err)
	bound, err := a.Admit(ctx, c.PlacementID, c.Epoch)
	if err != nil || !bound.ExpiresAt.Equal(refreshed.Placement.ExpiresAt) || !bound.ExpiresAt.After(first.ExpiresAt) {
		t.Fatal(bound, err)
	}
	renew.Op = "release"
	s.mustCommand(t, ctx, renew)
	if _, err := a.Admit(ctx, c.PlacementID, c.Epoch); !errors.Is(err, pool.ErrStale) {
		t.Fatal("admitted fenced lease", err)
	}
	stop, err := a.Placement(ctx, c.PlacementID, c.Epoch, 2)
	if err != nil || stop.Phase != "fenced" || stop.FencedAt.IsZero() || stop.BuilderID != first.BuilderID {
		t.Fatal(stop, err)
	}
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	status, err := s.Inspect(ctx, c.PlacementID)
	requireOK(t, err)
	if status.RemovedAt == nil {
		t.Fatal("missing removal")
	}
	_, err = s.Verify(ctx, pool.Receipt{
		ID: "proof", PlacementID: first.PlacementID, WorkspaceID: first.WorkspaceID, WorkspaceName: first.WorkspaceName,
		Epoch: first.Epoch, Realm: first.Realm, WorkerID: first.WorkerID, VerifiedAt: *status.RemovedAt,
		AdminScope: true, Complete: true, Quiesced: true, Absent: true,
	})
	requireOK(t, err)

	// Reuse the same provider name for a different Builder on a new epoch.
	next := request(2)
	next.AgentID = c.AgentID
	next.TenantID = "new-owner"
	next.BuilderID = "new-builder"
	next.Epoch++
	s.mustCommand(t, ctx, next)
	requireOK(t, s.Reconcile(ctx, next.PlacementID))
	// Leave 2,048 unrelated historical placements present during both reads.
	s.mustExec(t, ctx, `INSERT INTO openshell_test.placements(id,body)
 SELECT 'archived-'||n, body||jsonb_build_object('placementId','archived-'||n,'workspaceName','archive-'||n,'epoch',n)
 FROM openshell_test.placements CROSS JOIN generate_series(1,2048) n WHERE id=$1`, c.PlacementID)
	second, err := a.Admit(ctx, next.PlacementID, next.Epoch)
	if err != nil || second.WorkspaceName != first.WorkspaceName || second.BuilderID != next.BuilderID {
		t.Fatal(second, err)
	}
	if _, err := a.Admit(ctx, c.PlacementID, c.Epoch); !errors.Is(err, pool.ErrStale) {
		t.Fatal("verified placement reused", err)
	}
	old, err := a.Placement(ctx, c.PlacementID, c.Epoch, 3)
	if err != nil || old.Phase != "verified" || old.BuilderID != c.BuilderID || old.TenantID != c.TenantID || !old.FencedAt.Equal(stop.FencedAt) {
		t.Fatal(old, err)
	}
}

func TestPlacementAuthorityRefusesAmbiguousAdmission(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := runtimeController(t)
	c := confirmedLease(t, s)
	a, err := s.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)
	if _, err := s.PlacementAuthority(c.WorkerID, "another"); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("realm", err)
	}
	disabled, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	off, err := disabled.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)
	if _, err := off.Admit(ctx, c.PlacementID, c.Epoch); !errors.Is(err, pool.ErrStale) {
		t.Fatal("disabled", err)
	}
	if _, err := off.Placement(ctx, c.PlacementID, c.Epoch, 1); err != nil {
		t.Fatal("lost evidence after disable", err)
	}
	reject := func(t *testing.T) {
		t.Helper()
		p, err := a.Admit(ctx, c.PlacementID, c.Epoch)
		if !errors.Is(err, pool.ErrStale) || p != (pool.Placement{}) {
			t.Fatal("unsafe admission", p, err)
		}
	}
	for _, table := range []string{"lease_intents", "check_intents"} {
		t.Run(table, func(t *testing.T) {
			s.mustExec(t, ctx, "INSERT INTO openshell_test."+table+"(placement,token) VALUES($1,gen_random_uuid())", c.PlacementID)
			reject(t)
			s.mustExec(t, ctx, "DELETE FROM openshell_test."+table)
		})
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET disputed=true")
	reject(t)
	if _, err := a.Placement(ctx, c.PlacementID, c.Epoch, 1); err != nil {
		t.Fatal("dispute erased ownership", err)
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET disputed=false")
	s.mustExec(t, ctx, "UPDATE openshell_test.provider_identity SET workspace_id='replacement'")
	reject(t)
	if _, err := a.Placement(ctx, c.PlacementID, c.Epoch, 1); !errors.Is(err, pool.ErrStale) {
		t.Fatal("ambiguous provider identity", err)
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.provider_identity SET workspace_id='opaque-id'")
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET builder='replacement'")
	reject(t)
	if _, err := a.Placement(ctx, c.PlacementID, c.Epoch, 1); !errors.Is(err, pool.ErrStale) {
		t.Fatal("mismatched owner", err)
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.allocations SET builder='builder'")
	s.mustExec(t, ctx, "INSERT INTO openshell_test.usage_clock(worker,observed_at) VALUES('node',clock_timestamp()+interval '1 minute')")
	reject(t)
	s.mustExec(t, ctx, "DELETE FROM openshell_test.usage_clock")
	if _, err := a.Admit(ctx, c.PlacementID, c.Epoch); err != nil {
		t.Fatal(err)
	}
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=jsonb_set(body,'{expiresAt}',to_jsonb(clock_timestamp()))")
	reject(t)
}

func TestPlacementAuthorityWaitsForDrain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := runtimeController(t)
	c := confirmedLease(t, s)
	a, err := s.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	_, err = s.transition(ctx, tx, pool.Command{Op: "drain", WorkerID: c.WorkerID, Realm: c.Realm})
	requireOK(t, err)
	done := make(chan error, 1)
	go func() { _, err := a.Admit(ctx, c.PlacementID, c.Epoch); done <- err }()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	requireOK(t, tx.Commit(ctx))
	select {
	case err := <-done:
		if !errors.Is(err, pool.ErrStale) {
			t.Fatal("drain lost to admission", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admission blocked cleanup")
	}
}

// Starting a controller with observation enabled cannot retroactively turn an
// unmetered reservation into a witnessed placement. Shutdown also closes new
// admissions while the owner can still attribute a final stop.
func TestPlacementAuthorityOptInAndShutdown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, observe := range []bool{false, true} {
		name := "reserved-before-enable"
		if observe {
			name = "stopped-controller"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := processService(t)
			s.meterAllocations = observe
			c := confirmedLease(t, s)
			restarted, err := NewWithAllocationMeter(ctx, s.db, testRoutes(), true)
			requireOK(t, err)
			a, err := restarted.PlacementAuthority(c.WorkerID, c.Realm)
			requireOK(t, err)
			if observe {
				_, err = a.Admit(ctx, c.PlacementID, c.Epoch)
				requireOK(t, err)
				done, stop := context.WithCancel(ctx)
				stop()
				restarted.Run(done)
			}
			if _, err := a.Admit(ctx, c.PlacementID, c.Epoch); !errors.Is(err, pool.ErrStale) {
				t.Fatal(name, err)
			}
			_, err = a.Placement(ctx, c.PlacementID, c.Epoch, 1)
			if observe && err != nil || !observe && !errors.Is(err, pool.ErrStale) {
				t.Fatal("wrong attribution after restart", err)
			}
		})
	}
}

func TestPlacementAuthorityBlocksPendingFleetTakeover(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := runtimeController(t)
	c := request(1)
	claim := pool.Command{Op: "claim", TenantID: c.TenantID, BuilderID: c.BuilderID, AgentID: c.AgentID}
	current, err := s.Command(ctx, claim)
	requireOK(t, err)
	c.FleetClaim, c.FleetBinding = current.FleetClaim, "generation"
	s.mustCommand(t, ctx, c)
	current, err = s.Command(ctx, claim)
	requireOK(t, err)
	c.Op, c.WorkerID, c.Realm, c.FleetClaim = "admit", current.Placement.WorkerID, current.Placement.Realm, current.FleetClaim
	s.mustCommand(t, ctx, c)
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	a, err := s.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)
	_, err = a.Admit(ctx, c.PlacementID, c.Epoch)
	requireOK(t, err)
	s.mustCommand(t, ctx, claim)
	if _, err := a.Admit(ctx, c.PlacementID, c.Epoch); !errors.Is(err, pool.ErrStale) {
		t.Fatal("takeover in progress", err)
	}
	_, err = a.Placement(ctx, c.PlacementID, c.Epoch, 1)
	requireOK(t, err)
}

func TestPlacementAuthorityRereadsDisputeAfterPlacementWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := runtimeController(t)
	c := confirmedLease(t, s)
	a, err := s.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)

	// One guard applies on each side of commit. No snapshot allows admission.
	s.mustExec(t, ctx, "INSERT INTO openshell_test.check_intents(placement,token) VALUES($1,gen_random_uuid())", c.PlacementID)
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	for _, query := range []string{
		"SELECT id FROM openshell_test.placements WHERE id=$1 FOR UPDATE",
		"UPDATE openshell_test.allocations SET disputed=true WHERE placement=$1",
		"DELETE FROM openshell_test.check_intents WHERE placement=$1",
	} {
		tag, err := tx.Exec(ctx, query, c.PlacementID)
		requireOK(t, err)
		if tag.RowsAffected() != 1 {
			t.Fatalf("expected one row for %s, got %v", query, tag)
		}
	}

	done := make(chan error, 1)
	go func() { _, err := a.Admit(ctx, c.PlacementID, c.Epoch); done <- err }()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	requireOK(t, tx.Commit(ctx))
	select {
	case err := <-done:
		if !errors.Is(err, pool.ErrStale) {
			t.Fatal("admission missed dispute committed during placement wait", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admission blocked after dispute committed")
	}
}
