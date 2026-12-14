package edgeroutes

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func stagedExportFiles(t *testing.T, contents map[string][]byte) ([]exportFile, []AgentExportFile) {
	t.Helper()
	dir := t.TempDir()
	var staged []exportFile
	var wire []AgentExportFile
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
		wire = append(wire, AgentExportFile{Content: base64.StdEncoding.EncodeToString(contents[name]), Mode: mode, Path: name, SHA256: sum, Size: len(contents[name])})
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
	marshaled, err := json.Marshal(AgentExportSnapshot{Files: wire, Digest: digest, AssetIdentity: "assets"})
	if err != nil || !bytes.Equal(streamed.Bytes(), marshaled) {
		t.Fatalf("streamed snapshot differs from the marshaled snapshot:\n%s\n%s", streamed.String(), marshaled)
	}
	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(streamed.Bytes()))}, nil
	})
	saved, err := rt.savedExport(t.Context(), "export-check", map[string]any{"sourceDigest": digest, "assetIdentity": "assets"})
	if err != nil {
		t.Fatal("streamed snapshot rejected by apply", err)
	}
	if len(saved.Files) != len(wire) || saved.Files[0].Path != wire[0].Path {
		t.Fatal("round trip changed the files")
	}
}
