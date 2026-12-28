package internalroutes

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func projectFixture(t *testing.T, transport rtFunc) (*mockPlatformStore, PlatformStateAPIDeps) {
	t.Helper()
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: &http.Client{Transport: transport}, Token: func() string { return "fixture" }})
	if err != nil {
		t.Fatal(err)
	}
	owner, name, state := "alice", "custom", "active"
	active, id := true, int64(42)
	store := &mockPlatformStore{
		users: map[string]*platformstate.PlatformUserRecord{"u1": {UID: "u1", Slug: &owner}},
		projs: map[string]*platformstate.WorkspaceProject{"team/app": {WorkspaceSlug: "team", ProjectSlug: "app", OwnerUID: "u1", OwnerActive: &active, ProvisioningState: &state, GiteaRepoID: &id, GiteaRepoName: &name}},
	}
	return store, PlatformStateAPIDeps{Store: store, GitHost: git}
}
func projectResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestProjectFiles(t *testing.T) {
	var project *platformstate.WorkspaceProject
	var changed bool
	store, d := projectFixture(t, func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "/contents") || r.Method != "GET" {
			if r.Header.Get("Sudo") != "ws-alice" {
				t.Error("wrong actor")
			}
		}
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /api/v1/user":
			return projectResponse(200, `{"id":8,"login":"ws-alice"}`), nil
		case "GET /api/v1/repos/team/custom":
			if changed {
				project.OwnerUID = "changed"
			}
			return projectResponse(200, `{"id":42,"owner":{"login":"team"},"name":"custom","permissions":{"push":true}}`), nil
		case "GET /api/v1/repos/team/custom/contents":
			return projectResponse(200, `[{"name":"doc","type":"dir","path":"doc"}]`), nil
		case "GET /api/v1/repos/team/custom/contents/doc/a%20b?ref=feature%2Fx":
			return projectResponse(200, `{"name":"a b","content":"aGk="}`), nil
		case "POST /api/v1/repos/team/custom/contents/README.md", "PUT /api/v1/repos/team/custom/contents/README.md":
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), `"content":"aGk="`) {
				t.Error("wrong content")
			}
			if r.Method == "PUT" {
				return projectResponse(409, "{}"), nil
			}
			return projectResponse(201, `{"content":{"sha":"abcd"}}`), nil
		default:
			t.Errorf("unexpected project request %v", r.URL)
			return projectResponse(404, ""), nil
		}
	})
	project = store.projs["team/app"]
	h := NewPlatformStateAPIHandler(d)
	check := func(method, path, body string, code int, key string) {
		t.Helper()
		r := productCall(h, method, "/workspaces/team/projects/app/"+path, body)
		if r.Code != code || !strings.Contains(r.Body.String(), key) {
			t.Fatalf("%s returned %d %s", path, r.Code, r.Body)
		}
	}
	check("GET", "files", "", 200, `"kind":"dir"`)
	check("GET", "files?path=doc/a+b&ref=feature%2Fx", "", 200, `"content":"hi"`)
	check("GET", "files?path=../foo", "", 400, "Path traversal")
	check("PUT", "files", `{"path":"README.md","content":"hi","message":"init","actorUid":"u1"}`, 200, `"sha":"abcd"`)
	check("PUT", "files", `{"path":"README.md","content":"hi","message":"patch","sha":"abcd"}`, 409, "file_conflict")
	check("PUT", "files", `{"path":"README.md","content":"hi","message":"patch","actorUid":"unknown"}`, 404, "unknown_actor")
	check("GET", "repository-access", "", 200, `"canWrite":true`)
	changed = true
	check("GET", "repository-access", "", 404, "not_found")
	project.RepoSource = map[string]any{"provider": "github"}
	check("PUT", "files", `{"path":"README.md","content":"hi","message":"init"}`, 409, "external_repo_not_supported")
}

func TestUnsafeProjectFilePathsNeverReachTheGitHost(t *testing.T) {
	_, d := projectFixture(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected project request %v", r.URL)
		return projectResponse(404, ""), nil
	})
	h := NewPlatformStateAPIHandler(d)
	for _, tc := range []struct {
		name, path, reason string
	}{
		{"300 accented characters", strings.Repeat("é", 300), "Path contains invalid characters"},
		{"501 ASCII characters", strings.Repeat("a", 501), "Path too long (max 500 chars)"},
		{"absolute", "/etc/passwd", "Absolute paths not allowed"},
		{"parent directory", "docs/../secrets", "Path traversal (..) not allowed"},
		{"null byte", "docs/\x00secret", "Null bytes not allowed"},
		{"empty segment", "docs//readme.md", "Double slashes not allowed"},
		{"backslash", `docs\readme.md`, "Backslashes not allowed"},
		{"angle brackets", "docs/<script>.md", "Path contains invalid characters"},
		{"spaces", "   ", "Path is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := productCall(h, "GET", "/workspaces/team/projects/app/files?path="+url.QueryEscape(tc.path), "")
			if r.Code != 400 || !strings.Contains(r.Body.String(), tc.reason) {
				t.Fatalf("GET files = %d %s, want 400 %q", r.Code, r.Body, tc.reason)
			}
		})
	}
}
