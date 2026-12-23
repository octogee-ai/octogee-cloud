package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

func TestBoundedFinalCleanup(t *testing.T) {
	if mode := os.Getenv("OPENSHELL_TEST_STUCK_CLEANUP"); mode != "" {
		var handlers sync.RWMutex
		stopped := make(chan struct{})
		if mode == "handler" {
			handlers.RLock()
			close(stopped)
		}
		defer forceExitAfter(150 * time.Millisecond)()
		awaitCleanup(&handlers, stopped)
		os.Exit(3)
	}
	for _, mode := range []string{"handler", "queue"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			exe, err := os.Executable()
			requireOK(t, err)
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestBoundedFinalCleanup$")
			cmd.Env = append(os.Environ(), "OPENSHELL_TEST_STUCK_CLEANUP="+mode)
			out, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exited) || exited.ExitCode() != 1 {
				t.Fatalf("stuck %s: %v %s", mode, err, out)
			}
		})
	}
}
