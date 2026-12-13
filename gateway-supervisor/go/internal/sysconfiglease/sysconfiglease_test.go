package sysconfiglease

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDisableSystemConfigWatchAndDrain(t *testing.T) {
	dir := t.TempDir()

	gen, err := DisableSystemConfigWatch(context.Background(), dir, "alice", WatchFenceOptions{
		RuntimeProjection: true,
	})
	if err != nil || gen == "" {
		t.Fatalf("DisableSystemConfigWatch = %q, %v", gen, err)
	}

	disabled, err := IsSystemConfigWatchDisabled(dir, "alice")
	if err != nil || !disabled {
		t.Fatalf("IsSystemConfigWatchDisabled(alice) = %v, %v", disabled, err)
	}
	other, err := IsSystemConfigWatchDisabled(dir, "bob")
	if err != nil || other {
		t.Fatalf("IsSystemConfigWatchDisabled(bob) = %v, %v", other, err)
	}
	proj, err := IsSystemConfigRuntimeProjection(dir, "alice")
	if err != nil || !proj {
		t.Fatalf("IsSystemConfigRuntimeProjection = %v, %v", proj, err)
	}
	info, err := os.Stat(SystemConfigWatchDisabledPath(dir))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat fence = %v, mode=%o", err, info.Mode().Perm())
	}

	if _, err := DisableSystemConfigWatch(context.Background(), dir, "bob", WatchFenceOptions{}); err == nil || !strings.Contains(err.Error(), "belongs to alice") {
		t.Fatalf("expected foreign slug rejection, got %v", err)
	}

	gen2, err := DisableSystemConfigWatch(context.Background(), dir, "alice", WatchFenceOptions{})
	if err != nil || gen2 == gen {
		t.Fatalf("expected new generation, got %q vs %q, err=%v", gen2, gen, err)
	}
	proj2, err := IsSystemConfigRuntimeProjection(dir, "alice")
	if err != nil || !proj2 {
		t.Fatalf("expected runtimeProjection preserved, got %v, %v", proj2, err)
	}
}

func TestDisableSystemConfigWatchWaitsForWriterDrain(t *testing.T) {
	dir := t.TempDir()
	writer, err := AcquireSyncLease(SyncLeaseOptions{OpenClawDir: dir})
	if err != nil || writer == nil {
		t.Fatalf("AcquireSyncLease = %v, %v", writer, err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := DisableSystemConfigWatch(context.Background(), dir, "alice", WatchFenceOptions{
			RetryMs:   5,
			TimeoutMs: 2000,
		})
		done <- err
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		ok, _ := IsSystemConfigWatchDisabled(dir, "alice")
		if ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("expected DisableSystemConfigWatch to wait while writer lease held, got %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	if err := writer.Release(); err != nil {
		t.Fatalf("writer release = %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("DisableSystemConfigWatch after drain = %v", err)
	}
}

func TestRecoverStaleStateLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, StateLockName)
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	expired := time.Unix(0, 0)
	if err := os.Chtimes(lockPath, expired, expired); err != nil {
		t.Fatal(err)
	}

	gen, err := DisableSystemConfigWatch(context.Background(), dir, "alice", WatchFenceOptions{
		HeartbeatMs:  1,
		StaleAfterMs: 2,
	})
	if err != nil || gen == "" {
		t.Fatalf("expected stale lock recovery, got %q, %v", gen, err)
	}
}
