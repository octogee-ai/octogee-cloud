package openshellworker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
	if err := os.WriteFile(c.config.Binary, []byte("#!/bin/sh\necho \"$4\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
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

func signalSupervisor(t *testing.T, pid int, sig unix.Signal) {
	t.Helper()
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(proc.Eproc.Ppid) != os.Getpid() || int(proc.Eproc.Pgid) != pid {
		t.Fatal("expected our private supervisor", err)
	}
	if err := unix.Kill(pid, sig); err != nil {
		t.Fatal(err)
	}
}

// Simulate a stalled supervisor from the controller side. The sandboxed
// provider itself must have no permission to suspend other processes.
func TestCancelSuspendedSupervisorTerminatesProvider(t *testing.T) {
	assertBlockedProviderStops(t, false, context.Canceled, func(pid int, cancel context.CancelFunc) {
		signalSupervisor(t, pid, unix.SIGSTOP)
		cancel()
	})
}

// Redirected stdout reaches EOF when the supervisor dies, even with a live
// provider. No cancellation deadline should be needed to remove that reader.
func TestSupervisorCrashTerminatesRedirectedProvider(t *testing.T) {
	assertBlockedProviderStops(t, true, errCLI, func(pid int, _ context.CancelFunc) {
		signalSupervisor(t, pid, unix.SIGKILL)
	})
}
