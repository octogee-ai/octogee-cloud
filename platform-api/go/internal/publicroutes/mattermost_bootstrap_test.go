package publicroutes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func TestMattermostBootstrapCORS(t *testing.T) {
	const app = "https://app.example.test"
	const teams = "/api/v4/users/me/teams"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != teams {
			t.Fatal("unexpected upstream request")
		}
		// Mattermost also has CORS enabled for its direct browser clients.
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
			"Access-Control-Allow-Origin":      {r.Header.Get("Origin")},
			"Access-Control-Allow-Credentials": {"true"},
			"Content-Type":                     {"application/json"},
		}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	})}
	mux := http.NewServeMux()
	MountClusterRoutes(mux, ClusterMountConfig{MMRestProxyHandler: NewMattermostRestProxyHandler(MattermostProxyDeps{
		MMInternalURL: "https://chat.example.test", HTTPClient: client,
	})})
	handler := server.Wrap(mux, server.Options{AllowedOrigins: []string{app}})
	for _, origin := range []string{app, "https://other.example.test"} {
		req := httptest.NewRequest("GET", teams, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != "[]" || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("unexpected upstream response: %d", w.Code)
		}
		for header, expected := range map[string]string{"Access-Control-Allow-Origin": app, "Access-Control-Allow-Credentials": "true"} {
			values := w.Header().Values(header)
			if origin == app && (len(values) != 1 || values[0] != expected) || origin != app && len(values) != 0 {
				t.Errorf("origin %s: unexpected %s %q", origin, header, values)
			}
		}
	}
}

func (s *fakePublicStore) GetUserAccount(_ context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	a, ok := s.accounts[uid]
	if !ok {
		return nil, nil
	}
	return &a, nil
}

func (s *fakePublicStore) GetAgentIdentity(context.Context, string) (map[string]any, error) {
	return nil, nil
}

type bootstrapStore struct {
	*fakePublicStore
	slug                  string
	agent                 map[string]any
	channelErr, secretErr error
}

func (s *bootstrapStore) GetWorkspaceChannel(_ context.Context, scope platformstate.WorkspaceChannelScope, id string) (*platformstate.WorkspaceChannel, error) {
	if scope.ProjectSlug != nil || scope.WorkspaceSlug != s.slug || id != "coach-dm" {
		return nil, nil
	}
	dm := "dm"
	return &platformstate.WorkspaceChannel{MattermostChannelID: &dm}, s.channelErr
}

func (s *bootstrapStore) GetAgentIdentity(_ context.Context, uid string) (map[string]any, error) {
	if uid != "uid" {
		return nil, errors.New("unexpected user")
	}
	return s.agent, nil
}

func (s *bootstrapStore) GetUserSecret(ctx context.Context, uid, id string) (*platformstate.UserSecret, error) {
	if s.secretErr != nil {
		return nil, s.secretErr
	}
	return s.fakePublicStore.GetUserSecret(ctx, uid, id)
}

func TestMattermostTokenBootstrap(t *testing.T) {
	s := &bootstrapStore{fakePublicStore: newFakePublicStore(), slug: "slug", agent: map[string]any{"name": "Scout", "mattermostUserId": "coach"}}
	slug, workspace, mmID := "slug", "workspace", "mm"
	user := &platformstate.PlatformUserRecord{UID: "uid", Slug: &slug, WorkspaceID: &workspace, MattermostUserID: &mmID, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "shared-1"}}
	s.users["uid"] = user
	s.accounts["uid"] = platformstate.UserAccountRecord{UID: "uid", Name: "account"}
	s.secrets["uid:mattermost"] = &platformstate.UserSecret{Kind: "builder-mattermost", PersonalToken: "fixture-only"}
	deps := MattermostProxyDeps{Store: s, VerifyToken: testVerifier(map[string]middleware.AuthUser{"fixture": {UID: "uid"}}), APIPublicURL: "https://api.example.test"}
	mux := http.NewServeMux()
	MountClusterRoutes(mux, ClusterMountConfig{
		MattermostTokenHandler: NewMattermostTokenHandler(deps),
		MattermostMintHandler:  NewMattermostMintHandler(deps),
	})
	read := func(want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/mattermost/token", nil)
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("expected %d, got %d", want, w.Code)
		}
		var m map[string]any
		if json.Unmarshal(w.Body.Bytes(), &m) != nil || strings.Contains(w.Body.String(), "fixture-only") {
			t.Fatal("unexpected bootstrap payload")
		}
		return m
	}
	m := read(200)
	if m["mmUserId"] != "mm" || m["dmChannelId"] != "dm" || m["gatewayId"] != "shared-1" || m["coachMmUserId"] != "coach" || m["coachName"] != "Scout" || m["proxyUrl"] != deps.APIPublicURL {
		t.Error("incomplete chat routing metadata")
	}
	user.Slug, s.slug = nil, "account"
	user.Gateway.GatewayID = "Bad.Gateway"
	s.agent = nil
	m = read(200)
	if m["gatewayId"] != "" || m["coachMmUserId"] != nil || m["coachName"] != nil {
		t.Error("invalid route or stale coach")
	}
	s.slug = "workspace"
	s.accounts["uid"] = platformstate.UserAccountRecord{UID: "uid"}
	read(200)
	s.channelErr = errors.New("fixture-only")
	read(503)
	s.channelErr, s.secretErr = nil, errors.New("fixture-only")
	read(503)
	s.secretErr = nil
	s.secrets["uid:mattermost"].Kind = "coach-mattermost"
	read(202)
	req := httptest.NewRequest("POST", "/api/auth/mattermost", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "fixture-only") {
		t.Error("mint accepted non-user credentials")
	}
	s.secrets["uid:mattermost"].Kind = "builder-mattermost"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fixture-only") {
		t.Error("mint failed for provisioned user")
	}
	delete(s.secrets, "uid:mattermost")
	read(202)
	user.AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"}
	read(403)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Error("cached credential mint accepted inactive user")
	}
}
