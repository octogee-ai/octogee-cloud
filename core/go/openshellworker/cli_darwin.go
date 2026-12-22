package openshellworker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// Darwin is only for local qualification. Even if the CLI resolves an
// unexpected address, restrict egress to the proof listener or deny it
// entirely for the synthetic provider.
func qualificationProfile(args []string) string {
	if len(args) < 5 || args[0] != "--gateway" || args[1] != "openshell" || args[2] != "--gateway-endpoint" {
		return ""
	}
	const profile = `(version 1) (allow default) (deny process-fork) (deny network-outbound)`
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

func isolatedCLI(ctx context.Context, binary string, args []string) *exec.Cmd {
	if qualificationProfile(args) == "" {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, self, append([]string{strconv.Itoa(os.Getpid()), binary}, args...)...)
	cmd.Args[0] = supervisor
	return cmd
}

// EOF on the private pipe signals both controller death and cancellation.
// Never wait for a supervisor whose provider can still make progress.
func runCLI(cmd *exec.Cmd) error {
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
	cmd.Cancel = writer.Close
	return cmd.Run()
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
