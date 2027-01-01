package gatewayboot

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

func TestInProcessBootSpawnDispatchesWithoutShellingOut(t *testing.T) {
	var gotArgs []string
	var gotEnvVal string
	called := false

	spawn := NewBootSpawnWithInProcess(map[string]InProcessCommandFunc{
		"user-identity": func(ctx context.Context, args []string, env map[string]string, stdout io.Writer) int {
			called = true
			gotArgs = append([]string(nil), args...)
			gotEnvVal = env["GATEWAY_ID"]
			_, _ = fmt.Fprintln(stdout, "alice")
			return 0
		},
		"failing-step": func(ctx context.Context, args []string, env map[string]string, stdout io.Writer) int {
			return 72
		},
		"slow-step": func(ctx context.Context, args []string, env map[string]string, stdout io.Writer) int {
			<-ctx.Done()
			return 1
		},
	})

	// Deliberately pass a non-existent bundled-entrypoint-runner.sh path to prove
	// no subprocess (/bin/sh) is spawned for supported in-process commands.
	nonExistentRunner := filepath.Join(t.TempDir(), "does-not-exist", "bundled-entrypoint-runner.sh")

	res, err := spawn.Run(nonExistentRunner, []string{BootEntrypoints.UserIdentity, "--flag", "v"}, SpawnRunOptions{
		Env:           map[string]string{"GATEWAY_ID": "gw-fast-1"},
		CaptureStdout: true,
		Ctx:           context.Background(),
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !called {
		t.Fatal("expected in-process handler to be invoked")
	}
	if res.Status != 0 || res.Stdout != "alice\n" {
		t.Fatalf("unexpected result: status=%d stdout=%q", res.Status, res.Stdout)
	}
	if gotEnvVal != "gw-fast-1" || len(gotArgs) != 2 || gotArgs[0] != "--flag" || gotArgs[1] != "v" {
		t.Fatalf("unexpected env/args: env=%q args=%v", gotEnvVal, gotArgs)
	}

	failRes, err := spawn.Run(nonExistentRunner, []string{"/octogee/scripts/entrypoints/failing-step.ts"}, SpawnRunOptions{
		Ctx: context.Background(),
	})
	if err != nil || failRes.Status != 72 {
		t.Fatalf("expected status 72, got status=%d err=%v", failRes.Status, err)
	}

	timeoutRes, err := spawn.Run(nonExistentRunner, []string{"/octogee/scripts/entrypoints/slow-step.ts"}, SpawnRunOptions{
		Timeout: 25 * time.Millisecond,
		Ctx:     context.Background(),
	})
	if err != nil || !timeoutRes.TimedOut || timeoutRes.Status != 124 {
		t.Fatalf("expected timeout status 124, got %+v err=%v", timeoutRes, err)
	}
}

func TestDefaultBootSpawnExecutesRealSubcommandInProcess(t *testing.T) {
	openclawDir := t.TempDir()
	nowMs := time.Now().UnixMilli()
	if _, err := identity.WriteUserClaim(openclawDir, identity.UserClaimRecord{
		SchemaVersion: 1,
		GatewayID:     "gw-inproc",
		OwnerUID:      "uid-1",
		BuilderSlug:   "alice",
		ClaimedAt:     nowMs,
	}); err != nil {
		t.Fatalf("WriteUserClaim: %v", err)
	}

	spawn := NewDefaultBootSpawn()
	nonExistentRunner := filepath.Join(t.TempDir(), "missing", "bundled-entrypoint-runner.sh")
	res, err := spawn.Run(nonExistentRunner, []string{BootEntrypoints.UserClaim, "mark-overlay-applied"}, SpawnRunOptions{
		Env: map[string]string{
			"OPENCLAW_DIR": openclawDir,
			"GATEWAY_ID":   "gw-inproc",
		},
		Ctx: context.Background(),
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.Status != 0 {
		t.Fatalf("expected status 0 from in-process user-claim, got %d", res.Status)
	}
	claim, err := identity.ReadUserClaim(openclawDir, "gw-inproc")
	if err != nil || claim == nil || claim.OverlayAppliedAt == nil {
		t.Fatalf("expected overlayAppliedAt to be marked in-process, claim=%+v err=%v", claim, err)
	}
}

func TestDefaultBootSpawnExecutesSqliteJournalsInProcess(t *testing.T) {
	openclawDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(openclawDir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	spawn := NewDefaultBootSpawn()
	nonExistentRunner := filepath.Join(t.TempDir(), "missing", "bundled-entrypoint-runner.sh")
	res, err := spawn.Run(nonExistentRunner, []string{BootEntrypoints.PrepareOpenclawSqliteJournals}, SpawnRunOptions{
		Env: map[string]string{"OPENCLAW_DIR": openclawDir},
		Ctx: context.Background(),
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("expected in-process prepare-openclaw-sqlite-journals status 0, got %+v err=%v", res, err)
	}
}

func TestInProcessBootSpawnTimeoutStdoutIsRaceFree(t *testing.T) {
	doneWriter := make(chan struct{})
	spawn := NewBootSpawnWithInProcess(map[string]InProcessCommandFunc{
		"chatty-slow": func(ctx context.Context, _ []string, _ map[string]string, stdout io.Writer) int {
			defer close(doneWriter)
			for i := 0; i < 200; i++ {
				_, _ = fmt.Fprintf(stdout, "line-%d\n", i)
				if i == 10 {
					time.Sleep(30 * time.Millisecond)
				}
			}
			return 0
		},
	})

	runner := filepath.Join(t.TempDir(), "missing", "bundled-entrypoint-runner.sh")
	res, err := spawn.Run(runner, []string{"/octogee/scripts/entrypoints/chatty-slow.ts"}, SpawnRunOptions{
		CaptureStdout: true,
		Timeout:       10 * time.Millisecond,
		Ctx:           context.Background(),
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !res.TimedOut || res.Status != 124 {
		t.Fatalf("expected timeout status 124, got %+v", res)
	}
	<-doneWriter
}
