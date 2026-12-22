//go:build amd64 || arm64

package openshellworker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A provider whose controller dies must lose the ability to issue late
// requests. The FIFO reader disappears on process death, even for zombies.
func TestControllerCrashTerminatesCLI(t *testing.T) {
	const dirKey = "TEST_OPENSHELL_CRASH_DIR"
	if dir := os.Getenv(dirKey); dir != "" {
		c := processClient(t)
		c.config.ClientTLSDir = dir
		c.config.Binary = filepath.Join(dir, "provider")
		_, _ = c.command(t.Context(), "workspace", "list")
		return
	}
	dir := t.TempDir()
	fifo := filepath.Join(dir, "hold")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
cd "$XDG_CONFIG_HOME" || exit 1
exec 3<>hold
echo started > ready
read -r finish <&3
`
	if err := os.WriteFile(filepath.Join(dir, "provider"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	proc := exec.Command(bin, "-test.run=^TestControllerCrashTerminatesCLI$")
	proc.Env = append(os.Environ(), dirKey+"="+dir)
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if proc.ProcessState == nil {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CLI failed to start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	deadline = time.Now().Add(2 * time.Second)
	for {
		writer, err := os.OpenFile(fifo, os.O_WRONLY|unix.O_NONBLOCK, 0)
		if errors.Is(err, unix.ENXIO) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			_, _ = writer.WriteString("finish\n")
			writer.Close()
			t.Fatal("provider survived controller crash")
		}
		writer.Close()
		time.Sleep(10 * time.Millisecond)
	}
}
