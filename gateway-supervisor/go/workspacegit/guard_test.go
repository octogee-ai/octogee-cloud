package workspacegit

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkMetadataScan(b *testing.B) {
	root := b.TempDir()
	dir := filepath.Join(root, "workspace.git")
	for n := range 4096 {
		fanout := filepath.Join(dir, "objects", fmt.Sprintf("%02x", n%64))
		if n < 64 {
			if err := os.MkdirAll(fanout, 0700); err != nil {
				b.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(fanout, fmt.Sprintf("%038x", n)), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if entry, err := unsafeMetadataEntry(b.Context(), root, dir); err != nil || entry != "" {
			b.Fatalf("%s: %v", entry, err)
		}
	}
}

func TestMetadataScanChecksAllObjects(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "workspace.git")
	fanout := filepath.Join(dir, "objects", "ab")
	if err := os.MkdirAll(fanout, 0700); err != nil {
		t.Fatal(err)
	}
	for n := range 300 {
		if err := os.WriteFile(filepath.Join(fanout, fmt.Sprintf("%038x", n)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if entry, err := unsafeMetadataEntry(t.Context(), root, dir); err != nil || entry != "" {
		t.Fatalf("%s: %v", entry, err)
	}
	if err := os.Symlink("missing", filepath.Join(fanout, "link")); err != nil {
		t.Fatal(err)
	}
	if entry, err := unsafeMetadataEntry(t.Context(), root, dir); err != nil || entry != "objects/ab/link" {
		t.Fatalf("%s: %v", entry, err)
	}
}
