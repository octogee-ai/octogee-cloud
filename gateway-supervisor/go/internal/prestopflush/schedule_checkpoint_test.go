package prestopflush

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultScheduleCheckpointerKeepsTheGatewayIdentityEnvironment(t *testing.T) {
	if _, err := os.Stat("/usr/local/bin/octogee-supervisor"); err == nil {
		t.Skip("the image binary would run instead of the recording stub")
	}
	bin := t.TempDir()
	recorded := filepath.Join(bin, "env.out")
	stub := "#!/bin/sh\nenv > \"$(dirname \"$0\")/env.out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "octogee-supervisor"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OPENCLAW_CONTROL_IDENTITY", "per-user")
	t.Setenv("API_PUBLIC_URL", "https://app.example.test")
	t.Setenv("OPENCLAW_DIR", "/home/node/.openclaw")
	lookup := func(key string) string {
		if key == "OPENCLAW_DIR" {
			return "/override/.openclaw"
		}
		return os.Getenv(key)
	}

	if err := DefaultScheduleCheckpointer(lookup)(context.Background(), "alice", "gw-alice"); err != nil {
		t.Fatalf("schedule checkpoint: %v", err)
	}

	raw, err := os.ReadFile(recorded)
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Split(string(raw), "\n")
	for _, want := range []string{
		"OPENCLAW_CONTROL_IDENTITY=per-user",
		"API_PUBLIC_URL=https://app.example.test",
		"OPENCLAW_DIR=/override/.openclaw",
	} {
		if !containsLine(env, want) {
			t.Errorf("schedule checkpoint child env lacks %s", want)
		}
	}
	if containsLine(env, "OPENCLAW_DIR=/home/node/.openclaw") {
		t.Error("schedule checkpoint child env kept the process OPENCLAW_DIR over the lookup")
	}
}

func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}
