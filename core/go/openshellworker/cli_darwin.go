package openshellworker

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// Darwin is only for local qualification. Even if the CLI resolves an
// unexpected address, restrict egress to the proof listener or deny it
// entirely for the synthetic provider.
func qualificationProfile(args []string) string {
	if len(args) < 5 || args[0] != "--gateway" || args[1] != "openshell" || args[2] != "--gateway-endpoint" {
		return ""
	}
	// Cancellation owns this group. The provider cannot leave it or
	// suspend the independent watcher for controller death.
	const profile = `(version 1) (allow default)
(deny process-fork)
(deny signal)
(deny syscall-unix (syscall-number SYS_setsid) (syscall-number SYS_setpgid) (syscall-number SYS_kill))
(deny network-outbound)`
	switch args[3] {
	case "https://127.0.0.1:36547":
		return profile + ` (allow network-outbound (remote tcp "localhost:36547"))`
	case "https://worker.invalid:17670":
		return profile
	default:
		return ""
	}
}

const supervisor = "openshell-pool:qualification-supervisor"

func isolatedCLI(_ context.Context, binary string, args []string) *exec.Cmd {
	if qualificationProfile(args) == "" {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	// runCLI owns cancellation and reaping. CommandContext's WaitDelay
	// could kill a stalled supervisor without killing its provider.
	cmd := exec.Command(self, append([]string{strconv.Itoa(os.Getpid()), binary}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Args[0] = supervisor
	return cmd
}

// EOF on the private pipe signals controller death. Explicit cancellation
// kills the whole private process group even when its supervisor is stopped.
// This assumes a trusted local proof host: external suspension of the
// supervisor combined with loss of the controller leaves neither watcher
// runnable. Darwin must never serve a remote worker.
func runCLI(ctx context.Context, cmd *exec.Cmd) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	// The race runtime's one-second exit sleep on every helper would
	// accumulate across a multi-command check and exhaust the lease.
	cmd.Env = append(cmd.Env, "GORACE=atexit_sleep_ms=0")
	cmd.Stdin = reader
	if err := ctx.Err(); err != nil {
		return err
	}
	out := cmd.Stdout
	cmd.Stdout = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	// The supervisor holds stdout until exit. Keep its PID reserved through
	// the last possible group signal by joining cancellation before Wait.
	killGroup := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		killGroup()
		// Bound the copy even if an inherited output descriptor remains open.
		_ = stdout.Close()
		close(stopped)
	})
	_, copyErr := io.Copy(out, stdout)
	if !stop() {
		<-stopped
	} else {
		// Even clean EOF can mean the supervisor crashed after its child
		// redirected stdout. Stop any survivors before reaping the leader.
		killGroup()
	}
	if err := cmd.Wait(); err != nil {
		return err
	}
	return copyErr
}

func init() {
	if len(os.Args) == 0 || os.Args[0] != supervisor {
		return
	}
	if len(os.Args) < 4 || !filepath.IsAbs(os.Args[2]) {
		os.Exit(126)
	}
	profile := qualificationProfile(os.Args[3:])
	if profile == "" || os.Args[1] != strconv.Itoa(os.Getppid()) {
		os.Exit(126)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		var token [1]byte
		_, _ = os.Stdin.Read(token[:])
		cancel()
	}()
	// sandbox-exec installs the profile before replacing itself with the CLI.
	// It inherits stdout but never the controller's liveness pipe.
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", profile}, os.Args[2:]...)...)
	cmd.Env = []string{"HOME=/nonexistent", "XDG_CONFIG_HOME=" + os.Getenv("XDG_CONFIG_HOME")}
	cmd.Stdout = os.Stdout
	if err := cmd.Run(); err != nil {
		os.Exit(126)
	}
	os.Exit(0)
}
