package openshellruntime

import (
	"context"
	"errors"
	"net"
	"sync"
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
	History
	revoke func(string)
	// Concurrent admission must see a revocation even if its replica
	// still reports active. At most one entry per occupied slot.
	fences   sync.Map // placement ID -> pool.Placement
	expected pool.Placement
	opening  time.Time
}

func (h *witnessHistory) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	// Retry only a transient read. Keep the exact boot ordinal, immutable
	// binding and clock stamp. Never repeat a dispatch or a storage write.
	var p pool.Placement
	for attempt := 0; ; attempt++ {
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		var err error
		p, err = h.History.Placement(read, id, epoch, seq)
		// The lookup may finish just as the timer fires. A complete
		// revocation is irreversible. Validate it below even if the
		// waiter resumed late, rather than retrying it on another
		// replica. An expired active response never grants authority.
		if err == nil && p.Phase != "fenced" && p.Phase != "verified" {
			err = contextFailure(read)
		}
		cancel()
		if err == nil {
			break
		}
		var transport net.Error
		if attempt >= 2 || errors.Is(err, pool.ErrInvalid) || errors.Is(err, pool.ErrStale) ||
			!(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pool.ErrCapacity) || errors.As(err, &transport) && transport.Timeout()) {
			return pool.Placement{}, err
		}
		select {
		case <-ctx.Done():
			return pool.Placement{}, ctx.Err()
		case <-time.After(100 * time.Millisecond << attempt):
		}
	}
	if !sameBinding(h.expected, p) {
		return pool.Placement{}, pool.ErrStale
	}
	// The ordered writer independently admitted this exact opening after
	// its reservation was durable. A later fence may reach history before
	// Confirm. Keep the admitted snapshot for that ordinal only. Stops
	// still see the fence, and the collector applies its own cutoff.
	// Use the earliest observed cutoff for this binding. A lagging
	// replica cannot retract it or change the treatment of an opening
	// which already passed admission before the fence was learned.
	if prior, ok := h.fences.Load(id); ok {
		fence := prior.(pool.Placement)
		if !sameBinding(p, fence) {
			return pool.Placement{}, pool.ErrStale
		}
		switch p.Phase {
		case "active":
			if !p.FencedAt.IsZero() {
				return pool.Placement{}, pool.ErrStale
			}
			p = fence
		case "fenced", "verified":
			if fence.FencedAt.Before(p.FencedAt) {
				p = fence
			}
		default:
			return pool.Placement{}, pool.ErrStale
		}
	}
	if p.Phase == "fenced" || p.Phase == "verified" {
		if p.FencedAt.IsZero() || p.FencedAt.Before(p.ConfirmedAt) {
			return pool.Placement{}, pool.ErrStale
		}
		h.fences.Store(id, p)
		if !h.opening.IsZero() {
			// Keeping the original opening for attribution does not
			// authorize continued work. Signal the slot immediately.
			if h.revoke != nil {
				h.revoke(id)
			}
			// Match the controller's maximum two-second clock skew.
			// Compare to dispatch, never the later history read. Older
			// fences leave disputed evidence for reconciliation.
			if h.opening.Sub(p.FencedAt) > 2*time.Second {
				return pool.Placement{}, pool.ErrStale
			}
			return h.expected, nil
		}
	}
	return p, nil
}

type record struct {
	snapshot pool.Placement
	event    producer.Confirmation
	ack      chan error
}

type stamp func(int64) (producer.Confirmation, error)

var yieldToStop = errors.New("a stop preceded effective dispatch")

type stopPair struct {
	workload    producer.Confirmation
	monitorDone <-chan struct{}
}

// Stops take their place immediately. New starts wait outside the clock
// lock until earlier observations have cleared, so they cannot pass a
// queued stop or count time waiting for a previous admission.
func (w *worker) capture(ctx context.Context, c producer.Confirmation, opening bool, pair *stopPair) (stamp, stamp, chan struct{}, error) {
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
					return nil, nil, nil, context.Cause(ctx)
				case <-w.ctx.Done():
					return nil, nil, nil, context.Cause(w.ctx)
				}
			}
		}
		next := make(chan struct{})
		w.tail = next
		first, err := w.owner.CaptureForStage(c)
		var second stamp
		if pair != nil && err == nil {
			end := pair.workload
			end.Kind = usage.WorkloadStop
			second, err = w.owner.CaptureForStage(end)
		}
		w.clock.Unlock()
		// Neither draining a cancelled probe nor waiting for a prior
		// admission may inflate session time. Join before persistence.
		if pair != nil {
			<-pair.monitorDone
		}
		if prev != nil {
			<-prev
		}
		return first, second, next, err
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
	for {
		ack, err := w.write(ctx, p, c, kind, validate, nil)
		if err != yieldToStop {
			return ack, err
		}
	}
}

func (w *worker) write(ctx context.Context, p pool.Placement, c producer.Confirmation, kind string, validate func() error, pair *stopPair) (<-chan error, error) {
	opening := kind == usage.SessionStart || kind == usage.WorkloadStart
	c.Kind = kind
	first, second, finished, err := w.capture(ctx, c, opening, pair)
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
	stamped, err := first(w.sequence + 1)
	if err != nil {
		if opening && errors.Is(err, producer.ErrFull) {
			return nil, err
		}
		w.fail(err)
		return nil, err
	}
	// A failed lookup fences dispatch. Still retain genuine subsequent
	// stops, even though confirmation must wait for reconciliation.
	var end producer.Confirmation
	if opening {
		var rejected error
		// Once issued, the reservation must either be admitted or
		// withdrawn by the owner, even if cancellation won during sync.
		check := func() error {
			if cause := combine(contextFailure(ctx), contextFailure(w.ctx)); cause != nil {
				return cause
			}
			if stamped.UnixMS >= p.ExpiresAt.UnixMilli() || time.Now().UnixMilli() >= p.ExpiresAt.UnixMilli() {
				return pool.ErrStale
			}
			return validate()
		}
		rejected, err = w.owner.StageDispatch(stamped, check, func(effective producer.Confirmation) error {
			if cause := combine(contextFailure(ctx), contextFailure(w.ctx)); cause != nil {
				return cause
			}
			if effective.UnixMS >= p.ExpiresAt.UnixMilli() || time.Now().UnixMilli() >= p.ExpiresAt.UnixMilli() {
				return pool.ErrStale
			}
			// A concurrent stop may predate the effective timestamp.
			// Withdraw only this unaccepted reservation, flush stops
			// first, then repeat provider and controller admission.
			w.clock.Lock()
			queued := w.tail != finished
			w.clock.Unlock()
			if queued {
				return yieldToStop
			}
			stamped = effective
			return nil
		})
		if rejected != nil {
			return nil, rejected
		}
	} else if second != nil {
		end, err = second(w.sequence + 2)
		if err == nil {
			err = w.owner.StageStops(stamped, end)
		}
	} else {
		err = w.owner.Stage(stamped)
	}
	if err != nil {
		w.fail(err)
		return nil, err
	}
	ack := w.enqueue(p, stamped)
	if second != nil {
		ack = w.enqueue(p, end)
	}
	return ack, nil
}

func (w *worker) enqueue(p pool.Placement, stamped producer.Confirmation) chan error {
	w.sequence = stamped.Sequence
	ack := make(chan error, 1)
	w.records <- record{p, stamped, ack}
	return ack
}

func (w *worker) persist() error {
	h := w.history
	var failure error
	for r := range w.records {
		if failure == nil {
			h.expected = r.snapshot
			// Cancellation fences admissions but must not discard a genuine stop.
			h.opening = time.Time{}
			if r.event.Kind == usage.WorkloadStart || r.event.Kind == usage.SessionStart {
				h.opening = time.UnixMilli(r.event.UnixMS)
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
