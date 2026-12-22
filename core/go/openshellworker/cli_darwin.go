package openshellworker

import (
	"context"
	"os/exec"
)

// Local qualification only. sandbox-exec installs the no-fork profile
// before replacing itself with the CLI. Refuse to run without it.
func isolatedCLI(ctx context.Context, binary string, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", "(version 1) (allow default) (deny process-fork)", binary}, args...)...)
}
