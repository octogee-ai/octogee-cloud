package projects

import (
	"crypto/sha512"
	"encoding/base64"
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
	c := BuiltInSeedCatalog()
	if err := validateSeedCatalog(c); err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("OCTOGEE_PROJECT_SEED_CATALOG"); path != "" {
		loaded, err := LoadSeedCatalog(path)
		if err != nil {
			t.Fatal(err)
		}
		c = loaded
	}
	if len(c.Docs) != 7 {
		t.Fatalf("expected 7 project types, got %d", len(c.Docs))
	}
	for kind := range c.Docs {
		for _, recipe := range []string{"static-site", "vite-static", "astro-static"} {
			docs, starter := c.render("alice", "testapp", "A {{name}}", "", kind, recipe, "2026-01-02")
			if len(docs) != 7 || !strings.Contains(docs[0].Content, "A {{name}}") || !strings.Contains(docs[0].Content, "Describe your project in one sentence.") {
				t.Fatalf("bad docs render for %s/%s: %d docs", kind, recipe, len(docs))
			}
			for _, d := range docs {
				if !strings.Contains(d.Content, "A {{name}}") {
					t.Fatalf("%s/%s file %s missing project name", kind, recipe, d.Path)
				}
			}
			if recipe == "vite-static" {
				if len(starter) != 3 || !strings.Contains(starter[0].Content, `"name": "testapp"`) || !strings.Contains(starter[1].Content, `"name": "testapp"`) || starter[2].Encoding != "base64" {
					t.Fatalf("bad vite-static starter for %s: %d files", kind, len(starter))
				}
				raw, err := base64.StdEncoding.DecodeString(starter[2].Content)
				if err != nil {
					t.Fatal(err)
				}
				sum := sha512.Sum512(raw)
				wantIntegrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
				if !strings.Contains(starter[1].Content, wantIntegrity) {
					t.Fatalf("vite-static lockfile integrity mismatch")
				}
			} else if len(starter) != 0 {
				t.Fatalf("expected empty starter for %s/%s, got %d", kind, recipe, len(starter))
			}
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
