package hosts

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTokenGitea struct {
	mu            sync.Mutex
	users         map[string]string
	appearOnClash map[string]string
	createStatus  int
	orgMembers    map[string]bool
	requests      []string
}

func (f *fakeTokenGitea) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	f.requests = append(f.requests, r.Method+" "+path)
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/users/") && !strings.Contains(strings.TrimPrefix(path, "/users/"), "/"):
		user, ok := f.users[strings.TrimPrefix(path, "/users/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, user)
	case r.Method == http.MethodPost && path == "/admin/users":
		body, _ := io.ReadAll(r.Body)
		name := "gw-alice"
		if !strings.Contains(string(body), `"username":"gw-alice"`) {
			name = "unexpected"
		}
		if f.createStatus != 0 {
			if user, ok := f.appearOnClash[name]; ok {
				f.users[name] = user
			}
			w.WriteHeader(f.createStatus)
			return
		}
		f.users[name] = `{"login":"` + name + `"}`
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":3}`)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/orgs/alice/members/"):
		if !f.orgMembers[strings.TrimPrefix(path, "/orgs/alice/members/")] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/orgs/alice/teams":
		_, _ = io.WriteString(w, `[{"id":4,"name":"owners"},{"id":5,"name":"builders"}]`)
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/teams/5/members/"):
		f.orgMembers[strings.TrimPrefix(path, "/teams/5/members/")] = true
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/users/gw-alice/tokens":
		_, _ = io.WriteString(w, `[]`)
	case r.Method == http.MethodPost && path == "/users/gw-alice/tokens":
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"sha1":"minted"}`)
	default:
		w.WriteHeader(http.StatusTeapot)
	}
}

func (f *fakeTokenGitea) issue(t *testing.T) (*GiteaHTTPToken, error) {
	t.Helper()
	t.Setenv("PLACEHOLDER_EMAIL_DOMAIN", "users.example.test")
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	gitea, err := NewGiteaGitHost(GitHostConfig{
		APIBaseURL:     server.URL + "/api/v1",
		Token:          func() string { return "admin-token" },
		AdminBasicAuth: func() *GiteaAdminBasicAuth { return &GiteaAdminBasicAuth{Username: "admin", Password: "secret"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	return gitea.IssueHTTPToken(t.Context(), "alice", IssueGiteaHTTPTokenOptions{GatewayID: "gw-1", Now: time.UnixMilli(5_000)})
}

func (f *fakeTokenGitea) sent(request string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Index(f.requests, request)
}

func eligibleTokenGitea() *fakeTokenGitea {
	return &fakeTokenGitea{
		users:      map[string]string{"ws-alice": `{"login":"ws-alice","prohibit_login":false}`, "gw-alice": `{"login":"gw-alice"}`},
		orgMembers: map[string]bool{"gw-alice": true},
	}
}

func TestIssueHTTPTokenMintsForAnEligibleGatewayUser(t *testing.T) {
	gitea := eligibleTokenGitea()
	token, err := gitea.issue(t)
	if err != nil || token.Token != "minted" || token.Username != "gw-alice" {
		t.Fatalf("token=%+v err=%v", token, err)
	}
	if gitea.sent("PUT /teams/5/members/gw-alice") >= 0 || gitea.sent("POST /admin/users") >= 0 {
		t.Fatalf("an eligible member was changed: %v", gitea.requests)
	}
}

func TestIssueHTTPTokenRefusesAUserProhibitedFromSigningIn(t *testing.T) {
	for _, prohibited := range []string{"ws-alice", "gw-alice"} {
		t.Run(prohibited, func(t *testing.T) {
			gitea := eligibleTokenGitea()
			gitea.users[prohibited] = fmt.Sprintf(`{"login":%q,"prohibit_login":true}`, prohibited)
			token, err := gitea.issue(t)
			if err == nil || !strings.Contains(err.Error(), prohibited+" is prohibited from signing in") {
				t.Fatalf("token=%+v err=%v", token, err)
			}
			if gitea.sent("POST /users/gw-alice/tokens") >= 0 {
				t.Fatalf("a token was minted: %v", gitea.requests)
			}
		})
	}
}

func TestIssueHTTPTokenRefusesAGatewayUserProhibitedAfterACreateClash(t *testing.T) {
	gitea := eligibleTokenGitea()
	delete(gitea.users, "gw-alice")
	gitea.createStatus = http.StatusUnprocessableEntity
	gitea.appearOnClash = map[string]string{"gw-alice": `{"login":"gw-alice","prohibit_login":true}`}
	token, err := gitea.issue(t)
	if err == nil || !strings.Contains(err.Error(), "gw-alice is prohibited from signing in") || gitea.sent("POST /users/gw-alice/tokens") >= 0 {
		t.Fatalf("token=%+v err=%v requests=%v", token, err, gitea.requests)
	}
}

func TestIssueHTTPTokenCreatesAMissingGatewayUserInTheBuildersTeam(t *testing.T) {
	gitea := eligibleTokenGitea()
	delete(gitea.users, "gw-alice")
	delete(gitea.orgMembers, "gw-alice")
	token, err := gitea.issue(t)
	if err != nil || token.Token != "minted" {
		t.Fatalf("token=%+v err=%v requests=%v", token, err, gitea.requests)
	}
	created, joined, minted := gitea.sent("POST /admin/users"), gitea.sent("PUT /teams/5/members/gw-alice"), gitea.sent("POST /users/gw-alice/tokens")
	if created < 0 || joined < created || minted < joined {
		t.Fatalf("want create, then join builders, then mint: %v", gitea.requests)
	}
}

func TestIssueHTTPTokenAddsAnExistingGatewayUserToTheBuildersTeam(t *testing.T) {
	gitea := eligibleTokenGitea()
	delete(gitea.orgMembers, "gw-alice")
	token, err := gitea.issue(t)
	if err != nil || token.Token != "minted" {
		t.Fatalf("token=%+v err=%v requests=%v", token, err, gitea.requests)
	}
	joined, minted := gitea.sent("PUT /teams/5/members/gw-alice"), gitea.sent("POST /users/gw-alice/tokens")
	if joined < 0 || minted < joined || gitea.sent("POST /admin/users") >= 0 {
		t.Fatalf("want join builders, then mint: %v", gitea.requests)
	}
}

func TestIssueHTTPTokenReportsAFailedEligibilityCheck(t *testing.T) {
	gitea := eligibleTokenGitea()
	delete(gitea.users, "ws-alice")
	token, err := gitea.issue(t)
	if err == nil || !strings.Contains(err.Error(), "check-http-token-user") || gitea.sent("POST /users/gw-alice/tokens") >= 0 {
		t.Fatalf("token=%+v err=%v requests=%v", token, err, gitea.requests)
	}
}
