package openshellservice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestWorkloadPreflightChecksExistingGrantWithoutRenewing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := processServiceAt(t, dir)
	s.meterAllocations = true
	c := confirmedLease(t, s)
	ctx := t.Context()
	a, err := s.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)
	p, err := a.Admit(ctx, c.PlacementID, c.Epoch)
	requireOK(t, err)
	requireOK(t, a.CheckWorkspace(ctx, p))
	wrong := p
	wrong.WorkspaceID = "other"
	if err := a.CheckWorkspace(ctx, wrong); !errors.Is(err, pool.ErrStale) {
		t.Fatal("accepted substituted workspace", err)
	}
	member := filepath.Join(dir, "fixture-member")
	requireOK(t, os.WriteFile(member, nil, 0600))
	if err := a.CheckWorkspace(ctx, p); err == nil {
		t.Fatal("missing provider grant admitted")
	}
	data, err := os.ReadFile(member)
	requireOK(t, err)
	if len(data) != 0 {
		t.Fatal("preflight restored a withdrawn grant")
	}
	status, err := s.Inspect(ctx, c.PlacementID)
	requireOK(t, err)
	if !status.Placement.ExpiresAt.Equal(c.ExpiresAt) {
		t.Fatal("preflight extended lease")
	}
}

func TestWorkloadPreflightNeverCleansUpDuringFence(t *testing.T) {
	t.Parallel()
	s := processService(t)
	s.meterAllocations = true
	c := confirmedLease(t, s)
	ctx := t.Context()
	a, err := s.PlacementAuthority(c.WorkerID, c.Realm)
	requireOK(t, err)
	p, err := a.Admit(ctx, c.PlacementID, c.Epoch)
	requireOK(t, err)
	s.routes["node"] = route{"realm", delayedCheck{backend: s.routes["node"].client, after: func(ctx context.Context) error {
		c.Op = "release"
		_, err := s.Command(ctx, c)
		return err
	}}}
	for range 2 {
		if err := a.CheckWorkspace(ctx, p); !errors.Is(err, pool.ErrStale) {
			t.Fatal("expected fence during or before inventory", err)
		}
		status, err := s.Inspect(ctx, c.PlacementID)
		requireOK(t, err)
		if status.Placement.Phase != "fenced" || status.RemovedAt != nil {
			t.Fatal("preflight must leave removal to the reconciler", status)
		}
	}
}
