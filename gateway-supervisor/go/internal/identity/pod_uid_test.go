package identity

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCurrentPodUIDPrefersDownwardAPIFileOverEnv(t *testing.T) {
	tmp := t.TempDir()
	uidFile := filepath.Join(tmp, "uid")
	if err := os.WriteFile(uidFile, []byte("pod-uid-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"OCTOGEE_POD_UID_FILE": uidFile,
		"POD_UID":              "stale-frozen-env-uid",
	}
	if got := CurrentPodUID(func(k string) string { return env[k] }); got != "pod-uid-from-file" {
		t.Fatalf("expected pod-uid-from-file, got %q", got)
	}

	// Simulate pod restore onto a new Pod UID by updating the Downward API file
	// while POD_UID env stays frozen.
	if err := os.WriteFile(uidFile, []byte("pod-uid-restored-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CurrentPodUID(func(k string) string { return env[k] }); got != "pod-uid-restored-2" {
		t.Fatalf("expected pod-uid-restored-2 after file update, got %q", got)
	}

	// Missing file falls back to POD_UID env var.
	env["OCTOGEE_POD_UID_FILE"] = filepath.Join(tmp, "does-not-exist")
	if got := CurrentPodUID(func(k string) string { return env[k] }); got != "stale-frozen-env-uid" {
		t.Fatalf("expected fallback to POD_UID env, got %q", got)
	}

	// Unset file path falls back to POD_UID env var.
	delete(env, "OCTOGEE_POD_UID_FILE")
	if got := CurrentPodUID(func(k string) string { return env[k] }); got != "stale-frozen-env-uid" {
		t.Fatalf("expected fallback to POD_UID when file env unset, got %q", got)
	}
}
