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

type blockedHistory struct {
	History
	p               pool.Placement
	lookup, release chan struct{}
}

func (h blockedHistory) Placement(ctx context.Context, id string, _ uint64, _ int64) (pool.Placement, error) {
	if id == h.p.PlacementID {
		return h.p, nil
	}
	// Historical reads are serialized. A retry after timeout must
	// not signal the same waiting dispatcher twice.
	select {
	case <-h.lookup:
	default:
		close(h.lookup)
	}
	select {
	case <-ctx.Done():
		return pool.Placement{}, ctx.Err()
	case <-h.release:
		return pool.Placement{}, pool.ErrStale
	}
}

func concurrentOwner(t *testing.T) (Config, pool.Placement) {
	t.Helper()
	if !producer.ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires non-root owner")
	}
	dir, err := os.MkdirTemp("", "overlap-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	for _, name := range []string{"owner", "source", "stream"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Realm: "node", MaxConcurrent: 2, EvidenceDir: filepath.Join(dir, "owner"),
		Lifecycle: producer.LifecycleConfig{Enabled: true, WorkerID: "node", BootID: strings.TrimSpace(string(raw)), MeterUID: 65532, Socket: filepath.Join(dir, "stream", "meter"), JournalDir: filepath.Join(dir, "source")}}
	if os.Geteuid() == 65532 {
		cfg.Lifecycle.MeterUID = 59244
	}
	p := pool.Placement{WorkerID: "node", Realm: cfg.Realm, TenantID: "tenant", BuilderID: "builder", PlacementID: "first", Epoch: 1, WorkspaceID: "workspace", Phase: "active", ConfirmedAt: time.Now().Add(-time.Second), ExpiresAt: time.Now().Add(time.Minute)}
	return cfg, p
}

type slowRead struct{ blockedHistory }

func (h slowRead) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	select {
	case <-time.After(2350 * time.Millisecond):
		return h.p, nil
	case <-ctx.Done():
		return pool.Placement{}, ctx.Err()
	}
}

func TestHistoryBudgetAfterWriterWait(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	h := slowRead{blockedHistory{p: p}}
	ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
	defer end()
	declined := errors.New("declined")
	err := Run(ctx, cfg, h, func(ctx context.Context, r *Runtime) error {
		w := r.state
		o := w.owner
		start, err := o.WitnessForStage(producer.Confirmation{WorkerID: p.WorkerID, Realm: p.Realm, BootID: cfg.Lifecycle.BootID, Epoch: p.Epoch, PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, WorkloadID: "work", AttemptID: "attempt", Sequence: 1, Kind: usage.WorkloadStart})
		if err != nil {
			return err
		}
		if err = o.Stage(start); err != nil {
			return err
		}
		session := start
		session.Sequence, session.MonotonicMS, session.UnixMS, session.SessionID, session.AttemptID, session.Kind = 2, 0, 0, "session", "next", usage.SessionStart
		session, err = o.WitnessForStage(session)
		if err != nil {
			return err
		}
		ack := make(chan error, 1)
		rejected, failure := o.StageDispatch(session, func() error {
			w.records <- record{p, start, ack}
			select {
			case <-time.After(2850 * time.Millisecond):
				return declined
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func(producer.Confirmation) error { return nil })
		if failure != nil || rejected != declined {
			return errors.New("unexpected dispatch outcome")
		}
		return <-ack
	})
	if err != nil {
		t.Fatal("writer wait consumed placement query budget", err)
	}
}

func TestFailureFencesConcurrentDispatch(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	h := blockedHistory{p: p, lookup: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	refused := false
	err := Run(ctx, cfg, h, func(ctx context.Context, r *Runtime) error {
		w := r.state
		c := producer.Confirmation{WorkerID: p.WorkerID, Realm: p.Realm, BootID: cfg.Lifecycle.BootID, Epoch: p.Epoch, PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, WorkloadID: "work", AttemptID: "attempt"}
		start, err := w.observe(ctx, p, c, usage.WorkloadStart, func() error { return nil })
		if err != nil {
			return err
		}
		if err = <-start; err != nil {
			return err
		}
		other, second := p, c
		other.PlacementID, second.PlacementID = "second", "second"
		other.WorkspaceID, second.WorkspaceID = "different", "different"
		if _, err = w.observe(ctx, other, second, usage.WorkloadStart, func() error { return nil }); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.lookup:
		}
		c.SessionID, c.AttemptID = "session", "dispatch"
		_, err = w.observe(context.WithoutCancel(ctx), p, c, usage.SessionStart, func() error {
			close(h.release)
			select {
			case <-ctx.Done():
				// The provider still approves. Worker cancellation must win.
				return nil
			case <-time.After(time.Second):
				return nil
			}
		})
		pending, readErr := w.owner.Staged()
		refused = errors.Is(err, pool.ErrStale) && readErr == nil && len(pending) == 1 && pending[0].PlacementID == second.PlacementID
		return err
	})
	if !refused || !errors.Is(err, pool.ErrStale) {
		t.Fatal("failed lookup did not fence concurrent dispatch", refused, err)
	}
}
