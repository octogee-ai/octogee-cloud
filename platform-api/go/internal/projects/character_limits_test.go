package projects

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestProjectHomeSignInLimitsCountCharactersAsTypeScript(t *testing.T) {
	h := NewProjectHomeUIHandler(ProjectHomeUIDeps{
		AssetsDir:     t.TempDir(),
		MMInternalURL: "http://mm.internal",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Token": {"mm-session-tok"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})},
	})
	for _, tc := range []struct {
		name, login, password string
		code                  int
	}{
		{"320 accented characters in the login", strings.Repeat("é", 320), "pw", http.StatusOK},
		{"321 accented characters in the login", strings.Repeat("é", 321), "pw", http.StatusBadRequest},
		{"1024 CJK characters in the password", "alice", strings.Repeat("あ", 1024), http.StatusOK},
		{"1025 CJK characters in the password", "alice", strings.Repeat("あ", 1025), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{"login": tc.login, "password": tc.password})
			req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(string(body)))
			req.Host = "localhost:3001"
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set("X-Project-Home", "1")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("POST /session = %d %s, want %d", rec.Code, rec.Body, tc.code)
			}
		})
	}
}

func TestProjectCreateAgentNameCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, agentName string
		refused         bool
	}{
		{"80 CJK characters", strings.Repeat("あ", 80), false},
		{"81 CJK characters", strings.Repeat("あ", 81), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeProjectsStore()
			slug, team := "alice", "t1"
			s.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}
			s.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1", MattermostTeamID: &team}
			h := NewProductProjectHandler(ProjectsDeps{Store: s})
			body, _ := json.Marshal(map[string]string{"name": "app", "slug": "app", "actorUid": "u1", "agentName": tc.agentName})
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
			req.SetPathValue("slug", slug)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			refused := rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "Agent name must be text")
			if refused != tc.refused {
				t.Fatalf("POST / = %d %s, want refused=%v", rec.Code, rec.Body, tc.refused)
			}
		})
	}
}
