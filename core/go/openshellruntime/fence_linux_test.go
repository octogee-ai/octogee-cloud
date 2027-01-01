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
		// The controller clock can trail the worker within allowed skew.
		p.Phase, p.FencedAt = "fenced", time.Now().Add(-300*time.Millisecond)
	}
	return p, err
}

func TestFenceWhileWaitingToStartWorkload(t *testing.T) {
	t.Parallel()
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
			return errors.Join(errors.New("first job missed the admission barrier"), err)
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

func TestProviderWithdrawnDuringConfirmation(t *testing.T) {
	t.Parallel()
	cfg, h, q := setupRuntime(t)
	revoked := false
	h.lookup = func(n int64) error {
		if n == 1 {
			revoked = true
		}
		return nil
	}
	called := false
	err := live.Run(t.Context(), cfg, revokedGrant{h, &revoked}, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { called = true; return nil })
	})
	if !errors.Is(err, pool.ErrStale) || called || !revoked {
		t.Fatal("dispatch after provider withdrawal", err)
	}
	retained(t, cfg, 2)
}

type revokedGrant struct {
	*authority
	revoked *bool
}

func (h revokedGrant) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if *h.revoked {
		return pool.ErrStale
	}
	return h.authority.CheckWorkspace(ctx, p)
}

func TestDelayedSessionDispatchClock(t *testing.T) {
	cfg, h, q := setupRuntime(t)
	a := dispatchHistory{inventory{q.PlacementID: h.lease}, func(ctx context.Context, id string) error {
		b, err := os.ReadFile(filepath.Join(cfg.EvidenceDir, "head"))
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "session_start") {
			time.Sleep(500 * time.Millisecond)
		}
		return ctx.Err()
	}}
	var entered time.Time
	err := live.Run(t.Context(), cfg, a, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { entered = time.Now(); return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	start := retained(t, cfg, 4)[1]
	if delay := entered.UnixMilli() - start.UnixMS; delay > 200 || delay < -5 {
		t.Fatal("session includes final admission", delay)
	}
}

func TestFenceAfterAcceptedStart(t *testing.T) {
	t.Parallel()
	cfg, h, q := setupRuntime(t)
	leases := inventory{q.PlacementID: h.lease}
	history := fencedHistory{dispatchHistory{leases, func(ctx context.Context, _ string) error { return ctx.Err() }}, q.PlacementID}
	err := live.Run(t.Context(), cfg, history, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { return nil })
	})
	// Either the callback completed first or confirmation cancelled it.
	if err != nil && !errors.Is(err, pool.ErrStale) {
		t.Fatal(err)
	}
	retained(t, cfg, 4)
}
