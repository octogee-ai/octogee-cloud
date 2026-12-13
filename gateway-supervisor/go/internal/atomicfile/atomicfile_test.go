package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplaceFileAtomically(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "hb.json")
	sibling := filepath.Join(dir, "hb.json.tmp")
	if err := os.WriteFile(sibling, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ReplaceFileAtomically(target, []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"ok":true}` {
		t.Fatalf("unexpected content: %q", string(got))
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %o, want 644", info.Mode().Perm())
	}
	sibData, err := os.ReadFile(sibling)
	if err != nil || string(sibData) != "keep" {
		t.Fatalf("sibling modified: %q %v", string(sibData), err)
	}
}

func TestWriteFileStrictAtomically(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "expiry.json")
	if err := WriteFileStrictAtomically(target, []byte("{\"refId\":\"x\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}
