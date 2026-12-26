package openshellruntime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
)

type fencedHistory struct {
	dispatchHistory
	revoked string
}

func (h fencedHistory) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	p, err := h.inventory.Placement(ctx, id, epoch, seq)
	if id == h.revoked && seq >= 2 {
		p.Phase, p.FencedAt = "fenced", time.Now()
	}
	return p, err
}

func TestFenceWhileWaitingToStartWorkload(t *testing.T) {
	cfg, source, a := setupRuntime(t)
	b := a
	b.WorkspaceID, b.PlacementID = "other", "second"
	second := source.lease
	second.PlacementID, second.WorkspaceID = b.PlacementID, b.WorkspaceID
	leases := inventory{a.PlacementID: source.lease, b.PlacementID: second}
	ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
	defer end()
	held, queued := make(chan struct{}), make(chan struct{})
	var once sync.Once
	calls := 0
	h := fencedHistory{dispatchHistory{leases, func(ctx context.Context, id string) error {
		if id == b.PlacementID {
			calls++
			if calls == 2 {
				close(queued)
			}
			if calls > 2 {
				return pool.ErrStale
			}
			return nil
		}
		raw, err := os.ReadFile(filepath.Join(cfg.EvidenceDir, "head"))
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "session_start") {
			once.Do(func() {
				close(held)
				select {
				case <-queued:
				case <-ctx.Done():
				}
			})
		}
		return ctx.Err()
	}}, b.PlacementID}
	err := live.Run(ctx, cfg, h, func(ctx context.Context, r *live.Runtime) error {
		done := make(chan error, 1)
		go func() { done <- r.Do(ctx, a, func(context.Context) error { return nil }) }()
		select {
		case <-held:
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := r.Do(ctx, b, func(context.Context) error { return errors.New("dispatched fenced job") }); !errors.Is(err, pool.ErrStale) {
			return errors.New("withdrawal was not local to queued job")
		}
		return <-done
	})
	if err != nil {
		t.Fatal(err)
	}
	retained(t, cfg, 4)
	if err := live.Run(ctx, cfg, leases, func(context.Context, *live.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestFenceAfterAcceptedStart(t *testing.T) {
	cfg, h, q := setupRuntime(t)
	leases := inventory{q.PlacementID: h.lease}
	history := fencedHistory{dispatchHistory{leases, func(ctx context.Context, _ string) error { return ctx.Err() }}, q.PlacementID}
	err := live.Run(t.Context(), cfg, history, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	retained(t, cfg, 4)
}
