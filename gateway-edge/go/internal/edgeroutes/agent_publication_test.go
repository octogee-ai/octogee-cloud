package edgeroutes

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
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
