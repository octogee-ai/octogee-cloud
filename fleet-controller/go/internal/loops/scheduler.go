package loops

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

type BackgroundLoopSpec struct {
	Name     string
	Interval time.Duration
	Tick     func(ctx context.Context) error
}

type BackgroundLoopRunner struct {
	Logger *servicelogger.Logger

	mu      sync.Mutex
	loops   []BackgroundLoopSpec
	running map[string]*atomic.Bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func NewBackgroundLoopRunner(logger *servicelogger.Logger) *BackgroundLoopRunner {
	return &BackgroundLoopRunner{
		Logger:  logger,
		running: map[string]*atomic.Bool{},
	}
}

func (r *BackgroundLoopRunner) Register(spec BackgroundLoopSpec) error {
	if spec.Name == "" || spec.Tick == nil {
		return errors.New("background loop requires non-empty name and tick function")
	}
	if spec.Interval <= 0 {
		spec.Interval = 5 * time.Second
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.running[spec.Name]; exists {
		return fmt.Errorf("background loop %q already registered", spec.Name)
	}
	r.loops = append(r.loops, spec)
	r.running[spec.Name] = &atomic.Bool{}
	return nil
}

func (r *BackgroundLoopRunner) RunOnce(ctx context.Context, name string) (ran bool, err error) {
	r.mu.Lock()
	var target *BackgroundLoopSpec
	var flag *atomic.Bool
	for i := range r.loops {
		if r.loops[i].Name == name {
			target = &r.loops[i]
			flag = r.running[name]
			break
		}
	}
	r.mu.Unlock()
	if target == nil || flag == nil {
		return false, fmt.Errorf("unknown background loop %q", name)
	}
	if !flag.CompareAndSwap(false, true) {
		return false, nil
	}
	defer flag.Store(false)

	var tickErr error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				tickErr = fmt.Errorf("background loop %s panicked: %v", name, rec)
			}
		}()
		tickErr = target.Tick(ctx)
	}()
	if tickErr != nil && r.Logger != nil {
		r.Logger.Error("background loop tick failed", servicelogger.Fields{"loop": name, "error": tickErr.Error()})
	}
	return true, tickErr
}

func (r *BackgroundLoopRunner) Start(parent context.Context) error {
	r.mu.Lock()
	if r.cancel != nil {
		r.mu.Unlock()
		return errors.New("background loop runner already started")
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	specs := make([]BackgroundLoopSpec, len(r.loops))
	copy(specs, r.loops)
	r.mu.Unlock()

	for _, spec := range specs {
		r.wg.Add(1)
		go func(s BackgroundLoopSpec) {
			defer r.wg.Done()
			ticker := time.NewTicker(s.Interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_, _ = r.RunOnce(ctx, s.Name)
				}
			}
		}(spec)
	}
	return nil
}

func (r *BackgroundLoopRunner) Stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}
