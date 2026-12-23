package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

type syncStore struct{ *mockPlatformStore }

func (s syncStore) PatchWorkspaceProject(_ context.Context, slug, pid string, patch map[string]any, _ string) error {
	s.projs[slug+"/"+pid].RepoSource = agentObject(patch["repoSource"])
	return nil
}

// testSyncer stands in for the Git work: it reports the conflict it was
// given until the caller answers for the same branch head.
type testSyncer struct {
	head      string
	conflicts []string
	calls     []hosts.GithubCheckpointSync
	pushed    int
}

func (s *testSyncer) SyncCheckpoint(_ context.Context, in hosts.GithubCheckpointSync, token string, check func() error) (hosts.GithubSyncResult, error) {
	s.calls = append(s.calls, in)
	if token != "fixture" {
		return hosts.GithubSyncResult{}, hosts.ErrCheckpointChanged
	}
	if len(s.conflicts) > 0 && (in.Prefer == "" || in.Head != s.head) {
		return hosts.GithubSyncResult{Head: s.head, Conflicts: s.conflicts}, nil
	}
	if err := check(); err != nil {
		return hosts.GithubSyncResult{}, err
	}
	s.pushed++
	return hosts.GithubSyncResult{Head: in.Upstream, Merged: in.Prefer != ""}, nil
}

func TestGithubSync(t *testing.T) {
	id := strings.Repeat("a", 32)
	base, next, head := strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	upstream, repository, access := base, "15", 200
	branch, reads := "main", 0
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/acme/demo":
			return projectResponse(access, `{"id":`+repository+`,"default_branch":"main"}`), nil
		case "GET /repos/acme/demo/git/ref/heads/" + branch:
			reads++
			return projectResponse(access, `{"ref":"refs/heads/`+branch+`","object":{"type":"commit","sha":"`+upstream+`"}}`), nil
		case "GET /repos/acme/demo/git/ref/heads/main":
			return projectResponse(404, `{"message":"Not Found"}`), nil
		case "GET /repos/acme/demo/commits/main":
			t.Error("a short name also matches a tag")
			return projectResponse(200, `{"sha":"`+upstream+`"}`), nil
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			return projectResponse(404, ""), nil
		}
	})
	store, d := projectFixture(t, transport)
	p := store.projs["team/app"]
	p.RepoSource = map[string]any{"provider": "github", "owner": "acme", "repo": "demo", "workingCopy": map[string]any{"ready": true, "repositoryId": 15, "id": id, "baseBranch": "main", "baseCommit": base, "pullRequestUrl": "https://github.com/acme/demo/pull/4"}}
	syncer := &testSyncer{head: head}
	d.Store, d.Syncer = syncStore{store}, syncer
	d.ReadFreshToken = func(context.Context, string, string) (string, string, error) { return "fixture", "", nil }
	d.Github = projects.NewGithubClient(&http.Client{Transport: transport})
	h := NewPlatformStateAPIHandler(d)
	request := func(from, resolve string) string {
		return `{"actorUid":"u1","checkoutId":"` + id + `","baseCommit":"` + from + `"` + resolve + `}`
	}
	call := func(body string, code int) map[string]any {
		t.Helper()
		r := productCall(h, "POST", "/workspaces/team/projects/app/github-sync", body)
		var out map[string]any
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		if r.Code != code {
			t.Fatalf("got %d %s, want %d", r.Code, r.Body, code)
		}
		return out
	}
	recorded := func() any { return agentObject(p.RepoSource["workingCopy"])["baseCommit"] }

	for body, want := range map[string]int{
		"{}": 400,
		request(base, `,"resolve":{"prefer":"force","head":"`+head+`","upstream":"`+next+`"}`): 400,
		strings.Replace(request(base, ""), "u1", "u2", 1):                                      403,
		request(next, ""): 409,
	} {
		call(body, want)
	}
	if out := call(request(base, ""), 200); out["state"] != "current" || len(syncer.calls) != 0 {
		t.Fatalf("an unchanged upstream must not touch the project: %v", out)
	}

	repository = "16"
	call(request(base, ""), 409)
	if reads != 1 {
		t.Fatal("a replaced repository must be refused before its branch is read, even at the recorded commit")
	}
	repository, branch, upstream = "15", "other", next
	call(request(base, ""), 409)
	if len(syncer.calls) != 0 || recorded() != base {
		t.Fatal("a deleted branch must not be replaced by a tag of the same name")
	}
	branch = "main"

	if out := call(request(base, ""), 200); out["state"] != "updated" || out["head"] != next || recorded() != next || syncer.pushed != 1 {
		t.Fatalf("a new upstream commit must move the project and its recorded base: %v base=%v", out, recorded())
	}
	if agentObject(p.RepoSource["workingCopy"])["pullRequestUrl"] != "https://github.com/acme/demo/pull/4" {
		t.Error("sync dropped the rest of the working copy record")
	}
	call(request(base, ""), 409)

	upstream = strings.Repeat("e", 40)
	syncer.conflicts = []string{"src/app.js", "bad\x1bname"}
	asked := call(request(next, ""), 200)
	if asked["state"] != "conflict" || asked["head"] != head || asked["fileCount"] != float64(2) || len(asked["files"].([]any)) != 1 || asked["resolvable"] != true || recorded() != next || syncer.pushed != 1 {
		t.Fatalf("a conflict must ask and change nothing: %v", asked)
	}
	answer := func(seenHead, seenUpstream string) string {
		return request(next, `,"resolve":{"prefer":"project","head":"`+seenHead+`","upstream":"`+seenUpstream+`"}`)
	}
	for _, stale := range []string{answer(head, next), answer(next, upstream)} {
		if out := call(stale, 200); out["state"] != "conflict" || syncer.pushed != 1 {
			t.Fatalf("an answer to an older conflict must ask again: %v", out)
		}
	}
	if out := call(answer(head, upstream), 200); out["state"] != "updated" || out["merged"] != true || recorded() != upstream || syncer.pushed != 2 {
		t.Fatalf("the owner's answer must resolve the conflict it was given for: %v", out)
	}

	syncer.conflicts = nil
	current := upstream
	upstream = strings.Repeat("f", 40)
	repository = "16"
	call(request(current, ""), 409)
	repository, access = "15", 404
	call(request(current, ""), 422)
	if recorded() != current || syncer.pushed != 2 {
		t.Fatal("a replaced or unreachable repository must not move the project")
	}
}
