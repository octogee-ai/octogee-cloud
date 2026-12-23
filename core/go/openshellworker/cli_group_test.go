//go:build darwin || (linux && (amd64 || arm64))

package openshellworker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCancelTerminatesProvider(t *testing.T) {
	assertBlockedProviderStops(t, false, context.Canceled, func(_ int, cancel context.CancelFunc) { cancel() })
}

// Run the package's compiled test binary inside the actual provider sandbox.
// Verify the platform restrictions before announcing an in-flight mutation.
func blockedProvider(t *testing.T, dir string) string {
	t.Helper()
	fifo := filepath.Join(dir, "hold")
	requireOK(t, unix.Mkfifo(fifo, 0600))
	t.Cleanup(func() { releaseProvider(fifo) })
	bin, err := os.Executable()
	requireOK(t, err)
	requireOK(t, os.Symlink(bin, filepath.Join(dir, "probe")))
	script := `#!/bin/sh
cd "$XDG_CONFIG_HOME" || exit 1
if [ -f redirect ]; then exec >/dev/null; fi
exec ./probe -test.run=^TestControllerCrashTerminatesCLI$ blocked-provider
`
	requireOK(t, os.WriteFile(filepath.Join(dir, "provider"), []byte(script), 0700))
	return fifo
}

func runBlockedProvider(t *testing.T) {
	info, err := os.Lstat("hold")
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 || os.Getenv("XDG_CONFIG_HOME") == "" {
		t.Fatal("missing private provider fixture")
	}
	checkProviderRestrictions(t)
	reader, err := os.OpenFile("hold", os.O_RDWR, 0)
	requireOK(t, err)
	defer reader.Close()
	requireOK(t, os.WriteFile("ready", []byte(strconv.Itoa(os.Getppid())), 0600))
	var token [1]byte
	if _, err := reader.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	requireOK(t, os.WriteFile("mutation", nil, 0600))
}

func assertBlockedProviderStops(t *testing.T, redirect bool, want error, interrupt func(int, context.CancelFunc)) {
	t.Helper()
	c := processClient(t)
	dir := c.config.ClientTLSDir
	c.config.Binary = filepath.Join(dir, "provider")
	fifo := blockedProvider(t, dir)
	if redirect {
		requireOK(t, os.WriteFile(filepath.Join(dir, "redirect"), nil, 0600))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.command(ctx, "workspace", "list"); done <- err }()
	for {
		if ready, err := os.ReadFile(filepath.Join(dir, "ready")); err == nil && len(ready) != 0 {
			pid, err := strconv.Atoi(string(ready))
			requireOK(t, err)
			interrupt(pid, cancel)
			break
		}
		select {
		case err := <-done:
			t.Fatal("fixture exited before interruption", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Fatalf("expected %v, got %v", want, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("provider stdout blocked shutdown")
	}
	assertProviderStopped(t, fifo)
	if _, err := os.Stat(filepath.Join(dir, "mutation")); !os.IsNotExist(err) {
		t.Fatal("late provider mutation", err)
	}
}

func releaseProvider(fifo string) {
	writer, err := os.OpenFile(fifo, os.O_WRONLY|unix.O_NONBLOCK, 0)
	if err == nil {
		_, _ = writer.WriteString("finish\n")
		writer.Close()
	}
}

func TestExitedLeaderCannotLeaveProviderHelper(t *testing.T) {
	for _, redirect := range []string{"", ">/dev/null"} {
		t.Run("stdout"+redirect, func(t *testing.T) {
			c := processClient(t)
			dir := c.config.ClientTLSDir
			c.config.Binary = filepath.Join(dir, "early-exit.sh")
			script := `#!/bin/sh
set -eu
cd "$XDG_CONFIG_HOME"
echo attempting > attempt
( sleep 0.3; echo late > mutation ) ` + redirect + ` &
# Darwin can reject fork with EPERM. Never report success unless a
# background child actually exists.
[ -n "${!:-}" ] && kill -0 "$!" || exit 1
echo response
exit 0
`
			requireOK(t, os.WriteFile(c.config.Binary, []byte(script), 0700))
			_, err := c.command(t.Context(), "workspace", "list")
			if _, statErr := os.Stat(filepath.Join(dir, "attempt")); statErr != nil {
				t.Fatal("fixture never attempted the background launch", statErr)
			}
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
	requireOK(t, err)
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
	requireOK(t, os.WriteFile(c.config.Binary, []byte(script), 0700))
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

const crashDirKey = "TEST_OPENSHELL_CRASH_DIR"

// A provider whose controller dies must lose the ability to issue late
// requests. The FIFO reader disappears on process death, even for zombies.
func TestControllerCrashTerminatesCLI(t *testing.T) {
	if len(os.Args) == 3 && os.Args[2] == "blocked-provider" {
		runBlockedProvider(t)
		return
	}
	if dir := os.Getenv(crashDirKey); dir != "" {
		c := processClientAt(t, dir)
		c.config.Binary = filepath.Join(dir, "provider")
		_, _ = c.command(t.Context(), "workspace", "list")
		return
	}
	crashController(t, nil)
}

func crashController(t *testing.T, beforeCrash func(controller, supervisor int)) {
	crashDuring(t, "TestControllerCrashTerminatesCLI", func(pid, supervisor int, _ string) {
		if beforeCrash != nil {
			beforeCrash(pid, supervisor)
		}
	})
}
func crashDuring(t *testing.T, name string, beforeCrash func(int, int, string)) {
	t.Helper()
	dir := t.TempDir()
	fifo := blockedProvider(t, dir)
	bin, err := os.Executable()
	requireOK(t, err)
	proc := exec.Command(bin, "-test.run=^"+name+"$")
	proc.Env = append(os.Environ(), crashDirKey+"="+dir)
	requireOK(t, proc.Start())
	defer func() {
		if proc.ProcessState == nil {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if ready, err := os.ReadFile(filepath.Join(dir, "ready")); err == nil && len(ready) != 0 {
			pid, err := strconv.Atoi(string(ready))
			requireOK(t, err)
			beforeCrash(proc.Process.Pid, pid, dir)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CLI failed to start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	requireOK(t, proc.Process.Kill())
	_ = proc.Wait()
	assertProviderStopped(t, fifo)
	if _, err := os.Stat(filepath.Join(dir, "mutation")); !os.IsNotExist(err) {
		t.Fatal("late provider mutation", err)
	}
}

func assertProviderStopped(t *testing.T, fifo string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		writer, err := os.OpenFile(fifo, os.O_WRONLY|unix.O_NONBLOCK, 0)
		if errors.Is(err, unix.ENXIO) {
			return
		}
		requireOK(t, err)
		if time.Now().After(deadline) {
			_, _ = writer.WriteString("finish\n")
			writer.Close()
			t.Fatal("provider still has a live FIFO reader after shutdown")
		}
		writer.Close()
		time.Sleep(10 * time.Millisecond)
	}
}
