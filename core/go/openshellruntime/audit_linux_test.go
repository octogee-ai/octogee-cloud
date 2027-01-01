package openshellruntime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type inventoryProbe struct {
	*authority
	from, to         atomic.Int64
	denied           bool
	revokeOnDispatch bool
	checks           atomic.Int32
}

func (i *inventoryProbe) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if p != i.lease {
		return errors.New("wrong inspection")
	}
	i.from.Store(time.Now().UnixMilli())
	// Allow preflight, workload admission and both dispatch checks. Withdraw
	// the grant when the operation itself reads provider inventory.
	if i.denied || (i.revokeOnDispatch && i.checks.Add(1) > 4) {
		return pool.ErrStale
	}
	// Keep each observation distinguishable from an earlier admission check.
	select {
	case <-time.After(3 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	i.to.Store(time.Now().UnixMilli())
	return nil
}

func TestAuditLosesGrantDuringDispatch(t *testing.T) {
	t.Parallel()
	cfg, h, q := setupRuntime(t)
	provider := &inventoryProbe{authority: h, revokeOnDispatch: true}
	err := live.Run(t.Context(), cfg, provider, func(ctx context.Context, r *live.Runtime) error {
		receipt, err := r.AuditPlacement(ctx, q)
		if !errors.Is(err, pool.ErrStale) || receipt != (usage.AuditReceipt{}) {
			return errors.New("in-session grant loss did not refuse the receipt")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	events := retained(t, cfg, 4)
	start, stop := events[1], events[2]
	if start.Kind != usage.SessionStart || stop.Kind != usage.SessionStop ||
		start.SessionID != q.SessionID || stop.SessionID != q.SessionID || start.AttemptID != stop.AttemptID {
		t.Fatal("failed inventory operation must retain its actual session", start, stop)
	}
}

func TestPlacementAuditMeasuresFreshInventory(t *testing.T) {
	t.Parallel()
	cfg, h, q := setupRuntime(t)
	provider := &inventoryProbe{authority: h}
	var result usage.AuditReceipt
	err := live.Run(t.Context(), cfg, provider, func(ctx context.Context, r *live.Runtime) error {
		wrong := q
		wrong.BuilderID = "other"
		if receipt, err := r.AuditPlacement(ctx, wrong); !errors.Is(err, pool.ErrStale) || receipt != (usage.AuditReceipt{}) || provider.from.Load() != 0 {
			return errors.New("wrong builder reached provider")
		}
		provider.denied = true
		if receipt, err := r.AuditPlacement(ctx, q); !errors.Is(err, pool.ErrStale) || receipt != (usage.AuditReceipt{}) || provider.from.Load() == 0 {
			return errors.New("ignored lost grant")
		}
		provider.denied = false
		var err error
		result, err = r.AuditPlacement(ctx, q)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	events := retained(t, cfg, 4)
	start, stop := events[1], events[2]
	if !result.Valid() || result.WorkerID != cfg.Lifecycle.WorkerID || result.BootID != cfg.Lifecycle.BootID ||
		result.TenantID != q.TenantID || result.BuilderID != q.BuilderID || result.PlacementID != q.PlacementID || result.WorkspaceID != q.WorkspaceID ||
		result.Epoch != q.Epoch || result.WorkloadID != q.WorkloadID || result.SessionID != q.SessionID {
		t.Fatal("inventory attributed to wrong assignment", result)
	}
	if result.FromMS > provider.from.Load() || result.ToMS < provider.to.Load() ||
		start.Kind != usage.SessionStart || stop.Kind != usage.SessionStop || start.SessionID != result.SessionID || stop.SessionID != result.SessionID ||
		stop.MonotonicMS-start.MonotonicMS+1 < result.ToMS-result.FromMS {
		t.Fatal("inventory check outside measured session", result, start, stop)
	}
	t.Logf("controller inventory %dms, metered session %dms", result.ToMS-result.FromMS, stop.MonotonicMS-start.MonotonicMS)
}
