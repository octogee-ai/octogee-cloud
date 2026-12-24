//go:build unix

package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestBoundedFinalCleanup(t *testing.T) {
	if mode := os.Getenv("OPENSHELL_TEST_STUCK_CLEANUP"); mode != "" {
		if mode == "handshake" {
			TestReportConnectionsLeaveRenewalCapacity(t)
			return
		}
		if mode == "fatal" {
			// Exercise the final log after the forced drain and deferred
			// pool cleanup. The empty pool opens no connections.
			opts, err := databaseConfig("postgresql:///test?host=/unused&sslmode=disable")
			requireOK(t, err)
			db, err := pgxpool.NewWithConfig(t.Context(), opts)
			requireOK(t, err)
			fatal(forcedShutdown(t, true, func(s *http.Server) func() {
				return guardPoolClose(s, db, 25*time.Second)
			}))
			os.Exit(3)
		}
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
	for _, mode := range []string{"handler", "queue", "database", "fatal", "handshake"} {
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
			// Force stderr backpressure. Keep the read end open and
			// never drain it until after the child exits.
			reader, pipe, err := os.Pipe()
			requireOK(t, err)
			defer reader.Close()
			defer pipe.Close()
			fd := int(pipe.Fd())
			requireOK(t, syscall.SetNonblock(fd, true))
			block := make([]byte, 4096)
			for {
				_, err := syscall.Write(fd, block)
				if errors.Is(err, syscall.EAGAIN) {
					if len(block) == 1 {
						break
					}
					block = block[:1]
					continue
				}
				requireOK(t, err)
			}
			requireOK(t, syscall.SetNonblock(fd, false))
			cmd.Stderr = pipe
			out, err := cmd.Output()
			if mode == "handshake" {
				if err != nil {
					t.Fatalf("handshake admission: %v %s", err, out)
				}
				return
			}
			var exited *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exited) || exited.ExitCode() != 124 {
				t.Fatalf("stuck %s: %v %s", mode, err, out)
			}
		})
	}
}
