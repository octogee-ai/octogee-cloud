package edgeroutes

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func allocatedDuring(fn func()) int {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return int(after.TotalAlloc - before.TotalAlloc)
}

func authoredWorkspace(t *testing.T, files, size int) (*os.Root, int) {
	t.Helper()
	dir := t.TempDir()
	content := bytes.Repeat([]byte("authored line\n"), size/14)
	for i := range files {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("notes-%02d.md", i)), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pinned, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pinned.Close() })
	return pinned, files * len(content)
}

func TestExportCaptureMemoryDoesNotGrowWithWorkspace(t *testing.T) {
	pinned, total := authoredWorkspace(t, 4, 1<<20)
	staging := t.TempDir()
	var digest, check string
	var files []exportFile
	var err, checkErr error
	allocated := allocatedDuring(func() {
		files, digest, err = capturePinnedFiles(pinned, true, staging)
		if err == nil {
			_, check, checkErr = capturePinnedFiles(pinned, true, "")
		}
	})
	if err != nil || checkErr != nil || len(files) != 4 || digest != check {
		t.Fatal(err, checkErr, len(files), digest, check)
	}
	if allocated > total/4 {
		t.Fatalf("capturing %d bytes allocated %d bytes", total, allocated)
	}
	staged, err := os.ReadFile(files[3].staged)
	if want, _ := pinned.ReadFile(files[3].Path); err != nil || !bytes.Equal(staged, want) {
		t.Fatal("staged copy differs from the workspace file", err)
	}
}

func TestExportCaptureDigestMatchesCanonicalListing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a&b"), []byte("abc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b"), []byte("def"), 0o600); err != nil {
		t.Fatal(err)
	}
	pinned, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	files, digest, err := capturePinnedFiles(pinned, true, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sum := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	raw, err := CanonicalExportJSON([]AgentExportFile{
		{Content: "YWJj", Mode: "100755", Path: "a&b", SHA256: sum("abc"), Size: 3},
		{Content: "ZGVm", Mode: "100644", Path: "b", SHA256: sum("def"), Size: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(raw)); digest != want {
		t.Fatalf("capture digest %s, canonical %s", digest, want)
	}
	if staged, err := exportFilesDigest(files); err != nil || staged != digest {
		t.Fatal("staged digest differs", err)
	}
	var snapshot bytes.Buffer
	if err := writeExportSnapshot(&snapshot, &exportCapture{files: files, digest: digest, assetIdentity: "assets"}); err != nil {
		t.Fatal(err)
	}
	want := `{"files":` + string(raw) + `,"digest":"` + digest + `","assetIdentity":"assets"}`
	if snapshot.String() != want {
		t.Fatalf("snapshot %s, want %s", snapshot.String(), want)
	}
}
