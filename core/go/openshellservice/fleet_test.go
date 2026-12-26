package openshellservice

import (
	"errors"
	"testing"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestFleetClaimFencesLateReservation(t *testing.T) {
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
	if p := current.Placement; p == nil || p.PlacementID != c.PlacementID || p.FleetBinding != c.FleetBinding || p.Phase != "reserved" {
		t.Fatalf("lost placement %+v", p)
	}
	claim.BuilderID = "another"
	if _, err := s.Command(ctx, claim); !errors.Is(err, pool.ErrConflict) {
		t.Fatalf("foreign claim = %v", err)
	}
}

func TestFleetLeaseRequiresFleetBinding(t *testing.T) {
	s := processService(t)
	ctx := t.Context()
	c := request(2)
	claim, err := s.Command(ctx, pool.Command{Op: "claim", TenantID: c.TenantID, BuilderID: c.BuilderID, AgentID: c.AgentID})
	requireOK(t, err)
	c.FleetBinding, c.FleetClaim = "generation", claim.FleetClaim
	s.mustCommand(t, ctx, c)
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	status, err := s.Inspect(ctx, c.PlacementID)
	requireOK(t, err)
	p := status.Placement
	c.Op, c.FleetClaim, c.WorkerID, c.Realm, c.ExpiresAt, c.WorkspaceID = "renew", "", p.WorkerID, p.Realm, p.ExpiresAt, p.WorkspaceID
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
	c.Op = "release"
	s.mustCommand(t, ctx, c)
}

func TestFleetVacancyOwnership(t *testing.T) {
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
