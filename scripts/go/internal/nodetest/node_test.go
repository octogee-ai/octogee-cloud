package nodetest

import (
	"os/exec"
	"path/filepath"
	"strings"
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
	// A large program stays open longer. Without the lock in Write, 180 Linux runs all failed by round 15.
	content := "#!/bin/sh\nexit\n" + strings.Repeat("#", 1<<20)
	for range 60 {
		program := filepath.Join(dir, "program")
		Write(t, program, content, 0o700)
		if out, err := exec.Command(program).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
}
