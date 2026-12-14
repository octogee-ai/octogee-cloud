package internalroutes

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

func TestProjectIssues(t *testing.T) {
	for _, provider := range []string{"gitea", "github"} {
		t.Run(provider, func(t *testing.T) {
			github := provider == "github"
			issue := `{"number":1,"title":"card","user":{"login":"alice"},"labels":[{"name":"bug"},{"name":"status:doing"}],"created_at":"date"}`
			pull := `{"number":2,"title":"not-issue","pull_request":{}}`
			comment := `{"id":3,"user":{"login":"bob"},"body":"hi"}`
			labels := `[{"id":11,"name":"bug"},{"id":12,"name":"status:todo"},{"id":13,"name":"status:doing"},{"id":14,"name":"status:review"}]`
			var sent string
			transport := rtFunc(func(r *http.Request) (*http.Response, error) {
				prefix := "/api/v1/repos/team/custom"
				if github {
					prefix = "/repos/octo/demo"
					if r.Header.Get("Authorization") != "Bearer fixture" {
						t.Error("GitHub request lacks owner identity")
					}
				} else if r.Header.Get("Sudo") != "ws-alice" {
					t.Error("Gitea request lacks actor")
				}
				if !strings.HasPrefix(r.URL.Path, prefix) {
					t.Error(r.URL.Path)
				}
				if r.Body != nil {
					raw, _ := io.ReadAll(r.Body)
					sent = string(raw)
				}
				switch r.Method + " " + strings.TrimPrefix(r.URL.Path, prefix) {
				case "GET /labels":
					return projectResponse(200, labels), nil
				case "GET /issues":
					return projectResponse(200, "["+issue+","+pull+"]"), nil
				case "GET /issues/1", "POST /issues", "PATCH /issues/1":
					return projectResponse(200, issue), nil
				case "GET /issues/2":
					return projectResponse(200, pull), nil
				case "GET /issues/1/comments":
					return projectResponse(200, "["+comment+"]"), nil
				case "POST /issues/1/comments":
					return projectResponse(201, comment), nil
				case "PUT /issues/1/labels", "POST /issues/1/labels", "DELETE /issues/1/labels/13", "DELETE /issues/1/labels/status:doing":
					return projectResponse(200, labels), nil
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					return projectResponse(404, ""), nil
				}
			})
			store, d := projectFixture(t, transport)
			if github {
				store.projs["team/app"].RepoSource = map[string]any{"provider": "github", "owner": "octo", "repo": "demo"}
				d.Github = projects.NewGithubClient(&http.Client{Transport: transport})
				d.ReadFreshToken = func(_ context.Context, uid, id string) (string, string, error) {
					if uid != "u1" || id != "github" {
						t.Fatal("wrong github identity")
					}
					return "fixture", "", nil
				}
			}
			h := NewPlatformStateAPIHandler(d)
			check := func(method, path, body string, code int, key string) {
				t.Helper()
				sent = ""
				r := productCall(h, method, "/workspaces/team/projects/app/issues"+path, body)
				if r.Code != code || !strings.Contains(r.Body.String(), key) || strings.Contains(r.Body.String(), "not-issue") {
					t.Fatalf("%s %s returned %d %s", method, path, r.Code, r.Body)
				}
			}
			check("GET", "", "", 200, `"assignees":[]`)
			check("GET", "/1", "", 200, `"author":"bob"`)
			check("POST", "/1/comments", `{"body":" hi "}`, 201, `"id":3`)
			if sent != `{"body":"hi"}` {
				t.Errorf("comment %s", sent)
			}
			check("POST", "/2/comments", `{"body":"hi"}`, 404, "not_found")
			check("POST", "", `{"title":"card","labels":["bug"],"status":"todo"}`, 201, `"number":1`)
			if !strings.Contains(sent, map[bool]string{true: `["status:todo","bug"]`, false: "[12,11]"}[github]) {
				t.Errorf("labels %s", sent)
			}
			check("PATCH", "/1", `{"labels":["bug","bug"]}`, 200, `"title":"card"`)
			if !strings.Contains(sent, map[bool]string{true: `["status:doing","bug"]`, false: "[13,11]"}[github]) {
				t.Errorf("preserve status %s", sent)
			}
			check("PATCH", "/1", `{"status":"done"}`, 200, `"title":"card"`)
			if sent != `{"state":"closed"}` {
				t.Errorf("close %s", sent)
			}
			check("PATCH", "/1", `{"labels":["status:done"]}`, 400, "invalid_issue_patch")
			check("POST", "", `{"title":" "}`, 400, "invalid_issue_input")
			check("PATCH", "/2", `{"status":"done"}`, 404, "not_found")
		})
	}
}
