package edgeroutes

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type exportTransport func(*http.Request) (*http.Response, error)

func (fn exportTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func exportResponse(status int, value any) (*http.Response, error) {
	b, err := json.Marshal(value)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(b)))}, err
}
func exportFixture(t *testing.T, root string, fn exportTransport) *defaultAgentExportRuntime {
	t.Helper()
	token := filepath.Join(t.TempDir(), "projected")
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH" || k == "OCTOGEE_API_SA_TOKEN_PATH" {
			return token
		}
		if k == "GATEWAY_ID" {
			return "shared-a"
		}
		if k == "CUSTOMERS_DIR" {
			return root
		}
		return ""
	}
	return &defaultAgentExportRuntime{getenv: getenv, store: &httpAgentImportStore{httpClient: &http.Client{Transport: fn}, baseURL: "https://broker.invalid", tokenPath: token, getenv: getenv, gatewayID: "shared-a"}}
}
func TestExportReconcileLostReply(t *testing.T) {
	expected := strings.Repeat("f", 40)
	id := "export-retry"
	old := map[string]any{"kind": "authored-agent-export", "id": id, "source": map[string]any{"agentId": "octogee-alice-coach"}, "destination": map[string]any{"owner": "author", "repo": "sample", "branch": "main", "head": strings.Repeat("a", 40), "tree": strings.Repeat("b", 40)}, "createdAt": "2001-01-01T00:00:00Z", "uid": "u", "slug": "alice", "gatewayId": "shared-a", "sourceDigest": "old", "assetIdentity": "old", "changes": []any{}}
	hash, _ := ExportDigest(old)
	old["status"], old["expectedCommit"], old["approvalHash"] = "publishing", expected, hash
	var written map[string]any
	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /internal/agent-imports/exports/records/" + id:
			return exportResponse(200, old)
		case "GET /internal/agent-imports/github/token":
			return exportResponse(200, map[string]string{"token": "fixture"})
		case "GET /repos/author/sample":
			return exportResponse(200, map[string]any{"default_branch": "main", "permissions": map[string]bool{"push": true}})
		case "GET /repos/author/sample/git/ref/heads/main":
			return exportResponse(200, map[string]any{"object": map[string]string{"sha": expected}})
		case "PUT /internal/agent-imports/exports/records/" + id:
			if err := json.NewDecoder(r.Body).Decode(&written); err != nil {
				t.Fatal(err)
			}
			return exportResponse(204, nil)
		default:
			t.Fatalf("unexpected work after publication %q", r.URL.Path)
			return nil, nil
		}
	})
	_, err := rt.Apply(t.Context(), id, hash)
	if err != nil || written["status"] != "complete" || written["commitUrl"] != "https://github.com/author/sample/commit/"+expected {
		t.Fatal(err, written)
	}
}

func TestExportPublication(t *testing.T) {
	root := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "alice")
	check(os.MkdirAll(filepath.Join(dir, ".git"), 0700))
	check(os.WriteFile(filepath.Join(dir, "README.md"), []byte("authored"), 0600))
	check(os.WriteFile(filepath.Join(dir, "openclaw.json"), []byte("{}"), 0600))
	const agent = "octogee-alice-coach"
	src := map[string]any{"uid": "u", "slug": "alice", "gatewayId": "shared-a", "epoch": 1, "agentId": agent, "project": nil}
	var record map[string]any
	var snap AgentExportSnapshot
	var id string
	var events []string
	var stale, corrupt, block, skipPatch, changed bool
	head, expected := strings.Repeat("a", 40), strings.Repeat("c", 40)
	image := []byte{1, 2, 3}
	digest := fmt.Sprintf("%x", sha256.Sum256(image))
	sum := md5.Sum(image)
	imagePath := "customers/alice/.objects/" + digest
	rt := exportFixture(t, root, func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/internal/agent-imports")
		decode := func(dst any) { t.Helper(); check(json.NewDecoder(r.Body).Decode(dst)) }
		switch r.Method + " " + path {
		case "POST /exports/authorize":
			return exportResponse(200, src)
		case "GET /github/token":
			return exportResponse(200, map[string]any{"token": "fixture"})
		case "POST /internal/fleet/blob/manifest/read-url":
			return exportResponse(200, workspace.SignedBlobURL{URL: "https://storage.googleapis.com/manifest", Method: "GET", GCSPath: "customers/alice/.files/manifest.json"})
		case "GET /manifest":
			return exportResponse(200, workspace.Manifest{"assets/image.png": {Type: "blob", Size: 3, SHA256: digest, GCSPath: imagePath, UploadedAt: "2026-01-01T00:00:00Z", MimeType: "image/png"}})
		case "POST /internal/fleet/blob/materialization/read-url":
			var request map[string]any
			decode(&request)
			if request["sha256"] != digest || request["workspace"] != true || request["path"] != "assets/image.png" {
				t.Fatal(request)
			}
			return exportResponse(200, workspace.BlobMaterialization{Generation: "3", Size: 3, MD5Hash: base64.StdEncoding.EncodeToString(sum[:]), Download: workspace.SignedBlobURL{URL: "https://storage.googleapis.com/image", Method: "GET", GCSPath: imagePath}})
		case "GET /image":
			gen := "3"
			if stale {
				gen = "4"
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"X-Goog-Generation": {gen}}, Body: io.NopCloser(strings.NewReader(string(image)))}, nil
		case "GET /repos/author/sample":
			return exportResponse(200, map[string]any{"default_branch": "main", "permissions": map[string]bool{"push": true}})
		case "GET /repos/author/sample/git/ref/heads/main":
			actual := head
			if changed {
				actual = strings.Repeat("e", 40)
			}
			return exportResponse(200, map[string]any{"object": map[string]string{"sha": actual}})
		case "GET /repos/author/sample/git/commits/" + head:
			return exportResponse(200, map[string]any{"tree": map[string]string{"sha": head}})
		case "GET /repos/author/sample/git/trees/" + head:
			return exportResponse(200, map[string]any{"tree": []any{map[string]string{"path": "README.md", "type": "blob", "mode": "100644"}}})
		case "GET /exports/records/" + id:
			return exportResponse(200, record)
		case "PUT /exports/snapshots/" + id:
			decode(&snap)
			return exportResponse(204, nil)
		case "GET /exports/snapshots/" + id:
			if corrupt {
				tmp := snap
				tmp.Files = nil
				return exportResponse(200, tmp)
			}
			return exportResponse(200, snap)
		case "POST /repos/author/sample/git/blobs", "POST /repos/author/sample/git/trees", "POST /repos/author/sample/git/commits":
			events = append(events, "post")
			return exportResponse(201, map[string]string{"sha": expected})
		case "PATCH /repos/author/sample/git/refs/heads/main":
			var body map[string]any
			decode(&body)
			if record["status"] != "publishing" || body["sha"] != record["expectedCommit"] || body["force"] != false {
				t.Fatal(body, record)
			}
			events = append(events, "patch")
			if skipPatch {
				return exportResponse(200, nil)
			}
			head = expected
			return nil, io.ErrUnexpectedEOF
		}
		if strings.HasPrefix(path, "/exports/records/") && r.Method == "PUT" {
			var next map[string]any
			decode(&next)
			if block && next["status"] == "publishing" {
				return exportResponse(503, map[string]string{"error": "busy"})
			}
			record = next
			id = record["id"].(string)
			events = append(events, record["status"].(string))
			return exportResponse(204, nil)
		}
		t.Fatalf("Unexpected request %s %s", r.Method, path)
		return nil, nil
	})
	stale = true
	if _, err := rt.Preview(t.Context(), agent, "author", "sample"); err == nil || !strings.Contains(err.Error(), "generation changed") {
		t.Fatal(err)
	}
	stale = false
	bin, err := exec.LookPath("gitleaks")
	if err != nil {
		t.Skip("complete capture requires gitleaks")
	}
	rt.gitleaksBin = bin
	rt.gitleaksConfig, err = filepath.Abs("../../../agent-import-gitleaks.toml")
	check(err)
	_, err = rt.Preview(t.Context(), agent, "author", "sample")
	check(err)
	if len(snap.Files) != 2 || snap.Files[1].SHA256 != digest || snap.Files[0].Path != "README.md" {
		t.Fatal(snap)
	}
	apply := func() error { _, err := rt.Apply(t.Context(), id, record["approvalHash"].(string)); return err }
	src["epoch"] = 2
	if err := apply(); err == nil || !strings.Contains(err.Error(), "authority changed") {
		t.Fatal(err)
	}
	src["epoch"] = 1
	corrupt = true
	if err := apply(); err == nil || !strings.Contains(err.Error(), "snapshot changed") {
		t.Fatal(err)
	}
	corrupt = false
	changed = true
	if err := apply(); err == nil || !strings.Contains(err.Error(), "destination changed") {
		t.Fatal(err)
	}
	changed = false
	if len(events) != 1 {
		t.Fatal(events)
	}
	block = true
	if err := apply(); err == nil || record["status"] != "previewed" {
		t.Fatal(err, events)
	}
	block = false
	events = nil
	skipPatch = true
	if err := apply(); err == nil || record["status"] != "publishing" {
		t.Fatal(err, events)
	}
	skipPatch = false
	check(apply())
	check(apply())
	if strings.Join(events, ",") != "post,post,post,post,publishing,patch,patch,complete" {
		t.Fatal(events)
	}
}
func TestExportProjectDeletedMaterializedAsset(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "demo")
	prefix := "customers/alice/projects/demo"
	manifest := workspace.Manifest{"photo.png": {Size: 3, Type: "blob", GCSPath: prefix + "/photo.png", MimeType: "image/png", UploadedAt: "2026-01-01T00:00:00Z"}}
	write := func(name string, data any) {
		b, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, ".files", "manifest.json"), manifest)
	const checkout = "84dd0a39-935d-4ca2-a9b8-29441ccd3930"
	write(filepath.Join(dir, ".git", "octogee-checkout.json"), map[string]any{"version": 1, "id": checkout})
	write(filepath.Join(base, ".octogee-state", "demo.assets.json"), map[string]any{"files": manifest, "prefix": prefix, "version": 1, "identity": checkout})
	assets, err := readExportAssets(t.Context(), nil, dir, "alice", "demo")
	if err != nil || len(assets.Deleted) != 1 || assets.Deleted[0] != "photo.png" {
		t.Fatal(err, assets)
	}
	files, err := mergeExportAssets(t.Context(), nil, "alice", "demo", t.TempDir(), nil, assets)
	if err != nil || len(files) != 0 {
		t.Fatal(err, files)
	}
	write(filepath.Join(dir, ".git", "octogee-checkout.json"), map[string]any{"version": 1, "id": "4f2bf46c-378b-400d-80f7-aba463bb8c9d"})
	if assets, err := readExportAssets(t.Context(), nil, dir, "alice", "demo"); err != nil || len(assets.Deleted) != 0 {
		t.Fatal("new checkout inherited stale deletions", assets, err)
	}
}

func TestExportFileDigest(t *testing.T) {
	for _, files := range [][]AgentExportFile{nil, {}, {{Content: "YWJj", Mode: "100755", Path: "a&b", SHA256: "sha", Size: 3}, {Content: "ZGVm", Mode: "100644", Path: "b", SHA256: "sha2", Size: 3}}} {
		raw, err := CanonicalExportJSON(files)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ExportDigest(files)
		if err != nil || got != fmt.Sprintf("%x", sha256.Sum256(raw)) {
			t.Fatal(err, got, string(raw))
		}
	}
}
