package projects

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testVerifier(users map[string]middleware.AuthUser) middleware.TokenVerifier {
	return func(_ context.Context, tok string) (middleware.AuthUser, error) {
		u, ok := users[tok]
		if !ok {
			return middleware.AuthUser{}, errors.New("unauthorized")
		}
		return u, nil
	}
}

type fakeProjectsStore struct {
	users       map[string]*platformstate.PlatformUserRecord
	gateways    map[string]*platformstate.GatewayRoot
	workspaces  map[string]*platformstate.WorkspaceRecord
	projects    map[string]*platformstate.WorkspaceProject
	channels    []map[string]any
	archivedCh  []string
	deletedRepo []string
	giteaWrites []string
	repoErr     error
	channelErr  error
	tokens      map[string]string
}

func newFakeProjectsStore() *fakeProjectsStore {
	return &fakeProjectsStore{
		users:      map[string]*platformstate.PlatformUserRecord{},
		gateways:   map[string]*platformstate.GatewayRoot{},
		workspaces: map[string]*platformstate.WorkspaceRecord{},
		projects:   map[string]*platformstate.WorkspaceProject{},
		tokens:     map[string]string{},
	}
}

func (f *fakeProjectsStore) GetUser(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return f.users[uid], nil
}

func (f *fakeProjectsStore) GetGatewayRoot(_ context.Context, id string) (*platformstate.GatewayRoot, error) {
	return f.gateways[id], nil
}

func (f *fakeProjectsStore) GetWorkspace(_ context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return f.workspaces[slug], nil
}

func (f *fakeProjectsStore) GetWorkspaceProject(_ context.Context, ws, proj string) (*platformstate.WorkspaceProject, error) {
	return f.projects[ws+":"+proj], nil
}

func (f *fakeProjectsStore) PutWorkspaceProject(_ context.Context, proj map[string]any) error {
	ws, _ := proj["workspaceSlug"].(string)
	ps, _ := proj["projectSlug"].(string)
	owner, _ := proj["ownerUid"].(string)
	f.projects[ws+":"+ps] = &platformstate.WorkspaceProject{
		WorkspaceSlug: ws,
		ProjectSlug:   ps,
		OwnerUID:      owner,
		Revision:      "1",
	}
	return nil
}

func (f *fakeProjectsStore) PatchWorkspaceProject(_ context.Context, ws, proj string, patch map[string]any, _ string) error {
	p := f.projects[ws+":"+proj]
	if p == nil {
		return errors.New("missing")
	}
	if rs, ok := patch["repoSource"].(*GithubRepoSource); ok {
		if rs == nil {
			p.RepoSource = nil
		} else {
			p.RepoSource = map[string]any{"provider": rs.Provider, "owner": rs.Owner, "repo": rs.Repo}
		}
	}
	return nil
}

func (f *fakeProjectsStore) DeleteWorkspaceProject(_ context.Context, ws, proj string) error {
	delete(f.projects, ws+":"+proj)
	return nil
}

func (f *fakeProjectsStore) PutProjectMember(_ context.Context, _ map[string]any) error {
	return nil
}

func (f *fakeProjectsStore) PutWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, fields map[string]any) error {
	f.channels = append(f.channels, fields)
	return nil
}

func (f *fakeProjectsStore) ReadConnectorAccessToken(_ context.Context, uid, connID string) (string, error) {
	return f.tokens[uid+":"+connID], nil
}

func (f *fakeProjectsStore) CreatePrivateChannel(_ context.Context, teamID, name, _ string) (string, error) {
	if f.channelErr != nil {
		return "", f.channelErr
	}
	return "ch-" + teamID + "-" + name, nil
}

func (f *fakeProjectsStore) AddChannelMember(_ context.Context, _, _ string) error {
	return nil
}

func (f *fakeProjectsStore) ArchiveChannel(_ context.Context, chID string) error {
	f.archivedCh = append(f.archivedCh, chID)
	return nil
}

func (f *fakeProjectsStore) EnsureProjectRepo(_ context.Context, _, _ string, seed ProjectSeed) (int64, bool, error) {
	if f.repoErr != nil {
		return 0, true, f.repoErr
	}
	for _, s := range append(seed.Docs, seed.Starter...) {
		f.giteaWrites = append(f.giteaWrites, s.Path)
	}
	return 42, true, nil
}

func (f *fakeProjectsStore) DeleteProjectRepo(_ context.Context, ws, proj string) error {
	f.deletedRepo = append(f.deletedRepo, ws+"/"+proj)
	return nil
}

func (f *fakeProjectsStore) WriteGiteaFile(_ context.Context, _, _, relPath, _, _ string) error {
	f.giteaWrites = append(f.giteaWrites, relPath)
	return nil
}

func TestProjectCreateRepoSourceAndRollback(t *testing.T) {
	store := newFakeProjectsStore()
	slug := "alice"
	teamID := "team1234567890123456789012"
	mmUID := "mmuser12345678901234567890"
	ownerUID := "u1"
	store.users["u1"] = &platformstate.PlatformUserRecord{
		UID:              "u1",
		Slug:             &slug,
		MattermostUserID: &mmUID,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-alice"},
	}
	store.gateways["gw-alice"] = &platformstate.GatewayRoot{
		GatewayID:    "gw-alice",
		GatewayClass: "isolated",
		OwnerUID:     &ownerUID,
		BuilderSlug:  &slug,
	}
	store.workspaces[slug] = &platformstate.WorkspaceRecord{
		Slug:             slug,
		OwnerUID:         "u1",
		MattermostTeamID: &teamID,
	}
	store.tokens["u1:github"] = "ghp_test"

	intents := NewMemoryDeliveryIntentsStore()
	ghClient := NewGithubClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/repos/octo/app" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"id":1,"size":10}`)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}),
	})

	h := NewProjectsHandler(ProjectsDeps{
		Store:           store,
		Github:          ghClient,
		DeliveryIntents: intents,
		FeaturePolicy:   publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{"release-project-repo-source"}), time.Second, nil),
		VerifyToken:     testVerifier(map[string]middleware.AuthUser{"tok": {UID: "u1", WorkspaceSlug: "alice"}}),
	})

	unknown := httptest.NewRecorder()
	h.ServeHTTP(unknown, httptest.NewRequest(http.MethodPost, "/alice/demo/unknown-subroute", nil))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown subroute reached create: %d", unknown.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Demo App","slug":"demo","projectType":"game"}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || store.projects["alice:demo"] == nil {
		t.Fatalf("project create failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	kickoff, _ := intents.ReadIntent(context.Background(), "alice", "demo", "kickoff")
	if kickoff == nil {
		t.Fatalf("expected kickoff delivery intent")
	}

	availReq := httptest.NewRequest(http.MethodGet, "/slug-available?slug=demo", nil)
	availReq.Header.Set("Authorization", "Bearer tok")
	availRec := httptest.NewRecorder()
	h.ServeHTTP(availRec, availReq)
	if availRec.Code != http.StatusOK || !strings.Contains(availRec.Body.String(), `"available":false`) {
		t.Fatalf("expected demo unavailable, got %s", availRec.Body.String())
	}

	patchReq := httptest.NewRequest(http.MethodPatch, "/alice/demo/repo-source", strings.NewReader(`{"repoSource":"https://github.com/octo/app"}`))
	patchReq.Header.Set("Authorization", "Bearer tok")
	patchRec := httptest.NewRecorder()
	h.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), `"owner":"octo"`) {
		t.Fatalf("repo-source patch failed: %d %s", patchRec.Code, patchRec.Body.String())
	}

	store.repoErr = errors.New("gitea down")
	failReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Fail App","slug":"failapp"}`))
	failReq.Header.Set("Authorization", "Bearer tok")
	failRec := httptest.NewRecorder()
	h.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on gitea failure, got %d", failRec.Code)
	}
	if store.projects["alice:failapp"] != nil || len(store.archivedCh) == 0 || len(store.deletedRepo) == 0 {
		t.Fatalf("expected rollback on repo failure: proj=%v archived=%v deleted=%v", store.projects["alice:failapp"], store.archivedCh, store.deletedRepo)
	}
}

func TestGithubRoutesAndProjectHomeUI(t *testing.T) {
	store := newFakeProjectsStore()
	slug := "alice"
	store.users["adm"] = &platformstate.PlatformUserRecord{UID: "adm", Slug: &slug}
	store.tokens["adm:github"] = "ghp_adm"

	ghClient := NewGithubClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/user/repos":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`[{"full_name":"octo/demo"}]`)),
					Header:     http.Header{"ETag": {`"e1"`}},
				}, nil
			case "/repos/octo/demo/git/trees/HEAD":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"tree":[{"path":"README.md","type":"blob","sha":"0123456789012345678901234567890123456789","size":5}]}`)),
					Header:     make(http.Header),
				}, nil
			case "/repos/octo/demo/git/blobs/0123456789012345678901234567890123456789":
				b64 := base64.StdEncoding.EncodeToString([]byte("hello"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"content":"` + b64 + `"}`)),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
		}),
	})
	ghH := NewGithubWorkspaceRoutesHandler(ProjectsDeps{
		Store:       store,
		Github:      ghClient,
		VerifyToken: testVerifier(map[string]middleware.AuthUser{"adm": {UID: "adm", IsAdmin: true, WorkspaceSlug: "alice"}}),
	})

	reposReq := httptest.NewRequest(http.MethodGet, "/github/repos", nil)
	reposReq.Header.Set("Authorization", "Bearer adm")
	reposRec := httptest.NewRecorder()
	ghH.ServeHTTP(reposRec, reposReq)
	if reposRec.Code != http.StatusOK || !strings.Contains(reposRec.Body.String(), `"octo/demo"`) {
		t.Fatalf("/github/repos failed: %d %s", reposRec.Code, reposRec.Body.String())
	}

	impReq := httptest.NewRequest(http.MethodPost, "/import-repo", strings.NewReader(`{"repoUrl":"https://github.com/octo/demo"}`))
	impReq.Header.Set("Authorization", "Bearer adm")
	impRec := httptest.NewRecorder()
	ghH.ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusOK {
		t.Fatalf("/import-repo failed: %d %s", impRec.Code, impRec.Body.String())
	}
	var impOut struct {
		FileCount int `json:"fileCount"`
	}
	_ = json.Unmarshal(impRec.Body.Bytes(), &impOut)
	if impOut.FileCount != 1 {
		t.Fatalf("expected fileCount=1, got %d", impOut.FileCount)
	}

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>Project Home</html>"), 0o600)
	homeH := NewProjectHomeUIHandler(ProjectHomeUIDeps{
		AssetsDir:     dir,
		MMInternalURL: "http://mm.internal",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v4/users/login" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Token": {"mm-session-tok"}},
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}),
		},
	})

	staticReq := httptest.NewRequest(http.MethodGet, "/", nil)
	staticRec := httptest.NewRecorder()
	homeH.ServeHTTP(staticRec, staticReq)
	if staticRec.Code != http.StatusOK || !strings.Contains(staticRec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("project-home static failed: %d %v", staticRec.Code, staticRec.Header())
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{"login":"alice","password":"pw"}`))
	loginReq.Host = "localhost:3001"
	loginReq.Header.Set("Sec-Fetch-Site", "same-origin")
	loginReq.Header.Set("X-Project-Home", "1")
	loginRec := httptest.NewRecorder()
	homeH.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), `"mm-session-tok"`) {
		t.Fatalf("project-home login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
}

func TestProductProvisioning(t *testing.T) {
	s := newFakeProjectsStore()
	slug, team := "alice", "t1"
	s.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}
	s.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1", MattermostTeamID: &team}
	provisioned := ""
	h := NewProductProjectHandler(ProjectsDeps{Store: s, ProvisionAgent: func(_ context.Context, uid, ws, pid string) error {
		provisioned = uid + "/" + ws + "/" + pid
		return nil
	}})
	for _, tc := range []struct {
		slug, body string
		code       int
	}{
		{"other", `{"name":"app","slug":"app","actorUid":"u1"}`, 403},
		{"alice", `{"name":"app","slug":"app","actorUid":"u1","starterFiles":[{"path":"../bad","content":"unsafe"}]}`, 400},
		{"alice", `{"name":"app","slug":"app","actorUid":"u1","starterFiles":[{"path":"README.md","content":"collision"}]}`, 400},
		{"alice", `{"name":"app","projectSlug":"app","actorUid":"u1","source":"agent","starterFiles":[{"path":"index.html","content":"starter"}]}`, 200},
		{"alice", `{"name":"app","slug":"app","actorUid":"u1"}`, 409},
	} {
		req := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		req.SetPathValue("slug", tc.slug)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != tc.code {
			t.Fatalf("expected %d, got %d: %s", tc.code, out.Code, out.Body)
		}
	}
	if provisioned != "u1/alice/app" || strings.Join(s.giteaWrites, ",") != "README.md,runbook/how-we-build.md,runbook/what-done-means.md,runbook/working-with-your-agent.md,runbook/shipping-on-gcp.md,DECISIONS.md,notes/welcome.md,index.html" {
		t.Fatalf("project not provisioned with supplied starter: %q %v", provisioned, s.giteaWrites)
	}

	for _, refused := range []error{platformstate.ErrUserMoving, &pgconn.PgError{Code: "55P03"}} {
		s = newFakeProjectsStore()
		s.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}
		s.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1", MattermostTeamID: &team}
		h = NewProductProjectHandler(ProjectsDeps{Store: s, ProvisionAgent: func(context.Context, string, string, string) error { return refused }})
		req := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"app","slug":"app","actorUid":"u1"}`))
		req.SetPathValue("slug", slug)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != 502 || !strings.Contains(out.Body.String(), `"code":"project_agent_pending"`) || out.Header().Get("Retry-After") != "" || len(s.projects) != 1 {
			t.Fatalf("project created without its agent (%v) returned %d %s", refused, out.Code, out.Body)
		}
	}
}
