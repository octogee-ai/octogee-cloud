package loops

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

const repeatedTickErrorLogInterval = 5 * time.Minute

type loopErrorLogState struct {
	lastErr      string
	lastLoggedAt time.Time
	suppressed   int
}

type BackgroundLoopRunner struct {
	Logger *servicelogger.Logger

	mu          sync.Mutex
	loops       []BackgroundLoopSpec
	running     map[string]*atomic.Bool
	triggers    map[string]chan struct{}
	errLogMu    sync.Mutex
	errLogState map[string]loopErrorLogState
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

func NewBackgroundLoopRunner(logger *servicelogger.Logger) *BackgroundLoopRunner {
	return &BackgroundLoopRunner{
		Logger:      logger,
		running:     map[string]*atomic.Bool{},
		triggers:    map[string]chan struct{}{},
		errLogState: map[string]loopErrorLogState{},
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
	r.triggers[spec.Name] = make(chan struct{}, 1)
	return nil
}

func (r *BackgroundLoopRunner) Trigger(name string) {
	r.mu.Lock()
	ch := r.triggers[name]
	r.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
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
	if tickErr == nil {
		if prevErr, prevSuppressed := r.resetErrorLogState(name); prevSuppressed > 0 && r.Logger != nil {
			r.Logger.Info("background loop error streak ended", servicelogger.Fields{
				"loop":              name,
				"previousError":     prevErr,
				"suppressedRepeats": prevSuppressed,
			})
		}
		return true, nil
	}
	if r.Logger != nil {
		fields := servicelogger.Fields{"loop": name, "error": tickErr.Error()}
		switch {
		case ctx.Err() != nil && (errors.Is(tickErr, context.Canceled) || errors.Is(tickErr, context.DeadlineExceeded)):
		case IsRetrying(tickErr):
			if prevErr, prevSuppressed := r.resetErrorLogState(name); prevSuppressed > 0 {
				fields["previousError"] = prevErr
				fields["previousSuppressedRepeats"] = prevSuppressed
			}
			r.Logger.Warn("background loop tick will retry", fields)
		default:
			if shouldLog, suppressed, prevErr, prevSuppressed := r.recordTerminalError(name, tickErr.Error(), time.Now()); shouldLog {
				if suppressed > 0 {
					fields["suppressedRepeats"] = suppressed
				}
				if prevSuppressed > 0 {
					fields["previousError"] = prevErr
					fields["previousSuppressedRepeats"] = prevSuppressed
				}
				r.Logger.Error("background loop tick failed", fields)
			}
		}
	}
	return true, tickErr
}

func (r *BackgroundLoopRunner) resetErrorLogState(name string) (prevErr string, prevSuppressed int) {
	r.errLogMu.Lock()
	st, ok := r.errLogState[name]
	delete(r.errLogState, name)
	r.errLogMu.Unlock()
	if !ok {
		return "", 0
	}
	return st.lastErr, st.suppressed
}

func (r *BackgroundLoopRunner) recordTerminalError(name, errMsg string, now time.Time) (shouldLog bool, suppressed int, prevErr string, prevSuppressed int) {
	r.errLogMu.Lock()
	defer r.errLogMu.Unlock()
	if r.errLogState == nil {
		r.errLogState = map[string]loopErrorLogState{}
	}
	st, ok := r.errLogState[name]
	if !ok {
		r.errLogState[name] = loopErrorLogState{lastErr: errMsg, lastLoggedAt: now}
		return true, 0, "", 0
	}
	if st.lastErr != errMsg {
		prevErr, prevSuppressed = st.lastErr, st.suppressed
		r.errLogState[name] = loopErrorLogState{lastErr: errMsg, lastLoggedAt: now}
		return true, 0, prevErr, prevSuppressed
	}
	if now.Sub(st.lastLoggedAt) < repeatedTickErrorLogInterval {
		st.suppressed++
		r.errLogState[name] = st
		return false, 0, "", 0
	}
	suppressed = st.suppressed
	r.errLogState[name] = loopErrorLogState{lastErr: errMsg, lastLoggedAt: now}
	return true, suppressed, "", 0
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
	triggers := make([]<-chan struct{}, len(specs))
	for i, spec := range specs {
		triggers[i] = r.triggers[spec.Name]
	}
	r.mu.Unlock()

	for i, spec := range specs {
		r.wg.Add(1)
		go func(s BackgroundLoopSpec, trigger <-chan struct{}) {
			defer r.wg.Done()
			ticker := time.NewTicker(s.Interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_, _ = r.RunOnce(ctx, s.Name)
				case <-trigger:
					_, _ = r.RunOnce(ctx, s.Name)
				}
			}
		}(spec, triggers[i])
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

type retryingError struct{ err error }

func (e retryingError) Error() string { return e.err.Error() }
func (e retryingError) Unwrap() error { return e.err }

func Retrying(err error) error {
	if err == nil {
		return nil
	}
	return retryingError{err}
}

func IsRetrying(err error) bool {
	switch e := err.(type) {
	case retryingError:
		return true
	case interface{ Unwrap() []error }:
		errs := e.Unwrap()
		return len(errs) > 0 && !slices.ContainsFunc(errs, func(err error) bool { return !IsRetrying(err) })
	case interface{ Unwrap() error }:
		return IsRetrying(e.Unwrap())
	}
	return false
}
