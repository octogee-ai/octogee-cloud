package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

func TestBoundedFinalCleanup(t *testing.T) {
	if mode := os.Getenv("OPENSHELL_TEST_STUCK_CLEANUP"); mode != "" {
		if mode == "database" {
			db, err := pgxpool.New(t.Context(), os.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
			requireOK(t, err)
			held, err := db.Acquire(t.Context())
			requireOK(t, err)
			defer held.Release()
			server := new(http.Server)
			closePool := guardPoolClose(server, db, 150*time.Millisecond)
			requireOK(t, server.Shutdown(t.Context()))
			closePool()
			os.Exit(3)
		}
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
	for _, mode := range []string{"handler", "queue", "database"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "database" && os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
				t.Skip("requires isolated PostgreSQL")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			exe, err := os.Executable()
			requireOK(t, err)
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestBoundedFinalCleanup$")
			cmd.Env = append(os.Environ(), "OPENSHELL_TEST_STUCK_CLEANUP="+mode)
			out, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exited) || exited.ExitCode() != 1 || string(out) != "TEST shutdown timed out\n" {
				t.Fatalf("stuck %s: %v %s", mode, err, out)
			}
		})
	}
}
