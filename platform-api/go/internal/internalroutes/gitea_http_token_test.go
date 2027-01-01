package internalroutes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const fiveMinutesMs = 5 * 60_000

type mintedGitToken struct {
	Username string
	Name     string
	Scopes   []string
}

type fakeGitTokenHost struct {
	origin string
	git    *hosts.GiteaGitHost
	hold   chan struct{}
	refuse int

	mu     sync.Mutex
	minted []mintedGitToken
}

func newFakeGitTokenHost(t *testing.T) *fakeGitTokenHost {
	t.Helper()
	fake := &fakeGitTokenHost{}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/orgs/") && strings.Contains(r.URL.Path, "/members/") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if user, ok := strings.CutPrefix(r.URL.Path, "/api/v1/users/"); ok && r.Method == http.MethodGet && !strings.Contains(user, "/") {
			fmt.Fprint(w, `{"prohibit_login":false}`)
			return
		}
		username, found := strings.CutPrefix(r.URL.Path, "/api/v1/users/")
		username, isTokens := strings.CutSuffix(username, "/tokens")
		if !found || !isTokens {
			t.Errorf("unexpected git host request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			fmt.Fprint(w, "[]")
			return
		}
		var body struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("git host token request body: %v", err)
		}
		fake.mu.Lock()
		fake.minted = append(fake.minted, mintedGitToken{Username: username, Name: body.Name, Scopes: body.Scopes})
		serial := len(fake.minted)
		hold, refused := fake.hold, fake.refuse > 0
		if refused {
			fake.refuse--
		}
		fake.mu.Unlock()
		if refused {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if hold != nil {
			<-hold
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"sha1":"minted-%d"}`, serial)
	}))
	client := server.Client()
	fake.origin = server.URL
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{
		APIBaseURL: fake.origin + "/api/v1",
		HTTPClient: client,
		Token:      func() string { return "fixture" },
		AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
			return &hosts.GiteaAdminBasicAuth{Username: "fixture", Password: "fixture"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.git = git
	return fake
}

func (f *fakeGitTokenHost) mintCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.minted)
}

type gitTokenFixture struct {
	t       *testing.T
	handler http.Handler
	host    *fakeGitTokenHost
	store   *mockPlatformStore
}

func newGitTokenFixture(t *testing.T, now func() time.Time) *gitTokenFixture {
	t.Helper()
	slug := "alice"
	store := &mockPlatformStore{
		users: map[string]*platformstate.PlatformUserRecord{
			"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
		},
		gateways: map[string]*platformstate.GatewayRoot{
			"gw2": {GatewayID: "gw2", BuilderSlug: &slug, GatewayClass: "isolated", DesiredStatus: "running"},
		},
	}
	fake := newFakeGitTokenHost(t)
	return &gitTokenFixture{
		t:       t,
		handler: NewGiteaAdminHandler(GiteaAdminDeps{GitHost: fake.git, Store: store, Now: now}),
		host:    fake,
		store:   store,
	}
}

func (f *gitTokenFixture) request(gatewayID, body string) *httptest.ResponseRecorder {
	return f.requestWithin(context.Background(), gatewayID, body)
}

func (f *gitTokenFixture) requestWithin(parent context.Context, gatewayID, body string) *httptest.ResponseRecorder {
	ctx := middleware.WithBoundTenant(parent, middleware.BoundTenant{
		Kind: "gateway", GatewayID: gatewayID, PodName: "octogee-gateway-" + gatewayID + "-abc",
	})
	out := httptest.NewRecorder()
	f.handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/http-token", strings.NewReader(body)).WithContext(ctx))
	return out
}

func (f *gitTokenFixture) issue(gatewayID, body string) hosts.GiteaHTTPToken {
	f.t.Helper()
	out := f.request(gatewayID, body)
	var token hosts.GiteaHTTPToken
	if out.Code != http.StatusOK {
		f.t.Fatalf("http-token for %s: status %d %s", gatewayID, out.Code, out.Body.String())
	}
	if err := json.Unmarshal(out.Body.Bytes(), &token); err != nil {
		f.t.Fatalf("http-token for %s: %v", gatewayID, err)
	}
	return token
}

func TestGitHTTPTokenLifetimeIsNotCallerSupplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		token := newGitTokenFixture(t, nil).issue("gw1", `{"slug":"alice","ttlSeconds":3600}`)
		if want := time.Now().UnixMilli() + fiveMinutesMs; token.ExpiresAt != want {
			t.Fatalf("token expires at %d after a request for 3600 s, want %d", token.ExpiresAt, want)
		}
	})
}

func TestGitHTTPTokenIsReusedForTheSameGatewayOrganisationAndScope(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)

	first := fixture.issue("gw1", `{"slug":"alice"}`)
	second := fixture.issue("gw1", `{"slug":"alice"}`)

	if got := fixture.host.mintCount(); got != 1 {
		t.Fatalf("two calls inside the window minted %d tokens, want 1", got)
	}
	if second.Token != first.Token || second.ExpiresAt != first.ExpiresAt {
		t.Fatalf("second call returned %q expiring %d, want the first token %q expiring %d", second.Token, second.ExpiresAt, first.Token, first.ExpiresAt)
	}
}

func TestGitHTTPTokenIsMintedSeparatelyPerGatewayAndScope(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)

	serving := fixture.issue("gw1", `{"slug":"alice"}`)
	standby := fixture.issue("gw2", `{"slug":"alice"}`)
	if got := fixture.host.mintCount(); got != 2 {
		t.Fatalf("two gateways minted %d tokens, want 2", got)
	}
	if standby.Token == serving.Token || len(standby.Scopes) != 1 || standby.Scopes[0] != "read:repository" {
		t.Fatalf("standby gateway received %q with scopes %v", standby.Token, standby.Scopes)
	}

	fixture.store.users["u1"].Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "gw2"}
	promoted := fixture.issue("gw2", `{"slug":"alice"}`)
	if got := fixture.host.mintCount(); got != 3 {
		t.Fatalf("a new scope for the same gateway minted %d tokens in total, want 3", got)
	}
	if promoted.Token == standby.Token || len(promoted.Scopes) != 1 || promoted.Scopes[0] != "write:repository" {
		t.Fatalf("serving gateway received %q with scopes %v", promoted.Token, promoted.Scopes)
	}
	if again := fixture.issue("gw2", `{"slug":"alice"}`); again.Token != promoted.Token || fixture.host.mintCount() != 3 {
		t.Fatalf("repeat call returned %q after %d mints, want %q after 3", again.Token, fixture.host.mintCount(), promoted.Token)
	}
}

func TestGitHTTPTokenInsideTheRefreshMarginIsReplaced(t *testing.T) {
	start := time.UnixMilli(1_800_000_000_000)
	now := start
	fixture := newGitTokenFixture(t, func() time.Time { return now })

	first := fixture.issue("gw1", `{"slug":"alice"}`)
	if first.ExpiresAt != start.UnixMilli()+fiveMinutesMs {
		t.Fatalf("first token expires at %d, want %d", first.ExpiresAt, start.UnixMilli()+fiveMinutesMs)
	}

	now = start.Add(4*time.Minute - time.Millisecond)
	if kept := fixture.issue("gw1", `{"slug":"alice"}`); kept.Token != first.Token || fixture.host.mintCount() != 1 {
		t.Fatalf("call before the last minute returned %q after %d mints, want %q after 1", kept.Token, fixture.host.mintCount(), first.Token)
	}

	now = start.Add(4 * time.Minute)
	replaced := fixture.issue("gw1", `{"slug":"alice"}`)
	if replaced.Token == first.Token || fixture.host.mintCount() != 2 {
		t.Fatalf("call in the last minute returned %q after %d mints, want a new token after 2", replaced.Token, fixture.host.mintCount())
	}
	if replaced.ExpiresAt != now.UnixMilli()+fiveMinutesMs {
		t.Fatalf("replacement expires at %d, want %d", replaced.ExpiresAt, now.UnixMilli()+fiveMinutesMs)
	}
}

func TestFailedGitHTTPTokenMintIsNotCached(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)
	fixture.host.refuse = 1

	if out := fixture.request("gw1", `{"slug":"alice"}`); out.Code != http.StatusBadGateway {
		t.Fatalf("refused mint answered %d %s", out.Code, out.Body.String())
	}
	if token := fixture.issue("gw1", `{"slug":"alice"}`); token.Token != "minted-2" || fixture.host.mintCount() != 2 {
		t.Fatalf("retry after a refused mint returned %q after %d mints, want a fresh mint", token.Token, fixture.host.mintCount())
	}
}

func TestConcurrentGitHTTPTokenCallsShareOneMint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newGitTokenFixture(t, nil)
		fixture.host.hold = make(chan struct{})
		const callers = 8
		tokens := make(chan string, callers)
		for range callers {
			go func() {
				out := fixture.request("gw1", `{"slug":"alice"}`)
				var token hosts.GiteaHTTPToken
				_ = json.Unmarshal(out.Body.Bytes(), &token)
				tokens <- token.Token
			}()
		}
		synctest.Wait()
		close(fixture.host.hold)
		for range callers {
			if token := <-tokens; token != "minted-1" {
				t.Fatalf("a caller received %q, want the shared token", token)
			}
		}
		if got := fixture.host.mintCount(); got != 1 {
			t.Fatalf("%d concurrent calls minted %d tokens, want 1", callers, got)
		}
	})
}

func TestGitHTTPTokenMintOutlivesTheFirstCallerLeaving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newGitTokenFixture(t, nil)
		fixture.host.hold = make(chan struct{})
		leaving, leave := context.WithCancel(t.Context())
		defer leave()
		go fixture.requestWithin(leaving, "gw1", `{"slug":"alice"}`)
		synctest.Wait()
		second := make(chan *httptest.ResponseRecorder, 1)
		go func() { second <- fixture.request("gw1", `{"slug":"alice"}`) }()
		synctest.Wait()
		leave()
		synctest.Wait()
		close(fixture.host.hold)
		if out := <-second; out.Code != http.StatusOK || fixture.host.mintCount() != 1 {
			t.Fatalf("waiting caller answered %d %s after %d mints, want the shared token", out.Code, out.Body, fixture.host.mintCount())
		}
	})
}

func TestGitHTTPTokenCacheDropsItsOldestEntryAtCapacity(t *testing.T) {
	const capacity = 4096
	host := newFakeGitTokenHost(t)
	now := time.UnixMilli(1_800_000_000_000)
	cache := newScopedGitTokenCache(host.git, func() time.Time { return now })
	issue := func(slug, want string) {
		t.Helper()
		if token, err := cache.issue(t.Context(), "gw1", slug, "read:repository"); err != nil || token.Token != want {
			t.Fatalf("token for %s = (%+v, %v), want %q", slug, token, err, want)
		}
	}
	issue("oldest", "minted-1")
	issue("second", "minted-2")
	for i := 2; i < capacity; i++ {
		// remember scans the whole cache, so filling through it would take seconds.
		cache.serial++
		cache.entries[fmt.Sprintf("filler-%d", i)] = scopedGitTokenEntry{token: &hosts.GiteaHTTPToken{ExpiresAt: now.UnixMilli() + fiveMinutesMs}, serial: cache.serial}
	}
	issue("oldest", "minted-1")
	issue("newest", "minted-3")
	issue("second", "minted-2")
	issue("newest", "minted-3")
	issue("oldest", "minted-4")
}
