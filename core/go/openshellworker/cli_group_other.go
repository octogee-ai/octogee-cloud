//go:build !unix

package openshellworker

import "os/exec"

// Refuse provider operations without process-group cancellation.
func isolateCommand(*exec.Cmd) error { return errCLI }
