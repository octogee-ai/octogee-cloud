package internalroutes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

func TestProductConnectorRead(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/repos" || r.URL.Query().Get("sort") != "full_name" || !strings.HasSuffix(r.Header.Get("Authorization"), "fixture") {
			t.Error("bad github request")
		}
		w.Write([]byte(`[{"owner":{"login":"acme"},"name":"myrepo","full_name":"acme/myrepo","private":false,"size":53,"default_branch":"trunk","updated_at":"date","description":null,"ignored":"ignored"}]`))
	}))
	defer gh.Close()
	client := projects.NewGithubClient(gh.Client())
	client.BaseURL = gh.URL
	slug := "alice"
	store := &mockPlatformStore{
		users:     map[string]*platformstate.PlatformUserRecord{"u1": {Slug: &slug}, "suspended": {Slug: &slug, AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"}}},
		connector: map[string]any{"uid": "u1", "connectorId": "github", "scopes": []string{"repo"}},
		secrets:   map[string]*platformstate.UserSecret{"u1:github": {Kind: "connector", Detail: map[string]any{"expiresAt": int64(200)}}},
	}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Github: client, Store: store, ReadFreshToken: func(_ context.Context, uid, id string) (string, string, error) {
		if uid != "u1" {
			t.Fatal("unexpected owner")
		}
		switch id {
		case "github":
			return "fixture", "", nil
		case "google":
			return "", "reauth_required", nil
		}
		return "", "not_connected", nil
	}})
	for _, tc := range []struct {
		method, path string
		status       int
		keys         []string
	}{
		{"POST", "u1/connectors/github/fresh-token", 200, []string{`"accessToken":"fixture"`, `"scopes":["repo"]`, `"expiresAt":200`}},
		{"POST", "u1/connectors/google/fresh-token", 409, []string{"reauth_required"}},
		{"POST", "u1/connectors/npm/fresh-token", 404, []string{"not_connected"}},
		{"POST", "u1/connectors/other/fresh-token", 404, []string{"unknown_connector"}},
		{"GET", "suspended/github-repos", 404, []string{"not_found"}},
		{"GET", "u1/github-repos", 200, []string{`"fullName":"acme/myrepo"`, `"defaultBranch":"trunk"`, `"owner":"acme"`, `"sizeKiB":53`, `"truncated":false`}},
	} {
		r := productCall(h, tc.method, "/users/"+tc.path, "")
		if r.Code != tc.status || strings.Contains(r.Body.String(), "ignored") || r.Code == 200 && !strings.Contains(r.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s returned %d %s", tc.path, r.Code, r.Body)
		}
		for _, key := range tc.keys {
			if !strings.Contains(r.Body.String(), key) {
				t.Errorf("%s missing %s", tc.path, key)
			}
		}
	}
}
