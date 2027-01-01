package openshellruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type unavailableHistory struct {
	History
	failure error
}

func TestAcceptedDispatchFencesBothCancellationSources(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"worker", "lease", "expiry"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			ctx, fail := context.WithCancelCause(t.Context())
			defer fail(nil)
			job, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			until := time.Now().Add(time.Minute)
			want := errors.New("dispatch cancelled")
			switch source {
			case "worker":
				fail(want)
			case "lease":
				stop(want)
			case "expiry":
				until = time.Now()
				want = pool.ErrStale
			}
			w := worker{ctx: ctx}
			entered := false
			err := w.execute(job, until, func(context.Context) error { entered = true; return nil })
			if entered || !errors.Is(err, want) {
				t.Fatal("accepted cancelled dispatch", err)
			}
		})
	}
}

func (h unavailableHistory) Placement(context.Context, string, uint64, int64) (pool.Placement, error) {
	return pool.Placement{}, h.failure
}

func TestShutdownKeepsCheckpointAndLookupFailures(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	fault := errors.New("missing controller record")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := Run(ctx, cfg, unavailableHistory{failure: fault}, func(ctx context.Context, r *Runtime) error {
		c := producer.Confirmation{WorkerID: p.WorkerID, Realm: p.Realm, BootID: cfg.Lifecycle.BootID, Epoch: p.Epoch, PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, WorkloadID: "work", AttemptID: "attempt"}
		ack, err := r.state.observe(ctx, p, c, usage.WorkloadStart, func() error { return nil })
		if err != nil {
			return err
		}
		if err = <-ack; !errors.Is(err, fault) {
			return err
		}
		// Block only the deferred close checkpoint in this private directory.
		if err := os.Mkdir(filepath.Join(cfg.EvidenceDir, ".head.new"), 0700); err != nil {
			return err
		}
		return nil
	})
	if !errors.Is(err, fault) || !strings.Contains(err.Error(), "journal unavailable") {
		t.Fatal("missing shutdown failure", err)
	}
}
