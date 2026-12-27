//go:build !darwin && !(linux && (amd64 || arm64))

package openshellworker

import (
	"context"
	"os/exec"
)

func isolatedCLI(context.Context, string, []string) *exec.Cmd { return nil }

func runCLI(context.Context, *exec.Cmd) error { return errCLI }
