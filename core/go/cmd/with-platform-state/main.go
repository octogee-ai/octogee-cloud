// Command with-platform-state runs a command with a tunnel to the deployed platform database.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/core/go/internal/operator"
)

const usage = "Usage: with-platform-state --env=test|prod -- <command> [args...]"

func parse(args []string) (environment string, command []string, err error) {
	if len(args) > 1 && args[0] == "--" && slices.Contains(args[1:], "--") {
		args = args[1:]
	}
	options := args
	if separator := slices.Index(args, "--"); separator >= 0 {
		options, command = args[:separator], args[separator+1:]
	}
	for _, option := range options {
		value, found := strings.CutPrefix(option, "--env=")
		if !found {
			return "", nil, fmt.Errorf("Unknown arg: %s\n%s", option, usage)
		}
		if environment != "" {
			return "", nil, fmt.Errorf("--env can be given only once\n%s", usage)
		}
		environment = value
	}
	if environment != "test" && environment != "prod" {
		return "", nil, fmt.Errorf("--env must be test or prod\n%s", usage)
	}
	if len(command) == 0 {
		return "", nil, fmt.Errorf("a command to run is required after --\n%s", usage)
	}
	return environment, command, nil
}

func run(ctx context.Context, args []string) (int, error) {
	environment, command, err := parse(args)
	if err != nil {
		return 2, err
	}
	target, err := operator.SelectDeployment(environment)
	if err != nil {
		return 1, err
	}
	code := 0
	err = target.WithDatabase(ctx, func(ctx context.Context, settings []string) error {
		child := exec.CommandContext(ctx, command[0], command[1:]...)
		child.Cancel = func() error { return child.Process.Signal(os.Interrupt) }
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		child.Env = append(os.Environ(), settings...)
		err := child.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if code = exit.ExitCode(); code < 0 {
				code = 1
			}
			return nil
		}
		return err
	})
	if err != nil {
		return 1, err
	}
	return code, nil
}

// The shell launcher hands over a temporary build, which a running process can already unlink.
func removeTemporaryBuild() {
	if build := os.Getenv("WITH_PLATFORM_STATE_BUILD"); build != "" {
		_ = os.Remove(build)
		_ = os.Remove(filepath.Dir(build))
		_ = os.Unsetenv("WITH_PLATFORM_STATE_BUILD")
	}
}

func main() {
	removeTemporaryBuild()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}
