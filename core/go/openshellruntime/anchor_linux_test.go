package openshellruntime

import (
	"context"
	"errors"
	"testing"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type decodedLease struct{ completionAuthority }

func (a decodedLease) CheckWorkspace(ctx context.Context, _ pool.Placement) error {
	d, ok := ctx.Deadline()
	if !ok || d == d.Round(0) || d.After(a.p.ExpiresAt) {
		return errors.New("deadline lost monotonic anchor or exceeded decoded expiry")
	}
	return ctx.Err()
}

func TestPreflightKeepsMonotonicDeadline(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	p.ExpiresAt = p.ExpiresAt.UTC()
	h := decodedLease{completionAuthority{p}}
	q := Request{PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: p.WorkspaceID, TenantID: p.TenantID, BuilderID: p.BuilderID, WorkloadID: "job", SessionID: "session"}
	err := Run(t.Context(), cfg, h, func(ctx context.Context, r *Runtime) error {
		return r.Do(ctx, q, func(job context.Context) error { return h.CheckWorkspace(job, p) })
	})
	if err != nil {
		t.Fatal(err)
	}
}
