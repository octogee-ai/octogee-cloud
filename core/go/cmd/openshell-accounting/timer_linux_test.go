package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Ask Linux to parse the actual templates with a disposable executable
// location. Never install a unit, start a timer or contact the manager.
func TestAccountingTimer(t *testing.T) {
	verifier, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze unavailable")
	}
	dir := t.TempDir()
	command, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"verify", "--man=no"}
	for _, suffix := range []string{"service", "timer"} {
		name := "openshell-accounting@." + suffix
		unit, err := os.ReadFile(filepath.Join("systemd", name))
		if err != nil {
			t.Fatal(err)
		}
		unit = bytes.Replace(unit, []byte("/opt/octogee/bin/openshell-accounting"), []byte(command), 1)
		target := filepath.Join(dir, name)
		if err := os.WriteFile(target, unit, 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, target)
	}
	if result, err := exec.CommandContext(t.Context(), verifier, args...).CombinedOutput(); err != nil {
		t.Fatalf("systemd rejected accounting templates: %v %s", err, result)
	}
}
