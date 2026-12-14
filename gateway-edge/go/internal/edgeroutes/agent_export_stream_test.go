package edgeroutes

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type wireExportFile struct {
	Content string `json:"content"`
	Mode    string `json:"mode"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int    `json:"size"`
}

type wireExportSnapshot struct {
	Files         []wireExportFile `json:"files"`
	Digest        string           `json:"digest"`
	AssetIdentity string           `json:"assetIdentity"`
}

func stagedExportFiles(t *testing.T, contents map[string][]byte) ([]exportFile, []wireExportFile) {
	t.Helper()
	dir := t.TempDir()
	var staged []exportFile
	var wire []wireExportFile
	names := make([]string, 0, len(contents))
	for name := range contents {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		path := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(path, contents[name], 0o600); err != nil {
			t.Fatal(err)
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(contents[name]))
		mode := "100644"
		if i%2 == 1 {
			mode = "100755"
		}
		staged = append(staged, exportFile{Path: name, Mode: mode, SHA256: sum, Size: len(contents[name]), staged: path})
		wire = append(wire, wireExportFile{Content: base64.StdEncoding.EncodeToString(contents[name]), Mode: mode, Path: name, SHA256: sum, Size: len(contents[name])})
	}
	return staged, wire
}

func TestStreamedExportEncodingMatchesCanonicalEncoder(t *testing.T) {
	files, wire := stagedExportFiles(t, map[string][]byte{
		"a&b.md":        []byte("amp"),
		"lt<gt>.md":     []byte("angle"),
		`quote".md`:     []byte("quote"),
		`back\slash.md`: []byte("backslash"),
		"ctl\x01.md":    []byte("control"),
		"naïve-日本.md":   []byte("non-ascii"),
		"line sep.md":   []byte("line separator"),
		"para sep.md":   []byte("paragraph separator"),
		"empty.md":      {},
		"binary.bin":    {0, 255, 254, 1, '"', '\\'},
	})
	digest, err := exportFilesDigest(files)
	if err != nil {
		t.Fatal(err)
	}
	if want, err := ExportDigest(wire); err != nil || digest != want {
		t.Fatalf("streamed digest %s, ExportDigest %s (%v)", digest, want, err)
	}
	canonical, err := CanonicalExportJSON(wire)
	if err != nil || digest != fmt.Sprintf("%x", sha256.Sum256(canonical)) {
		t.Fatal("streamed digest differs from the canonical listing", err)
	}
	capture := &exportCapture{files: files, digest: digest, assetIdentity: "assets"}
	var streamed bytes.Buffer
	if err := writeExportSnapshot(&streamed, capture); err != nil {
		t.Fatal(err)
	}
	marshaled, err := json.Marshal(wireExportSnapshot{Files: wire, Digest: digest, AssetIdentity: "assets"})
	if err != nil || !bytes.Equal(streamed.Bytes(), marshaled) {
		t.Fatalf("streamed snapshot differs from the marshaled snapshot:\n%s\n%s", streamed.String(), marshaled)
	}
	if int64(streamed.Len()) != exportSnapshotLength(capture) {
		t.Fatalf("declared length %d, wrote %d", exportSnapshotLength(capture), streamed.Len())
	}
	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(streamed.Bytes()))}, nil
	})
	saved, err := rt.savedExport(t.Context(), "export-check", map[string]any{"sourceDigest": digest, "assetIdentity": "assets"})
	if err != nil {
		t.Fatal("streamed snapshot rejected by apply", err)
	}
	defer saved.Close()
	if len(saved.files) != len(files) {
		t.Fatal("round trip changed the file count")
	}
	for i, f := range saved.files {
		content, err := os.ReadFile(f.staged)
		original, _ := os.ReadFile(files[i].staged)
		if err != nil || f.Path != files[i].Path || f.Mode != files[i].Mode || f.SHA256 != files[i].SHA256 || f.Size != files[i].Size || !bytes.Equal(content, original) {
			t.Fatal("round trip changed", files[i].Path, err)
		}
	}
}

func TestExportSnapshotUploadStreamsFromDisk(t *testing.T) {
	pinned, total := authoredWorkspace(t, 4, 512<<10)
	files, digest, err := capturePinnedFiles(pinned, true, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	capture := &exportCapture{files: files, digest: digest, assetIdentity: "assets"}
	want := sha256.New()
	if err := writeExportSnapshot(want, capture); err != nil {
		t.Fatal(err)
	}
	got := sha256.New()
	var declared, received int64
	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPut || r.URL.Path != "/internal/agent-imports/exports/snapshots/export-big" || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		declared = r.ContentLength
		if _, err := io.CopyN(io.Discard, r.Body, declared/2); err != nil {
			return nil, err
		}
		if r.GetBody == nil {
			t.Fatal("snapshot upload cannot be retried")
		}
		retry, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		received, err = io.Copy(got, retry)
		if err != nil {
			return nil, err
		}
		return exportResponse(204, nil)
	})
	allocated := allocatedDuring(func() { err = rt.putSnapshot(t.Context(), "export-big", capture) })
	if err != nil || declared != received || declared != exportSnapshotLength(capture) || !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
		t.Fatal("snapshot upload changed the body", err, declared, received)
	}
	if allocated > total/4 {
		t.Fatalf("uploading a %d byte workspace allocated %d bytes", total, allocated)
	}

	if err := os.WriteFile(files[2].staged, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt = exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		t.Error("truncated snapshot delivered as complete")
		return exportResponse(204, nil)
	})
	if err := rt.putSnapshot(t.Context(), "export-big", capture); err == nil || !strings.Contains(err.Error(), "changed during capture") && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("changed staged file uploaded", err)
	}
}
