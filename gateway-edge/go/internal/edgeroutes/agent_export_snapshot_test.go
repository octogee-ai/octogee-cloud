package edgeroutes

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func snapshotBytes(t *testing.T, c *exportCapture) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := writeExportSnapshot(&b, c); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestExportSnapshotReaderRejectsNonCanonicalSnapshots(t *testing.T) {
	files, wire := stagedExportFiles(t, map[string][]byte{"a.md": []byte("alpha"), "b&c.md": []byte("beta")})
	digest, err := exportFilesDigest(files)
	if err != nil {
		t.Fatal(err)
	}
	good := snapshotBytes(t, &exportCapture{files: files, digest: digest, assetIdentity: "assets"})
	if c, err := readExportSnapshot(bytes.NewReader(good), t.TempDir()); err != nil || c.digest != digest || len(c.files) != 2 {
		t.Fatal("canonical snapshot rejected", err)
	}
	marshal := func(s wireExportSnapshot) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	tampered := append([]wireExportFile(nil), wire...)
	tampered[0].Content = "YWxwaGI="
	wrongSize := append([]wireExportFile(nil), wire...)
	wrongSize[0].Size++
	wrongSum := append([]wireExportFile(nil), wire...)
	wrongSum[0].SHA256 = strings.Repeat("0", 64)
	wrongMode := append([]wireExportFile(nil), wire...)
	wrongMode[0].Mode = "120000"
	many := make([]wireExportFile, maxAgentExportFiles+1)
	for i := range many {
		many[i] = wireExportFile{Mode: "100644", Path: "f", SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	}
	for name, raw := range map[string]string{
		"trailing data":      string(good) + "\n",
		"truncated":          string(good[:len(good)-1]),
		"null files":         `{"files":null,"digest":"` + digest + `","assetIdentity":"assets"}`,
		"indented":           strings.Replace(string(good), `{"files":[`, `{"files": [`, 1),
		"tampered content":   marshal(wireExportSnapshot{Files: tampered, Digest: digest, AssetIdentity: "assets"}),
		"wrong digest":       marshal(wireExportSnapshot{Files: wire, Digest: strings.Repeat("0", 64), AssetIdentity: "assets"}),
		"size mismatch":      marshal(wireExportSnapshot{Files: wrongSize, Digest: digest, AssetIdentity: "assets"}),
		"sha256 mismatch":    marshal(wireExportSnapshot{Files: wrongSum, Digest: digest, AssetIdentity: "assets"}),
		"symlink mode":       marshal(wireExportSnapshot{Files: wrongMode, Digest: digest, AssetIdentity: "assets"}),
		"too many files":     marshal(wireExportSnapshot{Files: many, Digest: digest, AssetIdentity: "assets"}),
		"field order":        strings.Replace(string(good), `,"digest":`, `,"assetIdentity":"assets","digest":`, 1),
		"escaped base64":     strings.Replace(string(good), `"content":"YWxwaGE="`, `"content":"YWxwaGE\u003d"`, 1),
		"content not base64": strings.Replace(string(good), `"content":"YWxwaGE="`, `"content":"YWxwaGE*"`, 1),
	} {
		if raw == string(good) {
			t.Fatal(name, "did not change the snapshot")
		}
		if _, err := readExportSnapshot(strings.NewReader(raw), t.TempDir()); err == nil {
			t.Error(name, "accepted")
		}
	}

	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(good))}, nil
	})
	if _, err := rt.savedExport(t.Context(), "export-check", map[string]any{"sourceDigest": strings.Repeat("0", 64), "assetIdentity": "assets"}); err == nil {
		t.Fatal("snapshot for another preview accepted")
	}
	if _, err := rt.savedExport(t.Context(), "export-check", map[string]any{"sourceDigest": digest, "assetIdentity": "other"}); err == nil {
		t.Fatal("snapshot with other assets accepted")
	}
}

func TestExportApplyStreamsSnapshotAndBlobs(t *testing.T) {
	pinned, total := authoredWorkspace(t, 4, 1<<20)
	files, digest, err := capturePinnedFiles(pinned, true, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	snapshot := snapshotBytes(t, &exportCapture{files: files, digest: digest, assetIdentity: "assets"})
	blobs := map[[32]byte]bool{}
	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /internal/agent-imports/exports/snapshots/export-big":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(snapshot))}, nil
		case "POST /repos/author/sample/git/blobs":
			if r.GetBody == nil {
				t.Fatal("blob upload cannot be retried")
			}
			retry, err := r.GetBody()
			if err != nil {
				return nil, err
			}
			h := sha256.New()
			n, err := io.Copy(h, retry)
			if err != nil || n != r.ContentLength {
				t.Error("blob body length", n, r.ContentLength, err)
			}
			blobs[[32]byte(h.Sum(nil))] = true
			return exportResponse(201, map[string]string{"sha": strings.Repeat("b", 40)})
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		return exportResponse(500, nil)
	})
	var snap *exportCapture
	allocated := allocatedDuring(func() {
		snap, err = rt.savedExport(t.Context(), "export-big", map[string]any{"sourceDigest": digest, "assetIdentity": "assets"})
		for _, f := range snap.files {
			if _, postErr := rt.postBlob(t.Context(), "https://api.github.com/repos/author/sample", "fixture", f); postErr != nil {
				err = postErr
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if allocated > total/4 {
		t.Fatalf("applying a %d byte workspace allocated %d bytes", total, allocated)
	}
	for _, f := range files {
		content, err := os.ReadFile(f.staged)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"content": content, "encoding": "base64"})
		if !blobs[sha256.Sum256(body)] {
			t.Fatal("blob body for", f.Path, "differs from the marshaled request")
		}
	}
}
