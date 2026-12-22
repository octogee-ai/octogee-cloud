//go:build unix

package openshellworker

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// The CLI may start helpers. On timeout stop the entire isolated group
// before considering another provider operation for this placement.
func isolateCommand(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process.Pid <= 1 {
			return errCLI
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}
