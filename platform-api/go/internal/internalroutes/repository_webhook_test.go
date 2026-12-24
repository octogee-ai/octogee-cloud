package internalroutes

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const (
	webhookOrigin = "http://product.test:3002"
	webhookRoute  = "/gitea/team/app/webhook"
)

var webhookSecret = strings.Repeat("w", 32)

// webhookGitea holds the webhooks of team/app, which is repository 7. Like
// Gitea, it never returns a secret and ignores one sent with an edit.
type webhookGitea struct {
	hooks  []map[string]any
	nextID int
	writes []string
	refuse map[string]int
}

func (g *webhookGitea) add(address string) {
	g.nextID++
	g.hooks = append(g.hooks, map[string]any{"secret": "old", "id": g.nextID, "type": "gitea", "active": true, "events": []string{"push"}, "config": map[string]any{"url": address, "content_type": "json"}})
}

// secrets lists the stored secret of every webhook with this address.
func (g *webhookGitea) secrets(address string) []string {
	out := []string{}
	for _, hook := range g.hooks {
		if hook["config"].(map[string]any)["url"] == address {
			out = append(out, hook["secret"].(string))
		}
	}
	return out
}

func (g *webhookGitea) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, found := strings.CutPrefix(r.URL.Path, "/api/v1/repos/team/app")
	if !found {
		w.WriteHeader(404)
		return
	}
	if r.Method == "GET" && path == "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
		return
	}
	if r.Method == "GET" {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		start := min((page-1)*limit, len(g.hooks))
		list := []map[string]any{}
		for _, hook := range g.hooks[start:min(start+limit, len(g.hooks))] {
			shown := maps.Clone(hook)
			delete(shown, "secret")
			list = append(list, shown)
		}
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	g.writes = append(g.writes, r.Method)
	if status := g.refuse[r.Method]; status != 0 {
		w.WriteHeader(status)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	config, _ := body["config"].(map[string]any)
	secret := config["secret"]
	delete(config, "secret")
	id, _ := strconv.Atoi(strings.TrimPrefix(path, "/hooks/"))
	at := slices.IndexFunc(g.hooks, func(hook map[string]any) bool { return hook["id"] == id })
	switch {
	case r.Method == "POST":
		g.nextID++
		body["id"], body["secret"] = g.nextID, secret
		g.hooks = append(g.hooks, body)
		w.WriteHeader(201)
	case at < 0:
		w.WriteHeader(404)
	case r.Method == "PATCH":
		g.hooks[at]["active"], g.hooks[at]["events"], g.hooks[at]["config"] = body["active"], body["events"], config
	default:
		g.hooks = slices.Delete(g.hooks, at, at+1)
		w.WriteHeader(204)
	}
}

func webhookFixture(t *testing.T) (*webhookGitea, http.Handler) {
	t.Helper()
	gitea := &webhookGitea{refuse: map[string]int{}}
	upstream := httptest.NewServer(gitea)
	t.Cleanup(upstream.Close)
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: upstream.URL + "/api/v1", HTTPClient: upstream.Client(), Token: func() string { return "test-git" }})
	if err != nil {
		t.Fatal(err)
	}
	return gitea, NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &mockPlatformStore{}, GitHost: git, WebhookOrigin: webhookOrigin})
}

func webhookBody(repository int, path string) string {
	return fmt.Sprintf(`{"repositoryId":%d,"path":%q,"secret":%q,"events":["push","pull_request"]}`, repository, path, webhookSecret)
}

func TestRepositoryWebhookIsRegisteredRepairedAndRemoved(t *testing.T) {
	gitea, h := webhookFixture(t)
	for i := range 1000 {
		gitea.add(fmt.Sprintf("https://ci.example/hook/%d", i))
	}
	put := func(name, revision, secret string, code int, writes ...string) {
		t.Helper()
		gitea.writes = nil
		path := "/api/deliveries/7?revision=" + revision
		rec := productCall(h, "PUT", webhookRoute, strings.Replace(webhookBody(7, path), webhookSecret, secret, 1))
		if rec.Code != code || !slices.Equal(gitea.writes, writes) {
			t.Fatalf("%s answered %d %s after %v", name, rec.Code, rec.Body, gitea.writes)
		}
		if stored := gitea.secrets(webhookOrigin + path); code == 200 && (len(gitea.hooks) != 1001 || !slices.Equal(stored, []string{secret})) {
			t.Fatalf("%s left %d webhooks and the secrets %v", name, len(gitea.hooks), stored)
		}
	}
	rotated, again := strings.Repeat("r", 32), strings.Repeat("s", 32)
	put("the first registration", "a", webhookSecret, 200, "POST")
	put("a repeat", "a", webhookSecret, 200)
	put("a rotated secret", "b", rotated, 200, "POST", "DELETE")
	gitea.hooks[1000]["active"] = false
	put("a disabled webhook", "b", rotated, 200, "POST", "DELETE")
	gitea.hooks = gitea.hooks[:1000]
	put("a webhook deleted by hand", "b", rotated, 200, "POST")
	gitea.add(webhookOrigin + "/api/deliveries/7?revision=old")
	put("a duplicate", "b", rotated, 200, "DELETE")
	gitea.refuse["DELETE"] = 500
	put("a rotation that cannot remove the old webhook", "c", again, 502, "POST", "DELETE")
	gitea.refuse["DELETE"] = 0
	put("its retry", "c", again, 200, "DELETE")

	for _, name := range []string{"the removal", "a repeated removal"} {
		if rec := productCall(h, "DELETE", webhookRoute+"?repositoryId=7&path=/api/deliveries/7", ""); rec.Code != 204 || len(gitea.hooks) != 1000 {
			t.Fatalf("%s answered %d and left %d webhooks", name, rec.Code, len(gitea.hooks))
		}
	}
}

func TestRepositoryWebhookRefusalsChangeNothing(t *testing.T) {
	gitea, h := webhookFixture(t)
	gitea.add(webhookOrigin + "/api/deliveries/7")
	const query = "?repositoryId=7&path=/api/deliveries/7"
	for _, tc := range []struct {
		name, method, path, body string
		code                     int
		reason                   string
	}{
		{"another repository at this name", "PUT", webhookRoute, webhookBody(8, "/api/deliveries/8"), 409, "repository_changed"},
		{"removal from another repository", "DELETE", webhookRoute + "?repositoryId=8&path=/api/deliveries/7", "", 409, "repository_changed"},
		{"a missing repository", "PUT", "/gitea/team/gone/webhook", webhookBody(7, "/api/deliveries/7"), 404, "repository_not_found"},
		{"no repository id", "PUT", webhookRoute, webhookBody(0, "/api/deliveries/7"), 400, "invalid_repository_webhook"},
		{"another address", "PUT", webhookRoute, webhookBody(7, "https://elsewhere.example/hook"), 400, "invalid_repository_webhook"},
		{"an address without a scheme", "PUT", webhookRoute, webhookBody(7, "//elsewhere.example/hook"), 400, "invalid_repository_webhook"},
		{"an address through user info", "PUT", webhookRoute, webhookBody(7, "@elsewhere.example/hook"), 400, "invalid_repository_webhook"},
		{"a path that climbs", "PUT", webhookRoute, webhookBody(7, "/api/../internal"), 400, "invalid_repository_webhook"},
		{"a short secret", "PUT", webhookRoute, strings.Replace(webhookBody(7, "/api/deliveries/7"), webhookSecret, "short", 1), 400, "invalid_repository_webhook"},
	} {
		if rec := productCall(h, tc.method, tc.path, tc.body); rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.reason) || len(gitea.writes) != 0 {
			t.Errorf("%s answered %d %s after %v", tc.name, rec.Code, rec.Body, gitea.writes)
		}
	}
	if rec := productCall(h, "DELETE", "/gitea/team/gone/webhook"+query, ""); rec.Code != 204 {
		t.Errorf("removal from a deleted repository answered %d", rec.Code)
	}

	for name, bound := range map[string]middleware.BoundTenant{"a gateway": {Kind: "gateway"}, "another service": {Kind: "platform", Actor: "artifact-worker"}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("DELETE", webhookRoute+query, nil).WithContext(middleware.WithBoundTenant(context.Background(), bound)))
		if rec.Code != 403 || len(gitea.writes) != 0 {
			t.Errorf("%s was answered %d", name, rec.Code)
		}
	}

	gitea.refuse["POST"] = 500
	if rec := productCall(h, "PUT", webhookRoute, webhookBody(7, "/api/deliveries/7?revision=b")); rec.Code != 502 || strings.Contains(rec.Body.String(), webhookSecret) {
		t.Errorf("a Gitea failure answered %d %s", rec.Code, rec.Body)
	}
	unset := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &mockPlatformStore{}})
	if rec := productCall(unset, "PUT", webhookRoute, webhookBody(7, "/api/deliveries/7")); rec.Code != 503 {
		t.Errorf("a platform without a receiver answered %d", rec.Code)
	}
}

func TestCollaboratorRemovalChecksTheExpectedRepository(t *testing.T) {
	gitea, h := webhookFixture(t)
	const member = "/collaborators/build-account"
	for _, tc := range []struct {
		name, path string
		code       int
		writes     []string
	}{
		{"the expected repository", "/gitea/team/app" + member + "?repositoryId=7", 204, []string{"DELETE"}},
		{"another repository at this name", "/gitea/team/app" + member + "?repositoryId=8", 409, nil},
		{"an unreadable id", "/gitea/team/app" + member + "?repositoryId=x", 400, nil},
		{"a deleted repository", "/gitea/team/gone" + member + "?repositoryId=7", 204, nil},
		{"no expected id", "/gitea/team/app" + member, 204, []string{"DELETE"}},
	} {
		gitea.writes = nil
		if rec := productCall(h, "DELETE", tc.path, ""); rec.Code != tc.code || !slices.Equal(gitea.writes, tc.writes) {
			t.Errorf("%s answered %d %s after %v", tc.name, rec.Code, rec.Body, gitea.writes)
		}
	}
	gitea.refuse["DELETE"] = 500
	if rec := productCall(h, "DELETE", "/gitea/team/app"+member+"?repositoryId=7", ""); rec.Code != 502 {
		t.Errorf("a Gitea failure answered %d", rec.Code)
	}
}
