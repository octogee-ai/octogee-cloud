package sysconfiglease

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

const (
	DefaultHeartbeatMs  = 5_000
	DefaultStaleAfterMs = 120_000
	DefaultLockName     = "system_config.sync.lock"
	DisabledMarker      = "system_config.watch.disabled"
	StateLockName       = "system_config.watch.state.lock"
	DefaultFenceTimeout = 30_000
	DefaultFenceRetry   = 25
)

var ownerTokenRe = regexp.MustCompile(`^[0-9a-f-]{36}$`)

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

type SyncLeaseOptions struct {
	OpenClawDir  string
	LockName     string
	HeartbeatMs  int64
	StaleAfterMs int64
	Now          func() int64
}

type SyncLease struct {
	OwnerToken string
	lockPath   string
	ownerPath  string
	stopCh     chan struct{}
	doneCh     chan struct{}
	mu         sync.Mutex
	released   bool
	hbErr      error
}

func SystemConfigSyncLockPath(openclawDir, lockName string) string {
	if lockName == "" {
		lockName = DefaultLockName
	}
	return filepath.Join(openclawDir, lockName)
}

func readLockHeartbeatMtimeMs(lockPath string, info os.FileInfo) (int64, bool, error) {
	if !info.IsDir() {
		return info.ModTime().UnixMilli(), true, nil
	}
	entries, err := os.ReadDir(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if len(entries) != 1 || !ownerTokenRe.MatchString(entries[0].Name()) {
		return info.ModTime().UnixMilli(), true, nil
	}
	ownerInfo, err := os.Stat(filepath.Join(lockPath, entries[0].Name()))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return ownerInfo.ModTime().UnixMilli(), true, nil
}

func quarantineExpiredLease(lockPath string, staleAfterMs, nowMs int64) (bool, error) {
	info, err := os.Stat(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	mtimeMs, present, err := readLockHeartbeatMtimeMs(lockPath, info)
	if err != nil {
		return false, err
	}
	if !present {
		return true, nil
	}
	if nowMs-mtimeMs <= staleAfterMs {
		return false, nil
	}
	id, err := newUUIDv4()
	if err != nil {
		return false, err
	}
	quarantinePath := fmt.Sprintf("%s.stale.%s", lockPath, id)
	if err := os.Rename(lockPath, quarantinePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	_ = os.RemoveAll(quarantinePath)
	return true, nil
}

func AcquireSyncLease(opts SyncLeaseOptions) (*SyncLease, error) {
	hbMs := opts.HeartbeatMs
	if hbMs == 0 {
		hbMs = DefaultHeartbeatMs
	}
	staleMs := opts.StaleAfterMs
	if staleMs == 0 {
		staleMs = DefaultStaleAfterMs
	}
	if hbMs <= 0 || staleMs <= hbMs {
		return nil, errors.New("system config lease timing is invalid")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	lockPath := SystemConfigSyncLockPath(opts.OpenClawDir, opts.LockName)
	if err := os.MkdirAll(opts.OpenClawDir, 0o755); err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 3; attempt++ {
		err := os.Mkdir(lockPath, 0o700)
		if err != nil {
			if !errors.Is(err, os.ErrExist) {
				return nil, err
			}
			cleared, qErr := quarantineExpiredLease(lockPath, staleMs, nowFn())
			if qErr != nil {
				return nil, qErr
			}
			if !cleared {
				return nil, nil
			}
			continue
		}

		ownerToken, err := newUUIDv4()
		if err != nil {
			_ = os.RemoveAll(lockPath)
			return nil, err
		}
		ownerPath := filepath.Join(lockPath, ownerToken)
		f, err := os.OpenFile(ownerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			_ = os.RemoveAll(lockPath)
			return nil, err
		}
		if _, wErr := f.WriteString(ownerToken + "\n"); wErr != nil {
			_ = f.Close()
			_ = os.RemoveAll(lockPath)
			return nil, wErr
		}
		if cErr := f.Close(); cErr != nil {
			_ = os.RemoveAll(lockPath)
			return nil, cErr
		}

		lease := &SyncLease{
			OwnerToken: ownerToken,
			lockPath:   lockPath,
			ownerPath:  ownerPath,
			stopCh:     make(chan struct{}),
			doneCh:     make(chan struct{}),
		}
		go lease.runHeartbeat(time.Duration(hbMs) * time.Millisecond)
		return lease, nil
	}
	return nil, nil
}

func (l *SyncLease) runHeartbeat(interval time.Duration) {
	defer close(l.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			if err := os.Chtimes(l.ownerPath, now, now); err != nil {
				l.mu.Lock()
				l.hbErr = err
				l.mu.Unlock()
				return
			}
		}
	}
}

func (l *SyncLease) Release() error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return fmt.Errorf("system config lease %s was already released", l.OwnerToken)
	}
	l.released = true
	l.mu.Unlock()

	close(l.stopCh)
	<-l.doneCh

	l.mu.Lock()
	hbErr := l.hbErr
	l.mu.Unlock()

	var errs []error
	if hbErr != nil {
		errs = append(errs, fmt.Errorf("system config lease %s heartbeat failed: %w", l.OwnerToken, hbErr))
	}
	if _, err := os.Stat(l.ownerPath); errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("system config lease %s ownership lost", l.OwnerToken))
	} else {
		if err := os.Remove(l.ownerPath); err != nil {
			errs = append(errs, fmt.Errorf("system config lease %s release failed: %w", l.OwnerToken, err))
		} else if err := os.Remove(l.lockPath); err != nil {
			errs = append(errs, fmt.Errorf("system config lease %s release failed: %w", l.OwnerToken, err))
		}
	}
	return errors.Join(errs...)
}

type WatchFence struct {
	RuntimeProjection bool   `json:"runtimeProjection,omitempty"`
	Slug              string `json:"slug"`
	Generation        string `json:"generation"`
}

type WatchFenceOptions struct {
	RuntimeProjection bool
	HeartbeatMs       int64
	StaleAfterMs      int64
	TimeoutMs         int64
	RetryMs           int64
}

func SystemConfigWatchDisabledPath(openclawDir string) string {
	return filepath.Join(openclawDir, DisabledMarker)
}

func ReadSystemConfigWatchFence(openclawDir string) (*WatchFence, error) {
	raw, err := os.ReadFile(SystemConfigWatchDisabledPath(openclawDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("system config watcher fence is invalid")
	}
	slug, _ := m["slug"].(string)
	gen, _ := m["generation"].(string)
	if slug == "" || gen == "" {
		return nil, errors.New("system config watcher fence is invalid")
	}
	rtProj, _ := m["runtimeProjection"].(bool)
	return &WatchFence{
		RuntimeProjection: rtProj,
		Slug:              slug,
		Generation:        gen,
	}, nil
}

func IsSystemConfigRuntimeProjection(openclawDir, slug string) (bool, error) {
	fence, err := ReadSystemConfigWatchFence(openclawDir)
	if err != nil || fence == nil {
		return false, err
	}
	return fence.Slug == slug && fence.RuntimeProjection, nil
}

func IsSystemConfigWatchDisabled(openclawDir, slug string) (bool, error) {
	fence, err := ReadSystemConfigWatchFence(openclawDir)
	if err != nil || fence == nil {
		return false, err
	}
	return fence.Slug == slug, nil
}

func acquireStateLock(ctx context.Context, openclawDir string, opts WatchFenceOptions) (*SyncLease, error) {
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		return nil, err
	}
	timeoutMs := opts.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = DefaultFenceTimeout
	}
	retryMs := opts.RetryMs
	if retryMs <= 0 {
		retryMs = DefaultFenceRetry
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		lease, err := AcquireSyncLease(SyncLeaseOptions{
			OpenClawDir:  openclawDir,
			LockName:     StateLockName,
			HeartbeatMs:  opts.HeartbeatMs,
			StaleAfterMs: opts.StaleAfterMs,
		})
		if err != nil {
			return nil, err
		}
		if lease != nil {
			return lease, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("system config watcher state lock timed out after %dms", timeoutMs)
		}
		t := time.NewTimer(time.Duration(retryMs) * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func acknowledgeDrainedWriter(ctx context.Context, openclawDir string, opts WatchFenceOptions) error {
	timeoutMs := opts.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = DefaultFenceTimeout
	}
	retryMs := opts.RetryMs
	if retryMs <= 0 {
		retryMs = DefaultFenceRetry
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		lease, err := AcquireSyncLease(SyncLeaseOptions{
			OpenClawDir: openclawDir,
		})
		if err != nil {
			return err
		}
		if lease != nil {
			return lease.Release()
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("system config watcher fence timed out draining writer after %dms", timeoutMs)
		}
		t := time.NewTimer(time.Duration(retryMs) * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func DisableSystemConfigWatch(ctx context.Context, openclawDir, slug string, opts WatchFenceOptions) (string, error) {
	stateLease, err := acquireStateLock(ctx, openclawDir, opts)
	if err != nil {
		return "", err
	}
	generation, err := func() (string, error) {
		defer func() { _ = stateLease.Release() }()
		current, err := ReadSystemConfigWatchFence(openclawDir)
		if err != nil {
			return "", err
		}
		if current != nil && current.Slug != slug {
			return "", fmt.Errorf("system config watcher fence belongs to %s, not %s", current.Slug, slug)
		}
		gen, err := newUUIDv4()
		if err != nil {
			return "", err
		}
		runtimeProjection := opts.RuntimeProjection || (current != nil && current.RuntimeProjection)
		doc := WatchFence{
			Slug:       slug,
			Generation: gen,
		}
		if runtimeProjection {
			doc.RuntimeProjection = true
		}
		data, err := json.Marshal(doc)
		if err != nil {
			return "", err
		}
		data = append(data, '\n')
		target := SystemConfigWatchDisabledPath(openclawDir)
		if err := atomicfile.WriteFileStrictAtomically(target, data, 0o600); err != nil {
			return "", err
		}
		return gen, nil
	}()
	if err != nil {
		return "", err
	}
	if err := acknowledgeDrainedWriter(ctx, openclawDir, opts); err != nil {
		return "", err
	}
	return generation, nil
}

// EnableSystemConfigWatch releases only the projection the activation
// observed. A later migration can install a new fence while RPCs are in flight.
func EnableSystemConfigWatch(ctx context.Context, root, slug string, expected *WatchFence) error {
	lease, err := acquireStateLock(ctx, root, WatchFenceOptions{})
	if err != nil {
		return err
	}
	defer lease.Release()
	current, err := ReadSystemConfigWatchFence(root)
	if err != nil {
		return err
	}
	if current == nil {
		return nil
	}
	if expected == nil || current.Slug != slug || *current != *expected {
		return errors.New("system config watcher fence changed")
	}
	return os.Remove(SystemConfigWatchDisabledPath(root))
}
