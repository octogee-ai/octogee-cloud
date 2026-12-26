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
	history   History
	expected  pool.Placement
	openingMS int64
}

func (h *witnessHistory) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p, err := h.history.Placement(read, id, epoch, seq)
	if err != nil {
		return pool.Placement{}, err
	}
	if !sameBinding(h.expected, p) {
		return pool.Placement{}, pool.ErrStale
	}
	// The ordered writer independently admitted this exact opening after
	// its timestamp was durable. A later fence may reach history before
	// Confirm. Keep the admitted snapshot for that ordinal only. Stops
	// still see the fence, and the collector applies its own cutoff.
	if h.openingMS != 0 && (p.Phase == "fenced" || p.Phase == "verified") &&
		!p.FencedAt.IsZero() && p.FencedAt.UnixMilli() >= h.openingMS {
		return h.expected, nil
	}
	return p, nil
}

type record struct {
	snapshot pool.Placement
	event    producer.Confirmation
	ack      chan error
}

// Stops take their place immediately. New starts wait outside the clock
// lock until earlier observations have cleared, so they cannot pass a
// queued stop or count time waiting for a previous admission.
func (w *worker) capture(ctx context.Context, c producer.Confirmation, opening bool) (func(int64) (producer.Confirmation, error), chan struct{}, error) {
	for {
		w.clock.Lock()
		prev := w.tail
		if opening && prev != nil {
			select {
			case <-prev:
			default:
				w.clock.Unlock()
				select {
				case <-prev:
					continue
				case <-ctx.Done():
					return nil, nil, context.Cause(ctx)
				case <-w.ctx.Done():
					return nil, nil, context.Cause(w.ctx)
				}
			}
		}
		next := make(chan struct{})
		w.tail = next
		stamp, err := w.owner.CaptureForStage(c)
		w.clock.Unlock()
		if prev != nil {
			<-prev
		}
		return stamp, next, err
	}
}

// Cancellation precedes all lock waits. A failed confirmation must be
// visible even to a dispatcher currently inside its final lease check.
func (w *worker) fail(err error) {
	w.cancel(err)
	w.mu.Lock()
	if w.fault == nil {
		w.fault = err
	}
	w.mu.Unlock()
}

func (w *worker) observe(ctx context.Context, p pool.Placement, c producer.Confirmation, kind string, validate func() error) (<-chan error, error) {
	opening := kind == usage.SessionStart || kind == usage.WorkloadStart
	c.Kind = kind
	stamp, finished, err := w.capture(ctx, c, opening)
	if finished == nil {
		return nil, err
	}
	defer close(finished)
	if err != nil {
		w.fail(err)
		return nil, err
	}
	if opening {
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
	stamped, err := stamp(w.sequence + 1)
	if err != nil {
		w.fail(err)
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
	if opening {
		var rejected error
		rejected, err = w.owner.StageDispatch(stamped, validate)
		if rejected != nil {
			return nil, rejected
		}
	} else {
		err = w.owner.Stage(stamped)
	}
	if err != nil {
		w.fail(err)
		return nil, err
	}
	w.sequence = stamped.Sequence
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
			h.openingMS = 0
			if r.event.Kind == usage.WorkloadStart || r.event.Kind == usage.SessionStart {
				h.openingMS = r.event.UnixMS
			}
			failure = w.owner.Confirm(context.WithoutCancel(w.ctx), r.event)
			if failure != nil {
				w.fail(failure)
			}
		}
		r.ack <- failure
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fault
}
