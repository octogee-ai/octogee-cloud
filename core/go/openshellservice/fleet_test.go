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
