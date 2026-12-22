//go:build amd64 || arm64

package openshellworker

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A goroutine that exits while locked retires its OS thread. Keep an actual
// CLI call blocked across repeated retirements on a single scheduler P.
func TestProviderSurvivesThreadRetirement(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	c := processClient(t)
	dir := c.config.ClientTLSDir
	c.config.Binary = filepath.Join(dir, "provider")
	script := `#!/bin/sh
cd "$XDG_CONFIG_HOME" || exit 1
echo started > ready
while [ ! -f finish ]; do :; done
echo complete
`
	if err := os.WriteFile(c.config.Binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		raw, err := c.command(t.Context(), "workspace", "list")
		if err == nil && string(raw) != "complete\n" {
			err = errCLI
		}
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("provider never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for range 32 {
		retired := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			close(retired)
		}()
		<-retired
	}
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal("provider stopped while controller remained healthy", err)
	}
}

// The caller must still die with its controller after a rejected change.
func checkProviderRestrictions(t *testing.T) {
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, 0, 0, 0, 0); err != unix.EPERM {
		t.Fatalf("parent-death signal was not protected: %v", err)
	}
}
