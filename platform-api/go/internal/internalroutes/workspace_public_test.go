package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type fileFixture struct{ *mockPlatformStore }

func (s fileFixture) ListWorkspaceMembers(ctx context.Context, slug string) ([]platformstate.WorkspaceMember, error) {
	source, state, channel := "mattermost-general", "active", "general"
	return []platformstate.WorkspaceMember{{UID: "u2", WorkspaceSlug: slug, MattermostUserID: s.users["u2"].MattermostUserID, MattermostChannelID: &channel, CanonicalSource: &source, CanonicalState: &state}}, nil
}
func (s fileFixture) ListProjectMembers(ctx context.Context, slug, pid, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	if uid == "u2" {
		return []platformstate.WorkspaceProjectMember{{WorkspaceSlug: slug, ProjectSlug: pid, UID: uid}}, nil
	}
	return nil, nil
}

func fileCall(t *testing.T, h http.Handler, uid, method, path, body string, code int, want string) string {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if uid != "" {
		req = req.WithContext(middleware.WithAuthUser(req.Context(), middleware.AuthUser{UID: uid, WorkspaceSlug: "spoofed"}))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != code || !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("%s %s %s: %d %s", uid, method, path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func TestPublicWorkspace(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	store, d := projectFixture(t, func(r *http.Request) (*http.Response, error) {
		prefix := "/api/v1/repos/"
		p := strings.TrimPrefix(r.URL.Path, prefix)
		var repo string
		switch {
		case strings.HasPrefix(p, "alice/workspace"):
			repo = "alice/workspace"
		case strings.HasPrefix(p, "team/custom"):
			repo = "team/custom"
		case strings.HasPrefix(p, "team/github_checkpoint_"):
			repo = "team/github_checkpoint_" + id
		default:
			t.Error("unexpected repo", r.URL.Path)
		}
		if login := r.Header.Get("Sudo"); login != "ws-alice" && (repo != "team/custom" || login != "ws-bob") && (repo != "team/github_checkpoint_"+id || login != "ws-team") {
			t.Error("wrong account", login)
		}
		switch r.Method + " " + strings.TrimPrefix(p, repo) {
		case "GET ":
			return projectResponse(200, `{"default_branch":"main"}`), nil
		case "GET /branches":
			return projectResponse(200, `[{"name":"main"}]`), nil
		case "GET /contents/.files/manifest.json":
			return projectResponse(404, ""), nil
		case "GET /git/trees/main":
			return projectResponse(200, `{"tree":[{"type":"blob","path":"notes/a.md"},{"type":"blob","path":"src/x"},{"type":"blob","path":".git/config"}]}`), nil
		case "GET /contents":
			return projectResponse(200, `[{"path":"src","type":"dir"},{"path":"notes","type":"dir"},{"path":"README.md","type":"file"}]`), nil
		case "GET /contents/README.md":
			return projectResponse(200, `{"sha":"abc","content":"SGVsbG8=","encoding":"base64","type":"file"}`), nil
		case "GET /commits":
			return projectResponse(200, `[{"sha":"abc123","commit":{"message":"first\nsecond","author":{"name":"Alice"}}}]`), nil
		case "PUT /contents/README.md":
			var payload fileObject
			if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["content"] != "Q29udGVudA==" || payload["sha"] != "abc" {
				t.Error("bad write")
			}
			if strings.Contains(repo, "checkpoint") && payload["branch"] != "octogee-"+id {
				t.Error("lost checkpoint branch")
			}
			return projectResponse(200, `{"content":{"sha":"def"}}`), nil
		case "GET /contents/dataconnect/schema/schema.gql":
			return projectResponse(404, ""), nil
		case "POST /contents/dataconnect/schema/schema.gql":
			return projectResponse(201, `{"content":{"sha":"def"}}`), nil
		case "GET /issues", "GET /labels":
			return projectResponse(200, "[]"), nil
		case "GET /issues/1":
			return projectResponse(200, `{"number":1,"title":"Demo"}`), nil
		case "GET /issues/1/comments":
			return projectResponse(200, "[]"), nil
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		return projectResponse(404, ""), nil
	})
	d.Store = fileFixture{store}
	bob, mm := "bob", "user2"
	store.users["u2"] = &platformstate.PlatformUserRecord{UID: "u2", Slug: &bob, MattermostUserID: &mm}
	store.users["u3"] = &platformstate.PlatformUserRecord{UID: "u3", Slug: &bob}
	h := NewPublicWorkspaceHandler(d, nil)
	const save = `{"path":"README.md","content":"Content"}`
	for _, tc := range []struct {
		uid, method, url, body string
		code                   int
		want                   string
	}{
		{"", "GET", "/files?slug=alice", "", 401, ""},
		{"u1", "GET", "/branches?slug=alice", "", 200, "isDefault"},
		{"u2", "GET", "/files?slug=alice", "", 200, "README.md"},
		{"u2", "GET", "/tree?slug=alice", "", 200, "notes/a.md"},
		{"u2", "GET", "/files?slug=alice&path=src", "", 403, ""},
		{"u2", "GET", "/file?slug=alice&path=README.md", "", 200, "Hello"},
		{"u2", "GET", "/file?slug=alice&path=notes/sub/doc.md", "", 403, ""},
		{"u3", "GET", "/file?slug=alice&path=README.md", "", 403, ""},
		{"u1", "GET", "/file?slug=alice&path=.git/config", "", 403, ""},
		{"u2", "POST", "/files/commits?slug=alice", `{"entries":[{"path":"README.md"}]}`, 200, `"message":"first"`},
		{"u2", "POST", "/files/commits?slug=alice", `{"entries":[{"path":"private.md"}]}`, 403, ""},
		{"u2", "POST", "/save?slug=alice", save, 200, "def"},
		{"u2", "POST", "/save?slug=alice", `{"path":"src/test.md","content":"test"}`, 403, "PATH_NOT_WRITABLE"},
		{"u1", "POST", "/save?slug=alice", `{"path":"dataconnect/schema/schema.gql","content":"type Note @table { text: String! }"}`, 200, "def"},
		{"u1", "POST", "/save?slug=alice", `{"path":"logo.png","content":"x"}`, 400, "NOT_TEXT"},
		{"u1", "POST", "/upload?slug=alice", `{"files":[{"path":".git/config","content":"test"}]}`, 200, "blocked"},
		{"u2", "GET", "/file?slug=team&project=app&path=README.md", "", 200, "Hello"},
		{"u3", "GET", "/file?slug=team&project=app&path=README.md", "", 403, ""},
		{"u1", "GET", "/issues?slug=team&project=app", "", 200, "labels"},
		{"u1", "GET", "/issues/1?slug=team&project=app", "", 200, "comments"},
		{"u1", "GET", "/issues?slug=alice", "", 403, "PROJECT_ONLY"},
		{"u2", "PATCH", "/issues/1/move?slug=team&project=app", `{"status":"invalid"}`, 400, ""},
	} {
		result := fileCall(t, h, tc.uid, tc.method, tc.url, tc.body, tc.code, tc.want)
		if tc.uid == "u2" && tc.code == 200 && strings.Contains(result, "src") {
			t.Error("member saw private files")
		}
	}
	p := store.projs["team/app"]
	p.RepoSource = fileObject{"provider": "github", "workingCopy": fileObject{"id": id, "ready": true}}
	fileCall(t, h, "u1", "POST", "/save?slug=team&project=app", save, 200, "def")
	fileCall(t, h, "u2", "POST", "/save?slug=team&project=app", save, 403, "checkpoint")
	archive := "archived"
	p.CommercialLifecycleStatus = &archive
	fileCall(t, h, "u1", "POST", "/save?slug=team&project=app", save, 409, "project_archived")
}

func TestWorkspaceAssetBinding(t *testing.T) {
	valid := `{"a.pdf":{"type":"blob","gcsPath":"customers/alice/a.pdf","size":1,"mimeType":"application/pdf","uploadedAt":"date"}}`
	if _, err := parseWorkspaceManifest("customers/alice", []byte(valid)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"customers/bob/a.pdf", "customers/alice/b.pdf", "customers/alice/.objects/invalid"} {
		if _, err := parseWorkspaceManifest("customers/alice", []byte(strings.Replace(valid, "customers/alice/a.pdf", bad, 1))); err == nil {
			t.Errorf("allowed redirected asset %s", bad)
		}
	}
}

func TestPublicWorkspaceGiteaForbiddenMapsTo403(t *testing.T) {
	store, d := projectFixture(t, func(r *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/team/custom")
		switch r.Method + " " + p {
		case "GET /contents/public/index.html":
			return projectResponse(404, ""), nil
		case "POST /contents/public/index.html":
			return projectResponse(403, `{"message":"user does not have write access"}`), nil
		case "GET /issues/8":
			return projectResponse(200, `{"number":8,"title":"Card","labels":[]}`), nil
		case "GET /labels":
			return projectResponse(200, `[{"id":12,"name":"status:todo"},{"id":13,"name":"status:doing"},{"id":14,"name":"status:review"}]`), nil
		case "POST /issues/8/labels":
			return projectResponse(403, `{"message":"user does not have write access"}`), nil
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return projectResponse(404, ""), nil
		}
	})
	d.Store = fileFixture{store}
	bob, mm := "bob", "user2"
	store.users["u2"] = &platformstate.PlatformUserRecord{UID: "u2", Slug: &bob, MattermostUserID: &mm}
	h := NewPublicWorkspaceHandler(d, nil)
	fileCall(t, h, "u2", "POST", "/save?slug=team&project=app", `{"path":"public/index.html","content":"<h1>hi</h1>"}`, 403, "Repository permission denied")
	fileCall(t, h, "u2", "PATCH", "/issues/8/move?slug=team&project=app", `{"status":"review"}`, 403, "issue_provider_forbidden")
}
