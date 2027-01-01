package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type blockedGrantProbe struct {
	completionAuthority
	entered, canceled, release chan struct{}
}

func (h blockedGrantProbe) CheckWorkspace(ctx context.Context, _ pool.Placement) error {
	close(h.entered)
	select {
	case <-ctx.Done():
		close(h.canceled)
		<-h.release
	case <-h.release:
	}
	return ctx.Err()
}

func TestExpiryWhileWorkspaceProbeBlocked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Model resume with the original wall lease expired while the
		// monotonic budget and the controller's renewed lease still run.
		now := time.Now()
		p := pool.Placement{WorkerID: "worker", Realm: "realm", Phase: "active", ConfirmedAt: now.Add(-time.Second), ExpiresAt: now.Add(5500 * time.Millisecond), PlacementID: "one", Epoch: 1}
		renewed := p
		renewed.ExpiresAt = now.Add(time.Minute)
		h := blockedGrantProbe{completionAuthority{renewed}, make(chan struct{}), make(chan struct{}), make(chan struct{})}
		w := worker{ctx: t.Context(), history: &witnessHistory{History: h}}
		w.cfg.Lifecycle.WorkerID, w.cfg.Realm = p.WorkerID, p.Realm
		job, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			w.watchLease(job, cancel, Request{PlacementID: p.PlacementID, Epoch: p.Epoch}, p, now.Add(30*time.Second))
		}()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		select {
		case <-h.entered:
		default:
			t.Error("provider probe never started")
		}
		if err := context.Cause(job); !errors.Is(err, pool.ErrStale) || !errors.Is(err, context.DeadlineExceeded) {
			t.Error("blocked probe delayed expiry", err)
		}
		select {
		case <-h.canceled:
		default:
			t.Error("expiry did not cancel the blocked provider probe")
		}
		select {
		case <-joined:
			t.Error("monitor returned before provider cleanup")
		default:
		}
		close(h.release)
		synctest.Wait()
		select {
		case <-joined:
		default:
			t.Error("monitor remained after provider cleanup")
		}
	})
}
