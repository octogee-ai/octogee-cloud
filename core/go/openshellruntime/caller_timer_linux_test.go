package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestIndependentCallerTimer(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"confirmation", "work"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			cfg, p := concurrentOwner(t)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				p.ConfirmedAt, p.ExpiresAt = start.Add(-time.Second), start.Add(time.Minute)
				h := &witnessHistory{History: completionAuthority{p}}
				o, err := producer.OpenOwner(t.Context(), cfg.Lifecycle, cfg.EvidenceDir, h)
				if err != nil {
					t.Fatal(err)
				}
				defer o.Close()
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				w := &worker{cfg: cfg, ctx: ctx, cancel: cancel, owner: o, history: h, records: make(chan record, 4), active: make(map[string]slot), remaining: 2}
				r := Runtime{state: w}
				q := Request{PlacementID: p.PlacementID, Epoch: p.Epoch, TenantID: p.TenantID, BuilderID: p.BuilderID, WorkspaceID: p.WorkspaceID, WorkloadID: "job", SessionID: "session"}
				at := start.Add(100 * time.Millisecond)
				done := make(chan error, 1)
				entered := false
				go func() {
					done <- r.Do(unsignaledDeadline{ctx, at}, q, func(job context.Context) error {
						entered = true
						<-job.Done()
						return context.Cause(job)
					})
				}()
				// Delay the first acknowledgment until after the cutoff in
				// one case. In the other let the callback wait on Done.
				synctest.Wait()
				if len(w.records) != 1 {
					t.Fatal("missing first observation")
				}
				first := <-w.records
				if phase == "work" {
					first.ack <- nil
					synctest.Wait()
				}
				time.Sleep(time.Until(at) - time.Nanosecond)
				synctest.Wait()
				// Only the session start can be waiting in the queue.
				// Check before advancing to the deadline, since a later
				// receive cannot distinguish a premature observation.
				before := 0
				if phase == "work" {
					before = 1
				}
				if len(w.records) != before {
					t.Errorf("premature cleanup during %s", phase)
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				expected := 1
				if phase == "work" {
					expected = 3
				}
				if len(w.records) != expected {
					t.Errorf("caller cutoff did not stage cleanup in %s, got %d observations", phase, len(w.records))
				}
				if phase == "confirmation" {
					first.ack <- nil
				}
				var stopped bool
				for {
					select {
					case rec := <-w.records:
						if rec.event.Kind == usage.WorkloadStop {
							stopped = time.Now().Equal(at)
						}
						rec.ack <- nil
					case err := <-done:
						if !stopped || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pool.ErrStale) || entered != (phase == "work") {
							t.Fatal("incorrect caller expiration", err, entered, stopped)
						}
						return
					}
				}
			})
		})
	}
}
