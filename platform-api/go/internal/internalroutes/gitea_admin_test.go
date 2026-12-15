package internalroutes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestSupervisorGitContract(t *testing.T) {
	slug := "alice"
	store := &mockPlatformStore{users: map[string]*platformstate.PlatformUserRecord{"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}}, gateways: map[string]*platformstate.GatewayRoot{"gw2": {GatewayID: "gw2", BuilderSlug: &slug, GatewayClass: "isolated", DesiredStatus: "running"}}}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/users/u1/provisioning":
			if r.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("missing projected token")
			}
			fmt.Fprint(w, `{"uid":"u1","generation":1,"spec":{"slug":"alice","git":{"repositories":["workspace"],"systemConfigRepository":true}},"status":{"observedGeneration":1,"conditions":[{"type":"GitReady","status":"True"}]}}`)
		case "/api/v1/users/ws-alice", "/api/v1/users/gw-alice":
			fmt.Fprint(w, `{"prohibit_login":false}`)
		case "/api/v1/orgs/alice/members/gw-alice":
			w.WriteHeader(204)
		case "/api/v1/users/gw-alice/tokens":
			if r.Method == "GET" {
				fmt.Fprint(w, "[]")
				return
			}
			w.WriteHeader(201)
			fmt.Fprint(w, `{"sha1":"fixture"}`)
		case "/api/v1/repos/alice/github_checkpoint_0123456789abcdef0123456789abcdef":
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer service.Close()
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: service.URL + "/api/v1", Token: func() string { return "fixture" }, AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
		return &hosts.GiteaAdminBasicAuth{Username: "fixture", Password: "fixture"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	h := NewGiteaAdminHandler(GiteaAdminDeps{GitHost: git, Store: store, ProvisioningService: fleetbroker.NewProvisioningService(service.URL, token, "")})
	for _, tc := range []struct {
		gw, route, want string
		status          int
	}{
		{"gw1", "ensure-org", "", 204},
		{"gw1", "ensure-workspace-repo", "", 204},
		{"gw1", "ensure-system-config-repo", "", 204},
		{"gw1", "ensure-project-coach-repo", "RepositoryNotInSpec", 503},
		{"gw1", "http-token", "write:repository", 200},
		{"gw2", "http-token", "read:repository", 200},
		{"gw3", "http-token", "forbidden", 403},
		{"gw1", "repo-exists?org=alice&repo=github_checkpoint_0123456789abcdef0123456789abcdef", `"exists":true`, 200},
	} {
		ctx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "gateway", GatewayID: tc.gw, PodName: "octogee-gateway-" + tc.gw + "-abc"})
		method := "POST"
		if strings.HasPrefix(tc.route, "repo-exists") {
			method = "GET"
		}
		req := httptest.NewRequest(method, "/"+tc.route, strings.NewReader(`{"slug":"alice"}`)).WithContext(ctx)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if tc.route == "http-token" && tc.status == 200 {
			var reply hosts.GiteaHTTPToken
			if out.Code != 200 || out.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(out.Body.Bytes(), &reply) != nil || reply.RemoteBaseURL != service.URL || reply.ExpiresAt <= time.Now().Add(5*time.Second).UnixMilli() || reply.Username != "gw-alice" || reply.Token != "fixture" || !strings.HasPrefix(reply.AuthorizationHeader, "Basic ") || len(reply.Scopes) != 1 || reply.Scopes[0] != tc.want {
				t.Errorf("%s: workspace Git token contract changed (status %d)", tc.gw, out.Code)
			}
			continue
		}
		if out.Code != tc.status || !strings.Contains(out.Body.String(), tc.want) {
			t.Errorf("%s/%s: %d %s", tc.gw, tc.route, out.Code, out.Body.String())
		}
	}
}

func TestConfiguredGatewayGitTokenFollowsBootstrapGate(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, "[]")
			return
		}
		w.WriteHeader(201)
		fmt.Fprint(w, `{"sha1":"fixture"}`)
	}))
	defer service.Close()
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: service.URL + "/api/v1", Token: func() string { return "fixture" }, AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
		return &hosts.GiteaAdminBasicAuth{Username: "fixture", Password: "fixture"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	at := int64(2)
	for _, tc := range []struct {
		name   string
		pod    string
		change func(*platformstate.GatewayRoot)
		status int
	}{
		{"running isolated gateway", "octogee-gateway-gw2-abc", func(*platformstate.GatewayRoot) {}, 200},
		{"no pod name", "", func(*platformstate.GatewayRoot) {}, 403},
		{"pod suffix ending in a dash", "octogee-gateway-gw2-abc-", func(*platformstate.GatewayRoot) {}, 403},
		{"paused", "octogee-gateway-gw2-abc", func(r *platformstate.GatewayRoot) { r.DesiredStatus = "paused" }, 403},
		{"draining", "octogee-gateway-gw2-abc", func(r *platformstate.GatewayRoot) { r.DesiredStatus = "draining" }, 403},
		{"retire after set", "octogee-gateway-gw2-abc", func(r *platformstate.GatewayRoot) { r.RetireAfter = &at }, 403},
		{"retirement claim set", "octogee-gateway-gw2-abc", func(r *platformstate.GatewayRoot) {
			r.RetirementClaim = map[string]any{"operationId": "retire-1", "version": 1}
		}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := "alice"
			root := &platformstate.GatewayRoot{GatewayID: "gw2", BuilderSlug: &slug, GatewayClass: "isolated", DesiredStatus: "running"}
			tc.change(root)
			store := &mockPlatformStore{users: map[string]*platformstate.PlatformUserRecord{"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}}, gateways: map[string]*platformstate.GatewayRoot{"gw2": root}}
			h := NewGiteaAdminHandler(GiteaAdminDeps{GitHost: git, Store: store})
			ctx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw2", PodName: tc.pod})
			out := httptest.NewRecorder()
			h.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/http-token", strings.NewReader(`{"slug":"alice"}`)).WithContext(ctx))
			if out.Code != tc.status {
				t.Errorf("status = %d, want %d: %s", out.Code, tc.status, out.Body.String())
			}
		})
	}
}
