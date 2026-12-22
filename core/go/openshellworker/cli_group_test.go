//go:build darwin || (linux && (amd64 || arm64))

package openshellworker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestCancelTerminatesProvider(t *testing.T) {
	c := processClient(t)
	dir := c.config.ClientTLSDir
	c.config.Binary = filepath.Join(dir, "helper.sh")
	// Exercise cancellation independently of the prohibition on forking.
	script := `#!/bin/sh
cd "$XDG_CONFIG_HOME" || exit 1
echo ready > started
while :; do :; done
`
	if err := os.WriteFile(c.config.Binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.command(ctx, "workspace", "list"); done <- err }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatal("fixture exited before cancellation", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}

}

func TestExitedLeaderCannotLeaveProviderHelper(t *testing.T) {
	for _, redirect := range []string{"", ">/dev/null"} {
		t.Run("stdout"+redirect, func(t *testing.T) {
			c := processClient(t)
			dir := c.config.ClientTLSDir
			c.config.Binary = filepath.Join(dir, "early-exit.sh")
			script := `#!/bin/sh
cd "$XDG_CONFIG_HOME" || exit 1
( sleep 0.3; echo late > mutation ) ` + redirect + ` &
echo response
exit 0
`
			if err := os.WriteFile(c.config.Binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := c.command(t.Context(), "workspace", "list")
			if err == nil {
				t.Error("provider success accepted with a live helper")
			}
			time.Sleep(500 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(dir, "mutation")); !os.IsNotExist(err) {
				t.Fatal("late provider mutation", err)
			}
		})
	}
}

func TestProviderCannotDetach(t *testing.T) {
	c := processClient(t)
	dir := c.config.ClientTLSDir
	python, err := exec.LookPath("python3")
	if errors.Is(err, exec.ErrNotFound) {
		t.Skip("detached-helper fixture requires python3")
	}
	if err != nil {
		t.Fatal(err)
	}
	c.config.Binary = filepath.Join(dir, "detach")
	// Redirect all inherited descriptors before the leader reports success.
	// Process-group cancellation alone cannot reach the new session.
	script := "#!" + python + "\n" + `
import os, time
os.chdir(os.environ["XDG_CONFIG_HOME"])
open("attempt", "w").close()
for fd in range(3):
    os.dup2(os.open(os.devnull, os.O_RDWR), fd)
if os.fork() == 0:
    os.setsid()
    open("ready", "w").close()
    time.sleep(.25)
    open("mutation", "w").close()
    os._exit(0)
while not os.path.exists("ready"):
    time.sleep(.005)
`
	if err := os.WriteFile(c.config.Binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.command(t.Context(), "workspace", "list"); err == nil {
		t.Error("accepted detached helper")
	}
	if _, err := os.Stat(filepath.Join(dir, "attempt")); err != nil {
		t.Fatal("fixture never reached the fork attempt", err)
	}
	time.Sleep(400 * time.Millisecond)
	for _, f := range []string{"ready", "mutation"} {
		if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
			t.Fatalf("child created %s", f)
		}
	}
}
