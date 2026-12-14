package edgeroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func TestExportScanPastTheDeadlineIsRefusedPlainly(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	root := t.TempDir()
	dir := filepath.Join(root, "alice")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("authored"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanners := t.TempDir()
	slow := filepath.Join(scanners, "slow")
	broken := filepath.Join(scanners, "broken")
	if os.WriteFile(slow, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700) != nil || os.WriteFile(broken, []byte("#!/bin/sh\nexit 2\n"), 0o700) != nil {
		t.Fatal("write scanners")
	}
	src := map[string]any{"uid": "u", "slug": "alice", "gatewayId": "shared-a", "epoch": 1, "agentId": "octogee-alice-coach", "project": nil}
	rec := map[string]any{"kind": "authored-agent-export", "id": "export-scan", "uid": "u", "slug": "alice", "gatewayId": "shared-a", "source": src,
		"destination": map[string]any{"owner": "author", "repo": "sample", "branch": "main", "tree": strings.Repeat("b", 40), "head": strings.Repeat("a", 40)},
		"changes":     []any{}, "sourceDigest": "fixture", "assetIdentity": "fixture", "createdAt": time.Now().UTC().Format(time.RFC3339Nano)}
	approval, _ := ExportDigest(rec)
	rec["approvalHash"], rec["status"] = approval, "previewed"
	rt := exportFixture(t, root, func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/internal/agent-imports") {
		case "POST /exports/authorize":
			return exportResponse(200, src)
		case "GET /exports/records/export-scan":
			return exportResponse(200, rec)
		case "GET /github/token":
			return exportResponse(200, map[string]any{"token": "fixture"})
		case "POST /internal/fleet/blob/manifest/read-url":
			return exportResponse(200, workspace.SignedBlobURL{URL: "https://storage.googleapis.com/manifest", Method: "GET", GCSPath: "customers/alice/.files/manifest.json"})
		case "GET /manifest":
			return exportResponse(200, workspace.Manifest{})
		}
		t.Errorf("export continued past the scan: %s %s", r.Method, r.URL.Path)
		return exportResponse(500, nil)
	})
	h := NewAgentExportsHandler(AgentExportsConfig{
		LocalGatewayID: func() string { return "shared-a" },
		CreateRuntime:  func(string, string) AgentExportRuntime { return rt },
	})
	send := func(path, body string, deadline time.Duration) (int, map[string]string) {
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, WithGatewayID(req, "shared-a"))
		var out map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	leftovers := func() []os.DirEntry {
		entries, err := os.ReadDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}
	preview := `{"agentId":"octogee-alice-coach","owner":"author","repo":"sample"}`
	apply := `{"approvalHash":"` + approval + `"}`
	for _, route := range []struct{ path, body string }{{"/preview", preview}, {"/export-scan/apply", apply}} {
		rt.gitleaksBin = slow
		start := time.Now()
		code, body := send(route.path, route.body, time.Second)
		if time.Since(start) > 10*time.Second {
			t.Fatal(route.path, "scan outlived the request deadline")
		}
		if code != http.StatusUnprocessableEntity || body["error"] != "export_scan_timeout" || !strings.Contains(body["message"], "too large to scan in time") {
			t.Fatal(route.path, "scan past the deadline answered", code, body)
		}
		if left := leftovers(); len(left) != 0 {
			t.Fatal(route.path, "staged capture left behind", left[0].Name())
		}

		rt.gitleaksBin = broken
		if code, body := send(route.path, route.body, 30*time.Second); code != http.StatusServiceUnavailable || body["error"] != "export_unavailable" {
			t.Fatal(route.path, "failed scan no longer fails closed", code, body)
		}
		if left := leftovers(); len(left) != 0 {
			t.Fatal(route.path, "staged capture left behind", left[0].Name())
		}
	}
}
