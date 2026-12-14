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
	server *httptest.Server
	hold   chan struct{}
	refuse int

	mu     sync.Mutex
	minted []mintedGitToken
}

func newFakeGitTokenHost(t *testing.T) *fakeGitTokenHost {
	t.Helper()
	fake := &fakeGitTokenHost{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	t.Cleanup(fake.server.Close)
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
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{
		APIBaseURL: fake.server.URL + "/api/v1",
		Token:      func() string { return "fixture" },
		AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
			return &hosts.GiteaAdminBasicAuth{Username: "fixture", Password: "fixture"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &gitTokenFixture{
		t:       t,
		handler: NewGiteaAdminHandler(GiteaAdminDeps{GitHost: git, Store: store, Now: now}),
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

func TestGitHTTPTokenLivesFiveMinutes(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)

	before := time.Now().UnixMilli()
	token := fixture.issue("gw1", `{"slug":"alice"}`)
	after := time.Now().UnixMilli()

	if token.ExpiresAt < before+fiveMinutesMs || token.ExpiresAt > after+fiveMinutesMs {
		t.Fatalf("token lives %d ms, want %d ms", token.ExpiresAt-before, fiveMinutesMs)
	}
}

func TestGitHTTPTokenLifetimeIsNotCallerSupplied(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)

	before := time.Now().UnixMilli()
	token := fixture.issue("gw1", `{"slug":"alice","ttlSeconds":3600}`)
	after := time.Now().UnixMilli()

	if token.ExpiresAt < before+fiveMinutesMs || token.ExpiresAt > after+fiveMinutesMs {
		t.Fatalf("token lives %d ms after a request for 3600 s, want %d ms", token.ExpiresAt-before, fiveMinutesMs)
	}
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
	fixture := newGitTokenFixture(t, nil)
	hold := make(chan struct{})
	fixture.host.hold = hold

	const callers = 8
	tokens := make([]hosts.GiteaHTTPToken, callers)
	var done sync.WaitGroup
	for i := range callers {
		done.Go(func() { tokens[i] = fixture.issue("gw1", `{"slug":"alice"}`) })
	}
	deadline := time.Now().Add(10 * time.Second)
	for fixture.host.mintCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(hold)
	done.Wait()

	if got := fixture.host.mintCount(); got != 1 {
		t.Fatalf("%d concurrent calls minted %d tokens, want 1", callers, got)
	}
	for i, token := range tokens {
		if token.Token != tokens[0].Token {
			t.Fatalf("caller %d received %q, want %q", i, token.Token, tokens[0].Token)
		}
	}
}

func TestGitHTTPTokenMintOutlivesTheFirstCallerLeaving(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)
	hold := make(chan struct{})
	fixture.host.hold = hold

	leaving, leave := context.WithCancel(context.Background())
	var first *httptest.ResponseRecorder
	var done sync.WaitGroup
	done.Go(func() { first = fixture.requestWithin(leaving, "gw1", `{"slug":"alice"}`) })
	deadline := time.Now().Add(10 * time.Second)
	for fixture.host.mintCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	var second *httptest.ResponseRecorder
	done.Go(func() { second = fixture.request("gw1", `{"slug":"alice"}`) })
	time.Sleep(50 * time.Millisecond)
	leave()
	time.Sleep(50 * time.Millisecond)
	close(hold)
	done.Wait()

	if second.Code != http.StatusOK || fixture.host.mintCount() != 1 {
		t.Fatalf("waiting caller answered %d %s after %d mints (first caller %d), want the shared token", second.Code, second.Body.String(), fixture.host.mintCount(), first.Code)
	}
}

func TestGitHTTPTokenCacheDropsItsOldestEntryAtCapacity(t *testing.T) {
	fixture := newGitTokenFixture(t, nil)
	const capacity = 4096
	for i := range capacity {
		slug := fmt.Sprintf("org-%d", i)
		uid := "uid-" + slug
		fixture.store.users[uid] = &platformstate.PlatformUserRecord{UID: uid, Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}
	}
	request := func(i int) hosts.GiteaHTTPToken {
		return fixture.issue("gw1", fmt.Sprintf(`{"slug":"org-%d"}`, i))
	}

	oldest := request(0)
	for i := 1; i < capacity; i++ {
		request(i)
	}
	if kept := request(0); kept.Token != oldest.Token || fixture.host.mintCount() != capacity {
		t.Fatalf("a full cache returned %q after %d mints, want %q after %d", kept.Token, fixture.host.mintCount(), oldest.Token, capacity)
	}

	fixture.issue("gw1", `{"slug":"alice"}`)
	newest := fixture.host.mintCount()
	if dropped := request(0); dropped.Token == oldest.Token || fixture.host.mintCount() != newest+1 {
		t.Fatalf("the oldest entry survived an entry past capacity: %q after %d mints", dropped.Token, fixture.host.mintCount())
	}
	if kept := request(capacity - 1); fixture.host.mintCount() != newest+1 {
		t.Fatalf("a recent entry was dropped: %q after %d mints", kept.Token, fixture.host.mintCount())
	}
}
