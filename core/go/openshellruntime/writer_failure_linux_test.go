package openshellruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestWriterKeepsBothCancellations(t *testing.T) {
	t.Parallel()
	for _, busy := range []bool{true, false} {
		cfg, p := concurrentOwner(t)
		job, withdraw := context.WithCancelCause(t.Context())
		ctx, shutdown := context.WithCancelCause(t.Context())
		a, b := errors.New("request withdrawn"), errors.New("worker halted")
		withdraw(a)
		shutdown(b)
		w := worker{ctx: ctx, tail: make(chan struct{})}
		if !busy {
			close(w.tail)
		}
		// Capture reads the Linux boot clock even before a stamp is issued.
		o, err := producer.OpenOwner(t.Context(), cfg.Lifecycle, cfg.EvidenceDir, completionAuthority{p})
		if err != nil {
			t.Fatal(err)
		}
		w.owner = o
		_, err = w.observe(job, p, producer.Confirmation{}, usage.WorkloadStart, func() error { return nil })
		o.Close()
		if !errors.Is(err, a) || !errors.Is(err, b) || !errors.Is(err, context.Canceled) {
			t.Errorf("writer busy=%t lost cancellation: %v", busy, err)
		}
	}
}

func TestRejectedDispatchCannotHideStorageFailure(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	refused := errors.New("grant revoked")
	ctx, end := context.WithTimeout(t.Context(), 5*time.Second)
	defer end()
	var call, halt error
	err := Run(ctx, cfg, completionAuthority{p}, func(ctx context.Context, r *Runtime) error {
		base := producer.Confirmation{BootID: cfg.Lifecycle.BootID, WorkerID: p.WorkerID, PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, WorkloadID: "job", AttemptID: "first", Epoch: p.Epoch, Realm: p.Realm}
		_, call = r.state.observe(ctx, p, base, usage.WorkloadStart, func() error {
			if err := os.Mkdir(filepath.Join(cfg.EvidenceDir, ".head.new"), 0700); err != nil {
				return err
			}
			return refused
		})
		halt = context.Cause(ctx)
		return call
	})
	if !errors.Is(call, refused) || !errors.Is(err, refused) || halt == nil || !strings.Contains(halt.Error(), "journal unavailable") || !errors.Is(call, halt) {
		t.Fatalf("missing rejection or owner failure: call=%v halt=%v err=%v", call, halt, err)
	}
}
