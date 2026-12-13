package worker

import (
	"context"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
)

const (
	DefaultAttemptConcurrency = 4
	pruneInterval             = 10 * time.Minute
)

type WorkerDependencies struct {
	Attempt  AttemptDependencies
	Notifier *store.ChangeNotifier
	Store    *store.ProvisioningStore
}

type Worker struct {
	deps        WorkerDependencies
	concurrency int
	mu          sync.Mutex
	running     int
	stopped     bool
	cancel      context.CancelFunc
	loopDone    chan struct{}
	wg          sync.WaitGroup
	lastPrune   time.Time
}

func NewWorker(deps WorkerDependencies, concurrency int) *Worker {
	if concurrency <= 0 {
		concurrency = DefaultAttemptConcurrency
	}
	return &Worker{
		deps:        deps,
		concurrency: concurrency,
	}
}

func (w *Worker) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.cancel = cancel
	w.loopDone = make(chan struct{})
	w.mu.Unlock()
	go w.run(ctx)
}

func (w *Worker) activeCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running
}

func (w *Worker) Tick(ctx context.Context) (int, error) {
	avail := w.concurrency - w.activeCount()
	if avail <= 0 {
		return 0, nil
	}
	claims, err := w.deps.Attempt.Queue.Claim(ctx, avail)
	if err != nil {
		return 0, err
	}
	var takeoverUIDs []string
	for _, c := range claims {
		if c.Takeover {
			takeoverUIDs = append(takeoverUIDs, c.UID)
		}
	}
	if len(takeoverUIDs) > 0 {
		w.deps.Attempt.Metrics.LeaseExpiredSeen(int64(len(takeoverUIDs)))
		if w.deps.Attempt.Log != nil {
			w.deps.Attempt.Log.Error("took over expired provisioning leases", map[string]any{
				"count": len(takeoverUIDs),
				"uids":  takeoverUIDs,
			})
		}
	}

	for _, claim := range claims {
		w.mu.Lock()
		w.running++
		cur := w.running
		w.mu.Unlock()
		w.deps.Attempt.Metrics.SetLeasesHeld(int64(cur))

		w.wg.Add(1)
		go func(c Claim) {
			defer w.wg.Done()
			defer func() {
				w.mu.Lock()
				w.running--
				remaining := w.running
				w.mu.Unlock()
				w.deps.Attempt.Metrics.SetLeasesHeld(int64(remaining))
				w.deps.Notifier.WakeAll(c.UID)
			}()
			if _, err := RunAttempt(w.deps.Attempt, c); err != nil {
				if w.deps.Attempt.Log != nil {
					w.deps.Attempt.Log.Error("provisioning attempt crashed", map[string]any{
						"uid":   c.UID,
						"error": err.Error(),
					})
				}
			}
		}(claim)
	}

	pruneWindow := w.deps.Store.ChangeRetention() / 2
	if pruneInterval < pruneWindow {
		pruneWindow = pruneInterval
	}
	if w.lastPrune.IsZero() || time.Since(w.lastPrune) > pruneWindow {
		w.lastPrune = time.Now()
		pruned, err := w.deps.Store.PruneChangeLog(ctx)
		if err != nil {
			return len(claims), err
		}
		if pruned > 0 && w.deps.Attempt.Log != nil {
			w.deps.Attempt.Log.Info("pruned the change log", map[string]any{"pruned": pruned})
		}
	}
	return len(claims), nil
}

func (w *Worker) run(ctx context.Context) {
	defer close(w.loopDone)
	for {
		w.mu.Lock()
		stopped := w.stopped
		w.mu.Unlock()
		if stopped || ctx.Err() != nil {
			return
		}
		epoch := w.deps.Notifier.Epoch()
		claimed := 0
		if w.activeCount() < w.concurrency {
			var err error
			claimed, err = w.Tick(ctx)
			if err != nil && ctx.Err() == nil && w.deps.Attempt.Log != nil {
				w.deps.Attempt.Log.Error("claiming provisioning work failed", map[string]any{"error": err.Error()})
			}
		}
		if claimed > 0 && w.activeCount() < w.concurrency {
			continue
		}
		w.deps.Notifier.WaitSince(ctx, epoch, -1, "")
	}
}

func (w *Worker) Stop() {
	w.mu.Lock()
	w.stopped = true
	cancel := w.cancel
	loopDone := w.loopDone
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if loopDone != nil {
		<-loopDone
	}
	w.wg.Wait()
}
