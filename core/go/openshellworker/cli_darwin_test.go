package openshellworker

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestDarwinQualificationRoutesOnly(t *testing.T) {
	for _, endpoint := range []string{
		"https://10.128.0.44:17670",
		"https://127.0.0.1:17670",
		"https://worker.invalid:17671",
		"https://worker.invalid.example:17670",
	} {
		args := []string{"--gateway", "openshell", "--gateway-endpoint", endpoint, "workspace", "list"}
		if isolatedCLI(t.Context(), cfg.Binary, args) != nil {
			t.Fatalf("accepted non-qualification endpoint %s", endpoint)
		}
	}
	c := processClient(t)
	c.config.Endpoint = "https://127.0.0.1:36547"
	c.config.Binary = filepath.Join(c.config.ClientTLSDir, "local-fixture")
	if err := os.WriteFile(c.config.Binary, []byte("#!/bin/sh\necho \"$4\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := c.command(t.Context(), "workspace", "list"); err != nil || string(got) != c.config.Endpoint+"\n" {
		t.Fatal("local qualification unavailable", err)
	}
}

// A suspended supervisor cannot react to EOF on the liveness pipe.
func TestCancelSuspendedSupervisorTerminatesProvider(t *testing.T) {
	cancelBlockedProvider(t, fmt.Sprintf(`[ "$PPID" -gt 1 ] && [ "$PPID" != "%d" ] || exit 1
kill -STOP "$PPID"`, os.Getpid()))
}
