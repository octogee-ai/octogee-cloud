package sysconfiglease

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSyncLeaseBelongsToOneLiveWriter(t *testing.T) {
	dir := t.TempDir()
	lockPath := SystemConfigSyncLockPath(dir, "")
	acquire := func(want bool) *SyncLease {
		t.Helper()
		lease, err := AcquireSyncLease(SyncLeaseOptions{OpenClawDir: dir, HeartbeatMs: 20, StaleAfterMs: 60_000})
		if err != nil || (lease != nil) != want {
			t.Fatalf("acquired %+v, %v, want a lease: %v", lease, err, want)
		}
		return lease
	}
	owners := func() string {
		t.Helper()
		entries, err := os.ReadDir(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name()
		}
		return strings.Join(names, " ")
	}
	past := time.Now().Add(-time.Hour)

	first := acquire(true)
	owner := filepath.Join(lockPath, first.OwnerToken)
	for range 3 { // a writer renews for as long as it lives, not once
		if err := os.Chtimes(owner, past, past); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			info, err := os.Stat(owner)
			if err != nil {
				t.Fatal(err)
			}
			if info.ModTime().After(past.Add(time.Minute)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("a live writer did not renew its lease")
			}
		}
	}
	acquire(false)
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if err := first.Release(); err == nil {
		t.Error("released a lease twice")
	}

	const crashed = "00000000-0000-4000-8000-000000000001"
	stale := func(extra string) {
		t.Helper()
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{crashed, extra} {
			if name == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(lockPath, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(filepath.Join(lockPath, crashed), past, past); err != nil {
			t.Fatal(err)
		}
	}
	stale("unexpected")
	acquire(false)
	if err := os.RemoveAll(lockPath); err != nil {
		t.Fatal(err)
	}
	stale("")
	expired := acquire(true)
	if got := owners(); got != expired.OwnerToken {
		t.Errorf("the reclaimed lock holds %q", got)
	}

	if err := os.Rename(lockPath, lockPath+".gone"); err != nil {
		t.Fatal(err)
	}
	successor := acquire(true)
	if err := expired.Release(); err == nil || !strings.Contains(err.Error(), "ownership lost") {
		t.Errorf("a late release = %v", err)
	}
	if got := owners(); got != successor.OwnerToken {
		t.Errorf("a late release left %q", got)
	}
	if err := successor.Release(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(lockPath + ".gone"); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("left %v, %v", left, err)
	}
}
