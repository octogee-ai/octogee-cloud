//go:build amd64 || arm64

package openshellworker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Run the filter installation in a disposable process. The controller
// must retain its own ability to start independent provider calls.
const cliLauncher = "openshell-pool:restricted-cli"

func isolatedCLI(ctx context.Context, binary string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe", append([]string{binary}, args...)...)
	// Linux delivers the signal when the creating thread dies. Go also
	// compares the parent PID before and after installing the signal, so
	// a death during fork cannot leave a running provider behind.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Args[0] = cliLauncher
	return cmd
}

// Pdeathsig follows the creating thread, not just the controller process.
// Keep that thread alive and unavailable to other goroutines through Wait.
func runCLI(_ context.Context, cmd *exec.Cmd) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.Run()
}

// The controller, integration fixtures and test binaries use the same
// pre-exec path. No shell, caller-controlled environment or fallback.
func init() {
	if len(os.Args) == 0 || os.Args[0] != cliLauncher {
		return
	}
	runtime.LockOSThread()
	if len(os.Args) >= 7 && filepath.IsAbs(os.Args[1]) && os.Args[2] == "--gateway" && os.Args[4] == "--gateway-endpoint" && denyChildren() == nil {
		_ = unix.Exec(os.Args[1], os.Args[1:], os.Environ())
	}
	os.Exit(126)
}

// Defense in depth for the trusted, pinned CLI. Process-tree teardown on
// controller loss also requires the controller to own its PID namespace.
// OpenShell needs threads, never child processes. Restrict the thread
// that execs the CLI, inherited by all of its threads. clone3 passes flags
// indirectly, so return ENOSYS to select libc's inspectable clone fallback.
func denyChildren() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	const (
		load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		eq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
	)
	arch := uint32(unix.AUDIT_ARCH_X86_64)
	if runtime.GOARCH == "arm64" {
		arch = unix.AUDIT_ARCH_AARCH64
	}
	filter := []unix.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: eq, K: arch, Jt: 1},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 0x40000000, Jf: 1}, // disallow x32
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		// The filtered thread and its descendants must not change the
		// parent-death signal installed at launch. Other prctl calls pass.
		{Code: eq, K: unix.SYS_PRCTL, Jf: 3},
		{Code: load, K: 16}, // low word of args[0] on both little-endian targets
		{Code: eq, K: unix.PR_SET_PDEATHSIG, Jf: 1},
		{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		{Code: load, K: 0}, // restore syscall number
		{Code: eq, K: unix.SYS_CLONE3, Jf: 1},
		{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
	}
	if runtime.GOARCH == "amd64" {
		// x86-64 fork and vfork. Neither syscall exists on arm64.
		for _, nr := range []uint32{57, 58} {
			filter = append(filter, unix.SockFilter{Code: eq, K: nr, Jf: 1}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS})
		}
	}
	filter = append(filter,
		unix.SockFilter{Code: eq, K: unix.SYS_CLONE, Jf: 3},
		unix.SockFilter{Code: load, K: 16}, // low word of args[0] on both little-endian targets
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: unix.CLONE_THREAD, Jt: 1},
		unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	)
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	_, _, errno := unix.Syscall6(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&program)), 0, 0, 0)
	runtime.KeepAlive(filter)
	if errno != 0 {
		return errno
	}
	return nil
}
