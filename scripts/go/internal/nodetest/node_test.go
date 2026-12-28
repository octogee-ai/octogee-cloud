package nodetest

import (
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// Linux refuses to start a program that any process still has open for writing, and a process that starts
// meanwhile inherits the open file.
func TestAWrittenProgramStartsWhileOtherTestsStartProcesses(t *testing.T) {
	dir := t.TempDir()
	done := make(chan struct{})
	var others sync.WaitGroup
	for range 8 {
		others.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		})
	}
	defer others.Wait()
	defer close(done)
	for range 300 {
		program := filepath.Join(dir, "program")
		Write(t, program, "#!/bin/sh\n", 0o700)
		if out, err := exec.Command(program).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
}
