//go:build !darwin && !(linux && (amd64 || arm64))

package openshellworker

import "testing"

func TestUnsupportedCLIRefusesLaunch(t *testing.T) {
	args := []string{"workspace", "list"}
	if isolatedCLI(t.Context(), cfg.Binary, args) != nil {
		t.Fatal("unsupported platform supplied a CLI launcher")
	}
	client := &Client{config: cfg}
	if raw, err := client.command(t.Context(), args...); raw != nil || err != errCLI {
		t.Fatalf("expected closed CLI, got %d bytes and %v", len(raw), err)
	}
}
