package internalroutes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

type testPublisher struct{ pushed int }

func (p *testPublisher) PublishCheckpoint(_ context.Context, in hosts.GithubCheckpointExport, token string, check func() error) error {
	if in.PrivateID != 71 || token != "fixture" {
		return hosts.ErrCheckpointChanged
	}
	if err := check(); err != nil {
		return err
	}
	p.pushed++
	return nil
}

func TestGithubExport(t *testing.T) {
	id := strings.Repeat("a", 32)
	base := strings.Repeat("b", 40)
	commit := strings.Repeat("c", 40)
	branch := "octogee-" + id
	upstream := base
	pulls := "[]"
	creates, number := 0, 3
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/repos/team/github_checkpoint_" + id:
			return projectResponse(200, `{"id":71}`), nil
		case "GET /api/v1/repos/team/github_checkpoint_" + id + "/branches/" + branch:
			return projectResponse(200, `{"commit":{"id":"`+commit+`"}}`), nil
		case "GET /repos/acme/demo":
			return projectResponse(200, `{"id":15,"default_branch":"main"}`), nil
		case "GET /repos/acme/demo/pulls":
			if r.URL.Query().Get("head") != "acme:"+branch || r.URL.Query().Get("base") != "main" || r.URL.Query().Get("state") != "open" {
				t.Error("wrong PR query")
			}
			return projectResponse(200, pulls), nil
		case "GET /repos/acme/demo/commits/main":
			return projectResponse(200, `{"sha":"`+upstream+`"}`), nil
		case "POST /repos/acme/demo/pulls":
			creates++
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), `"draft":true`) || !strings.Contains(string(raw), branch) {
				t.Error("expected draft")
			}
			number++
			pulls = fmt.Sprintf(`[{"state":"open","number":%d}]`, number)
			return projectResponse(502, ""), nil
		default:
			t.Errorf("unexpected path %s", r.URL)
			return projectResponse(404, ""), nil
		}
	})
	store, d := projectFixture(t, transport)
	p := store.projs["team/app"]
	p.RepoSource = map[string]any{"provider": "github", "owner": "acme", "repo": "demo", "workingCopy": map[string]any{"ready": true, "repositoryId": 15, "id": id, "baseBranch": "main", "baseCommit": base}}
	publisher := &testPublisher{}
	d.Publisher = publisher
	d.ReadFreshToken = func(context.Context, string, string) (string, string, error) { return "fixture", "", nil }
	d.Github = projects.NewGithubClient(&http.Client{Transport: transport})
	h := NewPlatformStateAPIHandler(d)
	body := `{"actorUid":"u1","repoId":71,"checkoutId":"` + id + `","baseCommit":"` + base + `","commit":"` + commit + `"}`
	check := func(body string, code int, expected string) {
		t.Helper()
		r := productCall(h, "POST", "/workspaces/team/projects/app/github-export", body)
		if r.Code != code || !strings.Contains(r.Body.String(), expected) {
			t.Fatalf("got %d %s", r.Code, r.Body)
		}
	}
	check("{}", 400, "invalid_export_request")
	check(strings.Replace(body, "u1", "u2", 1), 403, "project_owner_required")
	check(strings.Replace(body, id, strings.Repeat("d", 32), 1), 409, "checkpoint_changed")
	upstream = commit
	check(body, 409, "diverged")
	upstream = base
	if publisher.pushed != 0 {
		t.Error("stale checkpoint published")
	}
	check(body, 200, "https://github.com/acme/demo/pull/4")
	check(body, 200, "https://github.com/acme/demo/pull/4")
	if publisher.pushed != 2 || creates != 1 {
		t.Error("duplicate PR on retry")
	}
	direct := func(actor string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/team/app/github-pull-request", nil)
		req.SetPathValue("wid", "team")
		req.SetPathValue("pid", "app")
		rec := httptest.NewRecorder()
		d.ProjectPullRequest(rec, req, actor)
		if rec.Code != want {
			t.Fatalf("direct export: %d %s", rec.Code, rec.Body)
		}
	}
	direct("stranger", 403)
	direct("u1", 200)
	if publisher.pushed != 3 || creates != 1 {
		t.Fatal("expected reuse of the open pull request")
	}
	pulls = "[]"
	check(body, 200, "https://github.com/acme/demo/pull/5")
	if creates != 2 {
		t.Fatal("a merged or closed pull request must not block the next one")
	}
}
