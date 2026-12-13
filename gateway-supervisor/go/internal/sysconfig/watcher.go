package sysconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type WatchSyncResult struct {
	Committed            bool
	Pushed               bool
	Pending              bool
	ProcessedFingerprint string
	Rejected             bool
	ErrorCode            string
}

type WatcherStatus struct {
	State      State
	Generation int
	LastError  string
	ErrorCode  string
}

type WatchAuditResult struct {
	NeedsSync bool
}

type WatchHandle interface {
	Close() error
}

type WatcherOptions struct {
	ConfigPath       string
	Sync             func() (WatchSyncResult, error)
	Audit            func() (WatchAuditResult, error)
	DebounceMs       *int
	RetryMs          *int
	PollMs           *int
	StartImmediately *bool
	Watch            func(directory string, onChange func()) (WatchHandle, error)
	Log              func(string)
	OnStatusChange   func(WatcherStatus)
}

func SystemConfigFingerprint(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "missing"
		}
		return "missing"
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func systemConfigFingerprintStrict(configPath string) (string, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "missing", nil
		}
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

type SystemConfigWatcher struct {
	mu                       sync.Mutex
	configPath               string
	syncFn                   func() (WatchSyncResult, error)
	auditFn                  func() (WatchAuditResult, error)
	debounceDuration         time.Duration
	retryDuration            time.Duration
	pollDuration             time.Duration
	logFn                    func(string)
	onStatusChange           func(WatcherStatus)
	generation               int
	lastProcessedFingerprint string
	state                    State
	lastError                string
	errorCode                string
	pendingPush              bool
	closed                   bool
	running                  bool
	auditRunning             bool
	timer                    *time.Timer
	pollStop                 chan struct{}
	watchHandle              WatchHandle
}

func CreateSystemConfigWatcher(opts WatcherOptions) (*SystemConfigWatcher, error) {
	debounceMs := 2000
	if opts.DebounceMs != nil {
		debounceMs = *opts.DebounceMs
	}
	retryMs := 5000
	if opts.RetryMs != nil {
		retryMs = *opts.RetryMs
	}
	pollMs := 30000
	if opts.PollMs != nil {
		pollMs = *opts.PollMs
	}
	startImmediately := true
	if opts.StartImmediately != nil {
		startImmediately = *opts.StartImmediately
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	initialFP, err := systemConfigFingerprintStrict(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	w := &SystemConfigWatcher{
		configPath:               opts.ConfigPath,
		syncFn:                   opts.Sync,
		auditFn:                  opts.Audit,
		debounceDuration:         time.Duration(debounceMs) * time.Millisecond,
		retryDuration:            time.Duration(retryMs) * time.Millisecond,
		pollDuration:             time.Duration(pollMs) * time.Millisecond,
		logFn:                    logFn,
		onStatusChange:           opts.OnStatusChange,
		lastProcessedFingerprint: initialFP,
		state:                    StateClean,
		pendingPush:              startImmediately,
		pollStop:                 make(chan struct{}),
	}
	watchFn := opts.Watch
	if watchFn == nil {
		watchFn = func(dir string, onChange func()) (WatchHandle, error) {
			return defaultWatchDir(dir, filepath.Base(opts.ConfigPath), onChange)
		}
	}
	handle, err := watchFn(filepath.Dir(opts.ConfigPath), func() {
		w.Notify()
	})
	if err != nil {
		return nil, err
	}
	w.watchHandle = handle
	if pollMs > 0 {
		w.startPollLoop()
	}
	if startImmediately {
		w.Notify()
	}
	return w, nil
}

func (w *SystemConfigWatcher) Status() WatcherStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	return WatcherStatus{
		State:      w.state,
		Generation: w.generation,
		LastError:  w.lastError,
		ErrorCode:  w.errorCode,
	}
}

func (w *SystemConfigWatcher) notifyStatusLocked(next State) {
	w.state = next
	cb := w.onStatusChange
	st := WatcherStatus{
		State:      w.state,
		Generation: w.generation,
		LastError:  w.lastError,
		ErrorCode:  w.errorCode,
	}
	if cb != nil {
		w.mu.Unlock()
		cb(st)
		w.mu.Lock()
	}
}

func (w *SystemConfigWatcher) scheduleLocked(delay time.Duration) {
	if w.closed || w.running {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	genTimer := delay
	if genTimer < 0 {
		genTimer = 0
	}
	var self *time.Timer
	self = time.AfterFunc(genTimer, func() {
		w.mu.Lock()
		if w.timer != self || w.closed {
			w.mu.Unlock()
			return
		}
		w.timer = nil
		w.mu.Unlock()
		w.Flush()
	})
	w.timer = self
}

func (w *SystemConfigWatcher) Notify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.generation++
	w.notifyStatusLocked(StateDirty)
	if !w.running {
		w.scheduleLocked(w.debounceDuration)
	}
}

func (w *SystemConfigWatcher) synchronizeLocked(startedFingerprint string) {
	w.notifyStatusLocked(StateSyncing)
	syncFn := w.syncFn
	w.mu.Unlock()
	res, err := syncFn()
	w.mu.Lock()
	if err != nil {
		w.pendingPush = true
		w.lastError = err.Error()
		w.errorCode = "watcher-sync-failed"
		logFn := w.logFn
		msg := fmt.Sprintf("[system_config] watcher sync failed: %s", w.lastError)
		w.mu.Unlock()
		logFn(msg)
		w.mu.Lock()
		return
	}
	processed := res.ProcessedFingerprint
	if processed == "" {
		processed = startedFingerprint
	}
	w.lastProcessedFingerprint = processed
	w.pendingPush = res.Pending || (res.Committed && !res.Pushed)
	if res.Rejected {
		if res.ErrorCode != "" {
			w.lastError = res.ErrorCode
		} else {
			w.lastError = "config-rejected"
		}
	} else {
		w.lastError = ""
	}
	if w.pendingPush || res.Rejected {
		if res.ErrorCode != "" {
			w.errorCode = res.ErrorCode
		} else {
			w.errorCode = "checkpoint-pending"
		}
	} else {
		w.errorCode = ""
	}
}

func (w *SystemConfigWatcher) scheduleRemainingWorkLocked() {
	if w.closed {
		return
	}
	if w.pendingPush {
		w.scheduleLocked(w.retryDuration)
		return
	}
	if SystemConfigFingerprint(w.configPath) != w.lastProcessedFingerprint {
		w.notifyStatusLocked(StateDirty)
		w.scheduleLocked(w.debounceDuration)
	}
}

func (w *SystemConfigWatcher) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.running {
		return
	}
	w.running = true
	defer func() {
		w.running = false
		w.scheduleRemainingWorkLocked()
	}()
	for !w.closed {
		startedFingerprint := SystemConfigFingerprint(w.configPath)
		if !w.pendingPush && startedFingerprint == w.lastProcessedFingerprint {
			next := StateClean
			if w.lastError != "" {
				next = StateError
			}
			w.notifyStatusLocked(next)
			break
		}
		w.synchronizeLocked(startedFingerprint)
		currentFingerprint := SystemConfigFingerprint(w.configPath)
		if currentFingerprint != w.lastProcessedFingerprint {
			w.notifyStatusLocked(StateDirty)
			continue
		}
		next := StateClean
		if w.pendingPush || w.lastError != "" {
			next = StateError
		}
		w.notifyStatusLocked(next)
		break
	}
}

func (w *SystemConfigWatcher) startPollLoop() {
	ticker := time.NewTicker(w.pollDuration)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-w.pollStop:
				return
			case <-ticker.C:
				w.pollOnce()
			}
		}
	}()
}

func (w *SystemConfigWatcher) pollOnce() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if w.pendingPush || SystemConfigFingerprint(w.configPath) != w.lastProcessedFingerprint {
		w.mu.Unlock()
		w.Notify()
		return
	}
	if w.auditFn == nil || w.auditRunning {
		w.mu.Unlock()
		return
	}
	w.auditRunning = true
	auditFn := w.auditFn
	w.mu.Unlock()

	res, err := auditFn()

	w.mu.Lock()
	w.auditRunning = false
	if w.closed {
		w.mu.Unlock()
		return
	}
	if err != nil {
		w.lastError = err.Error()
		w.errorCode = "watcher-audit-failed"
		logFn := w.logFn
		msg := fmt.Sprintf("[system_config] watcher audit failed: %s", w.lastError)
		w.mu.Unlock()
		logFn(msg)
		w.Notify()
		return
	}
	if res.NeedsSync {
		w.pendingPush = true
		w.mu.Unlock()
		w.Notify()
		return
	}
	w.mu.Unlock()
}

func (w *SystemConfigWatcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	close(w.pollStop)
	handle := w.watchHandle
	w.watchHandle = nil
	w.mu.Unlock()
	if handle != nil {
		_ = handle.Close()
	}
}
