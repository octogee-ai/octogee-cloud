package toolchainhydrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/claudefirstrun"
)

type ResolvedCommand struct {
	Kind       string
	ExitCode   int
	Message    string
	Executable string
}

type CommandOptions struct {
	LookupEnv       func(string) string
	ResolveChromium func(context.Context, string) (string, error)
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

func isToolchainCommand(cmd string) bool {
	for _, c := range commandsOrder {
		if c == cmd {
			return true
		}
	}
	return false
}

func assertActiveToolchainPath(root, activePath, preinstalledRoot string) error {
	if preinstalledRoot != "" {
		realPre, err := filepath.EvalSymlinks(preinstalledRoot)
		if err != nil || activePath != realPre {
			return errors.New("active object differs from image")
		}
		return nil
	}
	objectsPath, err := filepath.EvalSymlinks(filepath.Join(root, "objects"))
	if err != nil || !strings.HasPrefix(activePath, objectsPath+string(filepath.Separator)) {
		return errors.New("active object escaped root")
	}
	return nil
}

func resolveReadyToolchainCommand(root, command, preinstalledRoot string) ResolvedCommand {
	fail := func() ResolvedCommand {
		return ResolvedCommand{
			Kind:     "unavailable",
			ExitCode: 69,
			Message:  fmt.Sprintf("%s is unavailable on this user (invalid-active-toolchain).", command),
		}
	}
	activePath, err := filepath.EvalSymlinks(filepath.Join(root, "active"))
	if err != nil {
		return fail()
	}
	if err := assertActiveToolchainPath(root, activePath, preinstalledRoot); err != nil {
		return fail()
	}
	raw, err := os.ReadFile(filepath.Join(activePath, installedLockFile))
	if err != nil {
		return fail()
	}
	var installed InstalledToolchainLock
	if err := json.Unmarshal(raw, &installed); err != nil {
		return fail()
	}
	detail, err := ReadToolchainDetail(root)
	if err != nil {
		return fail()
	}
	if installed.SchemaVersion != 1 || detail == nil || installed.LockSha256 != detail.LockSha256 {
		return fail()
	}
	if preinstalledRoot != "" && (installed.GroupsSha256 != detail.GroupsSha256 || installed.BundleSha256 != detail.BundleSha256) {
		return fail()
	}
	for _, name := range commandsOrder {
		if installed.Commands[name] != commandPaths[name] {
			return fail()
		}
	}
	executable := filepath.Join(activePath, filepath.FromSlash(installed.Commands[command]))
	info, err := os.Lstat(executable)
	if err != nil || (!info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0) {
		return fail()
	}
	realExec, err := filepath.EvalSymlinks(executable)
	if err != nil || !strings.HasPrefix(realExec, activePath+string(filepath.Separator)) {
		return fail()
	}
	return ResolvedCommand{
		Kind:       "ready",
		ExitCode:   0,
		Executable: executable,
	}
}

func ResolveToolchainCommand(root, command, preinstalledRoot string) ResolvedCommand {
	if !isToolchainCommand(command) {
		return ResolvedCommand{
			Kind:     "unavailable",
			ExitCode: 69,
			Message:  fmt.Sprintf("Optional user tool '%s' is unavailable (unsupported-command).", command),
		}
	}
	status, err := ReadToolchainStatus(root)
	if err != nil || status == nil {
		return ResolvedCommand{
			Kind:     "unavailable",
			ExitCode: 69,
			Message:  fmt.Sprintf("%s is unavailable on this user (toolchain-not-configured).", command),
		}
	}
	if status.Status == "pending" || status.Status == "downloading" || status.Status == "verifying" {
		return ResolvedCommand{
			Kind:     "loading",
			ExitCode: 75,
			Message:  fmt.Sprintf("%s is loading; the core Agent and chat remain available. Try again shortly.", command),
		}
	}
	if status.Status == "failed" {
		detail, _ := ReadToolchainDetail(root)
		reasonCode := "hydration-failed"
		if detail != nil && detail.ReasonCode != "" {
			reasonCode = detail.ReasonCode
		}
		return ResolvedCommand{
			Kind:     "unavailable",
			ExitCode: 69,
			Message:  fmt.Sprintf("%s is unavailable on this user (%s).", command, reasonCode),
		}
	}
	return resolveReadyToolchainCommand(root, command, preinstalledRoot)
}

func RunIsolatedToolchainCommand(ctx context.Context, args []string, opts CommandOptions) int {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}

	var command string
	var cmdArgs []string
	if len(args) > 0 {
		command = args[0]
		cmdArgs = args[1:]
	}
	resolved := ResolveToolchainCommand(
		IsolatedToolchainRoot(lookup),
		command,
		lookup("OCTOGEE_BUILDER_PREINSTALLED_TOOLCHAIN"),
	)
	if resolved.Kind != "ready" || resolved.Executable == "" {
		_, _ = fmt.Fprintln(stderr, resolved.Message)
		return resolved.ExitCode
	}

	executable := resolved.Executable
	if command == "chromium" {
		resFn := opts.ResolveChromium
		if resFn == nil {
			resFn = resolveChromiumExecutableOS
		}
		resolvedChrome, err := resFn(ctx, executable)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "chromium is unavailable on this user (browser-start-failed).")
			return 69
		}
		executable = resolvedChrome
	} else if command == "claude" {
		if stamper := lookup("OCTOGEE_CLAUDE_FIRST_RUN_STAMPER"); stamper != "" {
			// Preserve explicit custom hooks. The built-in path needs no Node helper.
			stampCmd := exec.CommandContext(ctx, resolveNodeExecutable(), stamper)
			stampCmd.Env = append(os.Environ(), "CLAUDE_BIN="+executable)
			_ = stampCmd.Run()
		} else {
			_, _ = claudefirstrun.Stamp(ctx, lookup("HOME"), lookup("CLAUDE_CONFIG_DIR"), executable)
		}
	}

	child := exec.CommandContext(ctx, executable, cmdArgs...)
	child.Stdin = stdin
	child.Stdout = stdout
	child.Stderr = stderr
	if err := child.Start(); err != nil {
		tool := command
		if tool == "" {
			tool = "tool"
		}
		_, _ = fmt.Fprintf(stderr, "%s is unavailable on this user (toolchain-command-start-failed).\n", tool)
		return 69
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	doneCh := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if child.Process != nil {
					_ = child.Process.Signal(sig)
				}
			case <-doneCh:
				return
			}
		}
	}()

	err := child.Wait()
	close(doneCh)
	signal.Stop(sigCh)
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code == -1 {
			return 1
		}
		return code
	}
	return 1
}

func RunCommand(args []string) int {
	return RunIsolatedToolchainCommand(context.Background(), args, CommandOptions{})
}
