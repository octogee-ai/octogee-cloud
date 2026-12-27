package main

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	trusted "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
)

func TestDispatchRequiresMeter(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitForMeter(ctx, dir) == nil {
		t.Fatal("accepted absent meter")
	}
	reader, err := os.Open(dir)
	requireOK(t, err)
	defer reader.Close()
	requireOK(t, syscall.Flock(int(reader.Fd()), syscall.LOCK_EX))
	requireOK(t, waitForMeter(t.Context(), dir))
	if waitForMeter(ctx, dir) == nil {
		t.Fatal("accepted ready meter after shutdown")
	}
}

type auditInventory struct {
	trusted.History
	p      pool.Placement
	checks int
}

func (i *auditInventory) Admit(context.Context, string, uint64) (pool.Placement, error) {
	return i.p, nil
}
func (i *auditInventory) CheckWorkspace(_ context.Context, p pool.Placement) error {
	i.checks++
	if p != i.p {
		return errors.New("wrong inspection")
	}
	return pool.ErrStale
}

func TestAuditRejectsBindingChangeOrLostProviderGrant(t *testing.T) {
	q := trusted.Request{PlacementID: "p", Epoch: 2, BuilderID: "b", TenantID: "t", WorkspaceID: "w"}
	i := &auditInventory{p: pool.Placement{PlacementID: "p", Epoch: 2, BuilderID: "other", TenantID: "t", WorkspaceID: "w"}}
	if auditPlacement(t.Context(), i, q) == nil || i.checks != 0 {
		t.Fatal("checked another builder")
	}
	i.p.BuilderID = q.BuilderID
	if auditPlacement(t.Context(), i, q) != pool.ErrStale || i.checks != 1 {
		t.Fatal("skipped provider inventory or ignored lost grant")
	}
}
