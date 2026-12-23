package openshellworker

import (
	"context"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDarwinQualificationRoutesOnly(t *testing.T) {
	for _, endpoint := range []string{
		"https://10.128.0.44:17670",
		"https://127.0.0.1:17670",
		"https://worker.invalid:17671",
		"https://worker.invalid.example:17670",
	} {
		args := []string{"--gateway", "openshell", "--gateway-endpoint", endpoint, "workspace", "list"}
		if isolatedCLI(t.Context(), cfg.Binary, args) != nil {
			t.Fatalf("accepted non-qualification endpoint %s", endpoint)
		}
	}
	c := processClient(t)
	c.config.Endpoint = "https://127.0.0.1:36547"
	c.config.Binary = filepath.Join(c.config.ClientTLSDir, "local-fixture")
	requireOK(t, os.WriteFile(c.config.Binary, []byte("#!/bin/sh\necho \"$4\"\n"), 0700))
	if got, err := c.command(t.Context(), "workspace", "list"); err != nil || string(got) != c.config.Endpoint+"\n" {
		t.Fatal("local qualification unavailable", err)
	}
}

// Both the cancellation and controller-crash tests block in the sandbox
// with stdout open only after verifying that these operations were refused.
func checkProviderRestrictions(t *testing.T) {
	if _, err := unix.Setsid(); err != unix.EPERM {
		t.Fatalf("session change was not denied: %v", err)
	}
	if err := unix.Setpgid(0, 0); err != unix.EPERM {
		t.Fatalf("group change was not denied: %v", err)
	}
	parent := os.Getppid()
	if parent <= 1 {
		t.Fatal("missing supervisor")
	}
	if err := unix.Kill(parent, unix.SIGSTOP); err != unix.EPERM {
		if err == nil {
			_ = unix.Kill(parent, unix.SIGCONT)
		}
		t.Fatalf("supervisor suspension was not denied: %v", err)
	}
}

func signalSupervisor(t *testing.T, controller, pid int, sig unix.Signal) {
	t.Helper()
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(proc.Eproc.Ppid) <= 1 || proc.Eproc.Ppid != proc.Eproc.Pgid {
		t.Fatal("expected a private supervisor", err)
	}
	owner, err := unix.SysctlKinfoProc("kern.proc.pid", int(proc.Eproc.Ppid))
	if err != nil || int(owner.Eproc.Ppid) != controller || owner.Eproc.Pgid != proc.Eproc.Pgid {
		t.Fatal("expected our controller's private guard", err)
	}
	requireOK(t, unix.Kill(pid, sig))
	if sig == unix.SIGSTOP {
		// If the test fails, allow our stopped supervisor to finish cleanup.
		const stopped = 4 // SSTOP in Darwin sys/proc.h
		t.Cleanup(func() {
			if current, err := unix.SysctlKinfoProc("kern.proc.pid", pid); err == nil &&
				current.Proc.P_starttime == proc.Proc.P_starttime && current.Proc.P_stat == stopped {
				_ = unix.Kill(pid, unix.SIGCONT)
			}
		})
		deadline := time.Now().Add(time.Second)
		for {
			current, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
			if err != nil || time.Now().After(deadline) {
				t.Fatal("supervisor failed to stop", err)
			}
			if current.Proc.P_stat == stopped {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// Simulate a stalled supervisor from the controller side. The sandboxed
// provider itself must have no permission to suspend other processes.
func TestCancelSuspendedSupervisorTerminatesProvider(t *testing.T) {
	assertBlockedProviderStops(t, false, context.Canceled, func(pid int, cancel context.CancelFunc) {
		signalSupervisor(t, os.Getpid(), pid, unix.SIGSTOP)
		cancel()
	})
}

func TestSupervisorCrashWithProviderHoldingStdout(t *testing.T) {
	assertBlockedProviderStops(t, false, errCLI, func(pid int, _ context.CancelFunc) {
		signalSupervisor(t, os.Getpid(), pid, unix.SIGKILL)
	})
}

// Redirected stdout reaches EOF when the supervisor dies, even with a live
// provider. No cancellation deadline should be needed to remove that reader.
func TestSupervisorCrashTerminatesRedirectedProvider(t *testing.T) {
	assertBlockedProviderStops(t, true, errCLI, func(pid int, _ context.CancelFunc) {
		signalSupervisor(t, os.Getpid(), pid, unix.SIGKILL)
	})
}

func TestControllerCrashWhileSupervisorSuspended(t *testing.T) {
	crashController(t, func(controller, pid int) {
		signalSupervisor(t, controller, pid, unix.SIGSTOP)
	})
}

func TestFailedGroupSignal(t *testing.T) {
	dir := t.TempDir()
	fifo := blockedProvider(t, dir)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := isolatedCLI(ctx, filepath.Join(dir, "provider"), []string{"--gateway", "openshell", "--gateway-endpoint", "https://worker.invalid:17670", "workspace", "list"})
	cmd.Env = []string{"XDG_CONFIG_HOME=" + dir}
	cmd.Stdout = io.Discard
	done := make(chan error, 1)
	go func() { done <- supervise(ctx, cmd, func(int, syscall.Signal) error { return syscall.EPERM }) }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled guard")
	}
	assertProviderStopped(t, fifo)
}

func TestCrashDuringCancellation(t *testing.T) {
	if dir := os.Getenv(crashDirKey); dir != "" {
		ctx, stop := signal.NotifyContext(t.Context(), unix.SIGUSR1)
		defer stop()
		cmd := isolatedCLI(ctx, filepath.Join(dir, "provider"), []string{"--gateway", "openshell", "--gateway-endpoint", "https://worker.invalid:17670", "workspace", "list"})
		cmd.Env = []string{"XDG_CONFIG_HOME=" + dir}
		cmd.Stdout = io.Discard
		_ = supervise(ctx, cmd, func(int, syscall.Signal) error {
			_ = os.WriteFile(filepath.Join(dir, "canceling"), nil, 0600)
			select {}
		})
		return
	}
	crashDuring(t, "TestCrashDuringCancellation", func(controller, pid int, dir string) {
		signalSupervisor(t, controller, pid, unix.SIGSTOP)
		requireOK(t, unix.Kill(controller, unix.SIGUSR1))
		for until := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, "canceling")); err == nil {
				return
			}
			if time.Now().After(until) {
				t.Fatal("cancellation did not start")
			}
		}
	})
}
