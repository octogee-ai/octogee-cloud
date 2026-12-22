//go:build unix

package openshellworker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCancelTerminatesProviderHelper(t *testing.T) {
	c := processClient(t)
	dir := c.config.ClientTLSDir
	c.config.Binary = filepath.Join(dir, "helper.sh")
	// Keep the command alive while an inherited helper prepares a late write.
	script := `#!/bin/sh
cd "$XDG_CONFIG_HOME" || exit 1
( echo ready > started; sleep 0.5; echo late > mutation ) &
wait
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
	if err := <-done; err == nil {
		t.Fatal("cancel succeeded as a provider operation")
	}
	// The child holds the command's stdout pipe until it exits or is killed.
	if _, err := os.Stat(filepath.Join(dir, "mutation")); !os.IsNotExist(err) {
		t.Fatal("helper outlived cancellation", err)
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
