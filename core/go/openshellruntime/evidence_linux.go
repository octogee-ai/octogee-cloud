package openshellruntime

import (
	"context"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func sameBinding(a, b pool.Placement) bool {
	return a.PlacementID == b.PlacementID && a.Epoch == b.Epoch && a.WorkerID == b.WorkerID && a.Realm == b.Realm && a.WorkspaceID == b.WorkspaceID &&
		a.AgentID == b.AgentID && a.WorkspaceName == b.WorkspaceName && a.GatewayID == b.GatewayID &&
		a.BuilderID == b.BuilderID && a.TenantID == b.TenantID && a.ConfirmedAt.Equal(b.ConfirmedAt)
}

// Only the single confirmation loop calls Placement. Never substitute
// the tenant from a request, even if the owner is seeing this ID for the
// first time. Compare the independent snapshot to the admission decision.
type witnessHistory struct {
	history  History
	expected pool.Placement
}

func (h *witnessHistory) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	p, err := h.history.Placement(ctx, id, epoch, seq)
	if err != nil {
		return pool.Placement{}, err
	}
	if !sameBinding(h.expected, p) {
		return pool.Placement{}, pool.ErrStale
	}
	return p, nil
}

type record struct {
	snapshot pool.Placement
	event    producer.Confirmation
	ack      chan error
}

// Serialize clock sampling and local staging independently of controller
// lookups. A slot has at most three unconfirmed events after workload start.
func (w *worker) observe(ctx context.Context, p pool.Placement, c producer.Confirmation, kind string) (<-chan error, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	opening := kind == usage.SessionStart || kind == usage.WorkloadStart
	if opening {
		if w.fault != nil {
			return nil, w.fault
		}
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if w.ctx.Err() != nil {
			return nil, context.Cause(w.ctx)
		}
		if time.Now().UnixMilli() >= p.ExpiresAt.UnixMilli() {
			return nil, pool.ErrStale
		}
	}
	c.Sequence = w.sequence + 1
	c.Kind = kind
	stamped, err := w.owner.Witness(c)
	if err != nil {
		w.fault = err
		w.cancel(err)
		return nil, err
	}
	if opening {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if w.ctx.Err() != nil {
			return nil, context.Cause(w.ctx)
		}
		if stamped.UnixMS >= p.ExpiresAt.UnixMilli() || time.Now().UnixMilli() >= p.ExpiresAt.UnixMilli() {
			return nil, pool.ErrStale
		}
	}
	// A failed lookup fences dispatch. Still retain genuine subsequent
	// stops, even though confirmation must wait for reconciliation.
	if err = w.owner.Stage(stamped); err != nil {
		w.fault = err
		w.cancel(err)
		return nil, err
	}
	w.sequence = stamped.Sequence
	if kind == usage.SessionStart {
		// A slow disk may have consumed the remaining lease. A staged
		// dispatch that cannot enter the callback is ambiguous evidence.
		// Fence this boot and never send that start to the collector.
		deadline, limited := ctx.Deadline()
		now := time.Now()
		switch {
		case ctx.Err() != nil:
			err = context.Cause(ctx)
		case w.ctx.Err() != nil:
			err = context.Cause(w.ctx)
		case limited && !now.Before(deadline), now.UnixMilli() >= p.ExpiresAt.UnixMilli():
			err = pool.ErrStale
		}
		if err != nil {
			w.fault = err
			w.cancel(err)
			return nil, err
		}
	}
	ack := make(chan error, 1)
	w.records <- record{p, stamped, ack}
	return ack, nil
}

func (w *worker) persist(h *witnessHistory) error {
	var failure error
	for r := range w.records {
		if failure == nil {
			h.expected = r.snapshot
			// Cancellation fences admissions but must not discard a genuine stop.
			ctx, end := context.WithTimeout(context.WithoutCancel(w.ctx), 5*time.Second)
			failure = w.owner.Confirm(ctx, r.event)
			end()
			if failure != nil {
				w.mu.Lock()
				w.fault = failure
				w.cancel(failure)
				w.mu.Unlock()
			}
		}
		r.ack <- failure
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fault
}
