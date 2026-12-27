package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type staleReplica struct{ blockedHistory }

func (h staleReplica) Admit(context.Context, string, uint64) (pool.Placement, error) {
	p := h.p
	p.Phase, p.FencedAt = "active", time.Time{}
	return p, nil
}

func (h staleReplica) CheckWorkspace(context.Context, pool.Placement) error { return nil }

func TestFencePredatesAdmission(t *testing.T) {
	cfg, p := concurrentOwner(t)
	p.ConfirmedAt = time.Now().Add(-time.Minute)
	p.Phase, p.FencedAt = "fenced", time.Now().Add(-10*time.Second)
	q := Request{PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: p.WorkspaceID, BuilderID: p.BuilderID, TenantID: p.TenantID, WorkloadID: "work", SessionID: "session"}
	called := false
	err := Run(t.Context(), cfg, staleReplica{blockedHistory{p: p}}, func(ctx context.Context, r *Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { called = true; return nil })
	})
	if called || !errors.Is(err, pool.ErrStale) {
		t.Fatal("missed revoked placement", err)
	}
	o, err := producer.OpenOwner(t.Context(), cfg.Lifecycle, cfg.EvidenceDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	s, err := o.Status()
	if err != nil || s.Confirmed != 0 {
		t.Fatal("confirmed opening after prior revocation", s, err)
	}
	pending, err := o.Staged()
	if err != nil || len(pending) != 2 || pending[0].Kind != usage.WorkloadStart || pending[1].Kind != usage.WorkloadStop {
		t.Fatal("missing disputed evidence", err)
	}
}

func TestStopCheckpointBeforeFirstEnqueue(t *testing.T) {
	cfg, p := concurrentOwner(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	o, err := producer.OpenOwner(ctx, cfg.Lifecycle, cfg.EvidenceDir, blockedHistory{p: p})
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	base := producer.Confirmation{WorkerID: p.WorkerID, BootID: cfg.Lifecycle.BootID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: p.WorkspaceID, WorkloadID: "work", AttemptID: "work-attempt"}
	session := base
	session.SessionID, session.AttemptID = "one", "session-attempt"
	for i, a := range []producer.Confirmation{base, session} {
		a.Kind, a.Sequence = []string{usage.WorkloadStart, usage.SessionStart}[i], int64(i+1)
		a, err = o.Witness(a)
		if err != nil {
			t.Fatal(err)
		}
		if err = o.Confirm(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	// Pause the writer at its first enqueue. No record has reached
	// the historical reader yet. Both observations must be durable.
	w := &worker{ctx: ctx, cancel: cancel, owner: o, sequence: 2, records: make(chan record)}
	monitor := make(chan struct{})
	close(monitor)
	done := make(chan error, 1)
	go func() {
		_, err := w.write(ctx, p, session, usage.SessionStop, nil, &stopPair{base, monitor})
		done <- err
		close(w.records)
	}()
	var pending []producer.Confirmation
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
		pending, err = o.Staged()
		if err != nil || len(pending) != 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for range w.records {
	}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err != nil || len(pending) != 2 || pending[0].Kind != usage.SessionStop || pending[1].Kind != usage.WorkloadStop {
		t.Fatal("incomplete checkpoint before enqueue", len(pending), err)
	}
}
