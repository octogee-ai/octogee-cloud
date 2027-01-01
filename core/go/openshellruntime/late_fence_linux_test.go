package openshellruntime

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type expiringFence struct {
	completionAuthority
	reads int
}

func (h *expiringFence) Placement(ctx context.Context, _ string, _ uint64, _ int64) (pool.Placement, error) {
	h.reads++
	p := h.p
	if h.reads == 1 {
		p.Phase, p.FencedAt = "fenced", time.Now()
		// Resume after the lookup timer has fired with a complete
		// response. A retry would be routed to a stale active replica.
		<-ctx.Done()
	}
	return p, nil
}

func TestFenceAtReadDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := pool.Placement{PlacementID: "one", Epoch: 1, Phase: "active", ConfirmedAt: time.Now().Add(-time.Second), ExpiresAt: time.Now().Add(time.Minute)}
		h := &expiringFence{completionAuthority: completionAuthority{p}}
		var revoked string
		w := &witnessHistory{History: h, expected: p, opening: time.Now(), revoke: func(id string) { revoked = id }}
		start, err := w.Placement(t.Context(), p.PlacementID, p.Epoch, 2)
		if err != nil || start != p || revoked != p.PlacementID || h.reads != 1 {
			t.Fatal("retried away a confirmed revocation", revoked, h.reads, err)
		}
		w.opening = time.Time{}
		stop, err := w.Placement(t.Context(), p.PlacementID, p.Epoch, 3)
		if err != nil || stop.Phase != "fenced" || stop.FencedAt.IsZero() {
			t.Fatal("stop lost revocation", err)
		}
	})
}
