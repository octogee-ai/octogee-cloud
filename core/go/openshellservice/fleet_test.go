package openshellservice

import (
	"errors"
	"testing"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestFleetClaimFencesLateReservation(t *testing.T) {
	t.Parallel()
	s := configured(t)
	ctx := t.Context()
	c := request(1)
	claim := pool.Command{Op: "claim", AgentID: c.AgentID, BuilderID: c.BuilderID, TenantID: c.TenantID}
	first, err := s.Command(ctx, claim)
	requireOK(t, err)
	barrier, err := s.Command(ctx, claim)
	requireOK(t, err)
	if first.FleetClaim == "" || first.FleetClaim == barrier.FleetClaim || !barrier.FleetVacant || barrier.Placement != nil {
		t.Fatal("missing fresh absence barrier")
	}
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrConflict) {
		t.Fatalf("unfenced controller reserve = %v", err)
	}
	c.FleetClaim = first.FleetClaim
	c.FleetBinding = "binding"
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatalf("late reservation = %v", err)
	}
	c.FleetClaim = barrier.FleetClaim
	wrong := c
	wrong.BuilderID = "foreign"
	if _, err := s.Command(ctx, wrong); !errors.Is(err, pool.ErrStale) {
		t.Fatalf("foreign reserve = %v", err)
	}
	s.mustCommand(t, ctx, c)
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatalf("replayed reservation = %v", err)
	}
	current, err := s.Command(ctx, claim)
	requireOK(t, err)
	if p := current.Placement; p == nil || p.PlacementID != c.PlacementID || p.FleetBinding != c.FleetBinding || p.Phase != "held" {
		t.Fatalf("lost placement %+v", p)
	}
	s.mustExec(t, ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{expiresAt}',to_jsonb(clock_timestamp()-interval '1 second')) WHERE id=$1`, c.PlacementID)
	admit := c
	admit.Op, admit.WorkerID, admit.Realm, admit.FleetClaim = "admit", current.Placement.WorkerID, current.Placement.Realm, current.FleetClaim
	if _, err := s.Command(ctx, admit); !errors.Is(err, pool.ErrStale) {
		t.Fatalf("expired hold admitted: %v", err)
	}
	s.mustCommand(t, ctx, pool.Command{Op: "sweep"})
	if st, err := s.Inspect(ctx, c.PlacementID); err != nil || st.Placement.Phase != "fenced" {
		t.Fatalf("abandoned hold not fenced: %+v, %v", st, err)
	}
	claim.BuilderID = "another"
	if _, err := s.Command(ctx, claim); !errors.Is(err, pool.ErrConflict) {
		t.Fatalf("foreign claim = %v", err)
	}
}

func TestFleetLeaseRequiresFleetBinding(t *testing.T) {
	t.Parallel()
	s := processService(t)
	ctx := t.Context()
	c := request(2)
	ask := pool.Command{Op: "claim", TenantID: c.TenantID, BuilderID: c.BuilderID, AgentID: c.AgentID}
	claim, err := s.Command(ctx, ask)
	requireOK(t, err)
	c.FleetBinding, c.FleetClaim = "generation", claim.FleetClaim
	s.mustCommand(t, ctx, c)
	if held, err := s.Command(ctx, ask); err != nil {
		t.Fatal(err)
	} else if held.Placement == nil || held.Placement.Phase != "held" {
		t.Fatal("reservation bypassed hold")
	} else {
		if err := s.Reconcile(ctx, c.PlacementID); err == nil {
			t.Fatal("held placement reached provider")
		}
		admit := c
		admit.Op, admit.FleetClaim, admit.WorkerID, admit.Realm = "admit", held.FleetClaim, held.Placement.WorkerID, held.Placement.Realm
		s.mustCommand(t, ctx, admit)
	}
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	status, err := s.Inspect(ctx, c.PlacementID)
	requireOK(t, err)
	p := status.Placement
	c.Op, c.FleetClaim, c.WorkerID, c.Realm, c.ExpiresAt, c.WorkspaceID = "renew", "", p.WorkerID, p.Realm, p.ExpiresAt, p.WorkspaceID
	// A lost mount made the former leader queue a release. A new leader
	// observes the recovered mount and renews the same assignment.
	older, err := s.Command(ctx, ask)
	requireOK(t, err)
	delayed := c
	delayed.Op, delayed.FleetClaim, delayed.ExpiresAt = "release", older.FleetClaim, pool.Command{}.ExpiresAt
	newer, err := s.Command(ctx, ask)
	requireOK(t, err)
	c.FleetClaim = newer.FleetClaim
	t.Run("old-intent", func(t *testing.T) {
		stale := c
		stale.FleetClaim = older.FleetClaim
		if _, err := s.guardLease(ctx, &stale, s.withGuardLock); !errors.Is(err, pool.ErrStale) {
			t.Fatalf("stale claim obtained renewal intent: %v", err)
		}
	})
	for _, binding := range []string{"", "wrong"} {
		wrong := c
		wrong.FleetBinding = binding
		if _, err := s.Command(ctx, wrong); !errors.Is(err, pool.ErrStale) {
			t.Fatalf("unbound renewal (%q) = %v", binding, err)
		}
	}
	r, err := s.Command(ctx, c)
	requireOK(t, err)
	if !r.Placement.ExpiresAt.After(p.ExpiresAt) {
		t.Fatal("failed to renew bound placement")
	}
	if _, err := s.Command(ctx, delayed); !errors.Is(err, pool.ErrStale) {
		t.Fatalf("delayed release fenced fresh lease: %v", err)
	}
	t.Run("unbound-release", func(t *testing.T) {
		unbound := delayed
		unbound.FleetClaim, unbound.FleetBinding = "", ""
		if _, err := s.Command(ctx, unbound); !errors.Is(err, pool.ErrStale) {
			t.Fatalf("unbound release fenced fleet placement: %v", err)
		}
	})
	current, err := s.Command(ctx, ask)
	requireOK(t, err)
	if current.Placement.Phase != "active" || !current.Placement.ExpiresAt.Equal(r.Placement.ExpiresAt) {
		t.Fatal("stale release changed renewed placement")
	}
	c.Op, c.FleetClaim = "release", current.FleetClaim
	s.mustCommand(t, ctx, c)
}

func TestFleetVacancyOwnership(t *testing.T) {
	t.Parallel()
	s := configured(t)
	ctx := t.Context()
	c := request(3)
	claim := pool.Command{Op: "claim", TenantID: c.TenantID, BuilderID: c.BuilderID, AgentID: c.AgentID}
	first, err := s.Command(ctx, claim)
	requireOK(t, err)
	for _, wrong := range []pool.Command{
		{Op: "claim", TenantID: "other", BuilderID: c.BuilderID, AgentID: c.AgentID},
		{Op: "claim", TenantID: c.TenantID, BuilderID: "other", AgentID: c.AgentID},
	} {
		if _, err := s.Command(ctx, wrong); !errors.Is(err, pool.ErrConflict) {
			t.Fatalf("vacant owner overwritten: %v", err)
		}
	}
	c.FleetClaim, c.FleetBinding = first.FleetClaim, "binding"
	s.mustCommand(t, ctx, c)
}

func TestFleetIndexUpgrade(t *testing.T) {
	t.Parallel()
	s := fixture(t)
	ctx := t.Context()
	s.mustExec(t, ctx, `DROP INDEX IF EXISTS openshell_test.os_leased_with_holds;
    DROP INDEX IF EXISTS openshell_test.os_leased;
    CREATE INDEX os_leased ON openshell_test.placements ((body->>'phase'))
    WHERE body->>'phase' IN ('reserved','active')`)
	_, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	var covers bool
	requireOK(t, s.db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM (SELECT pg_get_indexdef(indexrelid) AS indexdef FROM pg_index
        WHERE indrelid='openshell_test.placements'::regclass) AS own
        WHERE indexdef LIKE '%held%' AND indexdef LIKE '%reserved%' AND indexdef LIKE '%active%')`).Scan(&covers))
	if !covers {
		t.Fatal("sweep index omits holds after upgrade")
	}
}
