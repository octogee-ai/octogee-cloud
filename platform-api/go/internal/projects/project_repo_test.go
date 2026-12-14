package projects

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
)

func TestProjectSeedCatalog(t *testing.T) {
	path := os.Getenv("OCTOGEE_PROJECT_SEED_CATALOG")
	if path == "" {
		t.Skip("set OCTOGEE_PROJECT_SEED_CATALOG to the build output of project-seeds.mjs")
	}
	c, err := LoadSeedCatalog(path)
	if err != nil {
		t.Fatal(err)
	}
	for kind := range c.Docs {
		docs, starter := c.render("alice", "testapp", "A {{name}}", "", kind, "vite-static", "2026-01-02")
		if len(docs) != 7 || len(starter) != 3 || !strings.Contains(docs[0].Content, "A {{name}}") || !strings.Contains(starter[0].Content, `"name": "testapp"`) || starter[2].Encoding != "base64" {
			t.Fatalf("bad render for %s: %d docs and %d starter files", kind, len(docs), len(starter))
		}
	}
}

func TestProjectRepoRepair(t *testing.T) {
	for _, tc := range []struct {
		mode                   string
		wantCreated, wantError bool
		writes                 int
	}{
		{"create", true, false, 2}, {"race", false, true, 0}, {"replaced", false, true, 0}, {"wrong-visibility", false, true, 0}, {"partial-starter", false, false, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			commits := 0
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				const repo = "/api/v1/repos/alice/app"
				switch r.Method + " " + r.URL.Path {
				case "GET " + repo:
					if tc.mode == "create" || tc.mode == "race" {
						w.WriteHeader(404)
						return
					}
					fmt.Fprintf(w, `{"id":81,"full_name":"alice/app","private":%t,"default_branch":"main"}`, tc.mode != "wrong-visibility")
				case "POST /api/v1/orgs/alice/repos":
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["private"] != true || body["default_branch"] != "main" || body["auto_init"] != true {
						t.Error(body)
					}
					if tc.mode == "race" {
						w.WriteHeader(409)
						return
					}
					w.WriteHeader(201)
					fmt.Fprint(w, `{"id":81,"full_name":"alice/app"}`)
				case "GET " + repo + "/contents/README.md":
					fmt.Fprint(w, `{"sha":"edited"}`)
				case "GET " + repo + "/contents/package.json":
					if tc.mode == "partial-starter" {
						fmt.Fprint(w, `{"sha":"edited"}`)
						return
					}
					w.WriteHeader(404)
				case "GET " + repo + "/contents/DECISIONS.md", "GET " + repo + "/contents/vendor/archive.tgz":
					w.WriteHeader(404)
				case "POST " + repo + "/contents":
					var b struct {
						Files []struct{ Operation, Path, Content string }
					}
					if json.NewDecoder(r.Body).Decode(&b) != nil || len(b.Files) == 0 {
						t.Error("missing commit files")
						w.WriteHeader(500)
						return
					}
					for _, f := range b.Files {
						if f.Path == "README.md" || f.Operation != "create" || f.Path == "vendor/archive.tgz" && f.Content != "YWJj" {
							t.Error("unsafe seed", f)
						}
					}
					commits++
					w.WriteHeader(201)
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer mock.Close()
			g, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: mock.URL + "/api/v1", Token: func() string { return "fixture" }})
			if err != nil {
				t.Fatal(err)
			}
			p := &PlatformStateProjectsStore{GitHost: g}
			seed := ProjectSeed{Retry: true, Visibility: "private", Docs: []ProjectStarterFile{{Path: "README.md"}, {Path: "DECISIONS.md", Content: "text"}}, Starter: []ProjectStarterFile{{Path: "package.json", Content: "{}"}, {Path: "vendor/archive.tgz", Content: "YWJj", Encoding: "base64"}}}
			id := int64(42)
			if tc.mode == "replaced" {
				seed.ExpectedID = &id
			}
			got, created, err := p.EnsureProjectRepo(t.Context(), "alice", "app", seed)
			if tc.wantError != (err != nil) || created != tc.wantCreated || err == nil && got != 81 || commits != tc.writes {
				t.Fatalf("repo=%d, created=%t, commits=%d, error=%v", got, created, commits, err)
			}
		})
	}
}
