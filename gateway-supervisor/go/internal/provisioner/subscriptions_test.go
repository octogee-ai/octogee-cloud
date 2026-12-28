package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/byosubsyncback"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

func TestSubscriptionRoutes(t *testing.T) {
	for _, provider := range []string{"device-auth", "claude-sso", "google-plan"} {
		t.Run(provider, func(t *testing.T) {
			var calls []subscriptionInput
			handler := NewHTTPHandler(ServerOptions{InternalServiceKey: "fixture", SubscriptionCall: func(_ context.Context, p string, in subscriptionInput) (json.RawMessage, error) {
				if p != provider {
					t.Fatalf("wrong manager %q", p)
				}
				calls = append(calls, in)
				if in.FlowID == "missing" {
					return nil, nil
				}
				if in.FlowID == "unavailable" {
					return nil, fmt.Errorf("private detail")
				}
				return json.RawMessage(`{"flowId":"fixture-flow"}`), nil
			}})
			check := func(method, path, body, key string, status int) {
				t.Helper()
				req := httptest.NewRequest(method, "/internal/byosub/"+provider+path, strings.NewReader(body))
				req.Header.Set(InternalServiceKeyHeader, key)
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != status || strings.Contains(res.Body.String(), "private detail") || (status == 200 && strings.TrimSpace(res.Body.String()) != `{"flowId":"fixture-flow"}`) {
					t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
				}
			}
			check("POST", "/start", `{"agentId":"main"}`, "", 401)
			check("POST", "/start", `{"agentId":"../"}`, "fixture", 400)
			check("GET", "/status/fixture-flow", "", "", 401)
			if len(calls) > 0 {
				t.Fatal("invalid inputs reached provider")
			}
			check("POST", "/start", `{"agentId":"main"}`, "fixture", 200)
			check("GET", "/status/fixture-flow", "", "fixture", 200)
			if calls[0].Action != "start" || calls[0].AgentID != "main" || calls[1].Action != "status" || calls[1].FlowID != "fixture-flow" {
				t.Fatal("unexpected manager requests")
			}
			if provider != "device-auth" {
				check("POST", "/submit", `{"flowId":"fixture-flow","code":"test"}`, "fixture", 200)
				if calls[2].Action != "submit" || calls[2].Code != "test" {
					t.Fatal("missing submit")
				}
			}
			check("GET", "/status/missing", "", "fixture", 404)
			check("GET", "/status/unavailable", "", "fixture", 503)
		})
	}
}

func TestOpenClawSubscriptionWorker(t *testing.T) {
	worker := newNativeSubscriptionManager(t.TempDir(), nil, nil, "", nil)
	defer worker.close()
	var wg sync.WaitGroup
	for _, provider := range []string{"device-auth", "claude-sso", "google-plan"} {
		wg.Go(func() {
			got, err := worker.call(t.Context(), provider, subscriptionInput{Action: "status", FlowID: "unknown"})
			if err != nil || string(got) != "null" {
				t.Errorf("%s status returned %s: %v", provider, got, err)
			}
		})
	}
	wg.Wait()
}

func TestParseSubscriptionPromptsAndCallbackInputs(t *testing.T) {
	codex := parseCodexDeviceAuth("\x1b[32mOpen https://auth.openai.com/device and enter ABCD-1234 (expires in 15 minutes)\x1b[0m")
	if codex == nil || codex.UserCode != "ABCD-1234" || codex.ExpiresInMinutes == nil || *codex.ExpiresInMinutes != 15 {
		t.Fatalf("unexpected codex parse: %+v", codex)
	}
	if parseCodexDeviceAuth("just plain output") != nil {
		t.Fatal("expected nil on missing device prompt")
	}

	sso := parseClaudeSsoPrompt("Visit https://claude.com/cai/oauth/authorize?code_challenge=abc&state=xyz\nPaste code here if prompted >")
	if sso == nil || !strings.Contains(sso.VerificationURL, "claude.com/cai/oauth/authorize") {
		t.Fatalf("unexpected claude sso parse: %+v", sso)
	}
	if parseClaudeSsoPrompt("https://claude.com/cai/oauth/authorize?a=1") != nil {
		t.Fatal("expected nil without prompt marker")
	}

	if code, reason := parseGooglePlanCallbackInput(`"http://127.0.0.1:8787/oauth2callback?code=g-code&state=s1"`, "s1", "https://accounts.google.com/o/oauth2/v2/auth"); reason != "" || code != "g-code" {
		t.Fatalf("callback url parse got code=%q reason=%q", code, reason)
	}
	if _, reason := parseGooglePlanCallbackInput("http://127.0.0.1:8787/oauth2callback?code=x&state=stale", "s1", ""); !strings.Contains(reason, "older sign-in attempt") {
		t.Fatalf("stale state reason = %q", reason)
	}
	if _, reason := parseGooglePlanCallbackInput("https://accounts.google.com/signin/oauth/error?error=org", "s1", ""); !strings.Contains(reason, "Access blocked") {
		t.Fatalf("oauth error url reason = %q", reason)
	}
}

func TestGooglePlanManagerStartSubmitDpopAndCapture(t *testing.T) {
	now := int64(1_700_000_000_000)
	var captureBody map[string]string

	mgr := newGooglePlanManager(t.TempDir(), "internal-k", func(k string) string {
		switch k {
		case "OPENCLAW_GOOGLE_PLAN_CLIENT_ID":
			return "cid"
		case "OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET":
			return "csec"
		case "OCTOGEE_API_URL":
			return "http://octogee-api.local"
		default:
			return ""
		}
	}, nil)
	mgr.nowMs = func() int64 { return now }

	started, err := mgr.start("octogee-alice-coach")
	if err != nil || started.FlowID == "" || started.State != "awaiting_user" {
		t.Fatalf("start failed: %+v %v", started, err)
	}
	reused, err := mgr.start("octogee-alice-coach")
	if err != nil || reused.FlowID != started.FlowID {
		t.Fatalf("expected live flow reuse: %+v %v", reused, err)
	}

	parsedAuthURL, _ := url.Parse(started.VerificationURL)
	state := parsedAuthURL.Query().Get("state")
	nonce := parsedAuthURL.Query().Get("nonce")

	refreshCalls := 0
	mgr.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			if r.URL.Host == "octogee-api.local" {
				_ = json.Unmarshal(raw, &captureBody)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
			form, _ := url.ParseQuery(string(raw))
			headers := http.Header{"Content-Type": {"application/json"}}
			var body []byte
			status := 200
			if form.Get("grant_type") == "authorization_code" {
				hdr := "eyJhbGciOiJSUzI1NiJ9"
				clmRaw, _ := json.Marshal(map[string]any{
					"iss":   "https://accounts.google.com",
					"aud":   "cid",
					"sub":   "user-123",
					"email": "alice@example.com",
					"nonce": nonce,
					"exp":   float64(now/1000 + 3600),
				})
				clm := base64.RawURLEncoding.EncodeToString(clmRaw)
				body, _ = json.Marshal(map[string]any{
					"access_token":  "acc-1",
					"refresh_token": "ref-1",
					"expires_in":    float64(3600),
					"scope":         googlePlanScope,
					"id_token":      hdr + "." + clm + ".sig",
				})
			} else {
				refreshCalls++
				if refreshCalls == 1 {
					status = 400
					headers.Set("dpop-nonce", "srv-nonce-1")
					body = []byte(`{"error":"use_dpop_nonce"}`)
				} else {
					parts := strings.Split(r.Header.Get("DPoP"), ".")
					if len(parts) != 3 {
						t.Fatal("invalid DPoP JWT format")
					}
					payBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
					if !strings.Contains(string(payBytes), `"nonce":"srv-nonce-1"`) {
						t.Fatalf("expected retry with srv-nonce-1, got %s", payBytes)
					}
					body, _ = json.Marshal(map[string]any{
						"access_token":  "acc-2",
						"refresh_token": "ref-2",
						"expires_in":    float64(7200),
						"scope":         googlePlanScope,
					})
				}
			}
			return &http.Response{
				StatusCode: status,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(string(body))),
			}, nil
		}),
	}

	res := mgr.submit(t.Context(), started.FlowID, "http://127.0.0.1:8787/oauth2callback?code=c1&state="+state)
	if res == nil || res.State != "connected" || refreshCalls != 2 {
		t.Fatalf("submit failed: res=%+v refreshCalls=%d", res, refreshCalls)
	}
	if captureBody["flowId"] != started.FlowID || !strings.Contains(captureBody["credential"], `"access":"acc-2"`) {
		t.Fatalf("unexpected capture payload: %+v", captureBody)
	}
	if _, err := buildGooglePlanAuthProfilesStore(captureBody["credential"]); err != nil {
		t.Fatalf("google store builder failed: %v", err)
	}
}

type subscriptionStores struct {
	t      *testing.T
	root   string
	home   string
	reader byosubsyncback.NodeStoreReader
}

func newSubscriptionStores(t *testing.T, agents ...string) subscriptionStores {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is required to open OpenClaw's SQLite stores")
	}
	s := subscriptionStores{t: t, root: t.TempDir(), home: t.TempDir()}
	for _, agent := range agents {
		if err := os.MkdirAll(s.dir(agent), 0o700); err != nil {
			t.Fatal(err)
		}
		s.sql(agent, "CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT, updated_at INTEGER)")
		s.sql(agent, "CREATE TABLE auth_profile_state (state_key TEXT PRIMARY KEY, state_json TEXT, updated_at INTEGER)")
	}
	return s
}

func (s subscriptionStores) dir(agent string) string {
	return filepath.Join(s.root, "agents", agent, "agent")
}

func (s subscriptionStores) sql(agent, statement string, values ...string) {
	s.t.Helper()
	script := `import { DatabaseSync } from "node:sqlite"; const [file, sql, ...values] = process.argv.slice(1); new DatabaseSync(file).prepare(sql).run(...values);`
	args := append([]string{"--input-type=module", "-e", script, filepath.Join(s.dir(agent), "openclaw-agent.sqlite"), statement}, values...)
	if out, err := exec.CommandContext(s.t.Context(), "node", args...).CombinedOutput(); err != nil {
		s.t.Fatalf("%s: %v %s", statement, err, out)
	}
}

func (s subscriptionStores) save(agent string, profiles map[string]any) {
	s.t.Helper()
	raw, _ := json.Marshal(map[string]any{"version": 1, "profiles": profiles})
	s.sql(agent, "INSERT INTO auth_profile_store VALUES ('primary', ?, 1)", string(raw))
}

func (s subscriptionStores) profiles(agent string) map[string]any {
	s.t.Helper()
	raw, err := s.reader.ReadAuthProfileStore(s.t.Context(), s.dir(agent))
	if err != nil {
		s.t.Fatal(err)
	}
	var store map[string]any
	if raw != nil {
		_ = json.Unmarshal([]byte(*raw), &store)
	}
	return asMap(store["profiles"])
}

func (s subscriptionStores) corrupt(agent string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir(agent), "openclaw-agent.sqlite"), []byte(strings.Repeat("not a database ", 64)), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s subscriptionStores) nativeLogin() string {
	s.t.Helper()
	login := filepath.Join(s.home, ".claude", ".credentials.json")
	if err := errors.Join(os.MkdirAll(filepath.Dir(login), 0o700), os.WriteFile(login, []byte("{}"), 0o600)); err != nil {
		s.t.Fatal(err)
	}
	return login
}

func (s subscriptionStores) reconcile(in subscriptionInput) (map[string]any, error) {
	rpc := &savedConfigRPC{}
	rpc.save("a")
	raw, err := reconcileOpenClawProfiles(s.t.Context(), s.root, s.home, in, rpc, func(string) string { return "" }, nil)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, err
}

func codexLogin(access, refresh string, expires time.Time) (credential, token string) {
	claims, _ := json.Marshal(map[string]any{"jti": access, "exp": expires.Unix()})
	token = "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	raw, _ := json.Marshal(map[string]any{"tokens": map[string]any{"access_token": token, "refresh_token": refresh}})
	return string(raw), token
}

func TestStoredSubscriptionNeverReplacesALiveLogin(t *testing.T) {
	const coach = "octogee-alice-coach"
	const openai, google = byosubsyncback.OpenAICodexDefaultProfileID, byosubsyncback.GooglePlanDefaultProfileID
	type obj = map[string]any
	now := time.Now()
	later, earlier := now.Add(time.Hour), now.Add(-time.Hour)
	stored, storedAccess := codexLogin("stored", "stored-refresh", later)
	storedExpired, _ := codexLogin("stored", "stored-refresh", earlier)
	dpop := obj{"jwk": obj{"kty": "EC", "crv": "P-256", "x": "x", "y": "y", "d": "d"}}
	googleLogin := func(access, refresh string, expires time.Time) obj {
		return obj{"type": "oauth", "provider": "google", "access": access, "refresh": refresh, "expires": expires.UnixMilli(), "dpop": dpop}
	}
	storedGoogle, _ := json.Marshal(googleLogin("stored", "stored-refresh", later))
	login := func(access, refresh string, expires int64) obj {
		return obj{"type": "oauth", "provider": "openai", "access": access, "refresh": refresh, "expires": expires}
	}
	fence := func(state, refresh string) obj {
		digest := sha256.Sum256(fmt.Appendf(nil, `["openclaw.oauth-refresh-generation",1,%q,"openai","refresh",%q]`, openai, refresh))
		prefix := "openclaw-oauth-refresh-fence:v1:" + strings.Repeat("a", 32) + ":" + state
		return login(prefix+"access:"+strings.Repeat("b", 64), prefix+"refresh:"+hex.EncodeToString(digest[:]), 1)
	}
	rejected := func(until time.Time) string {
		raw, _ := json.Marshal(obj{"usageStats": obj{openai: obj{"disabledReason": "auth_permanent", "disabledUntil": until.UnixMilli()}}})
		return string(raw)
	}
	for _, tc := range []struct {
		name       string
		profile    string
		live       obj
		state      string
		credential string
		replaced   bool
		wantErr    bool
	}{
		{name: "no login yet", profile: openai, credential: stored, replaced: true},
		{name: "healthy login that OpenClaw rotated", profile: openai, live: login("live", "rotated", later.UnixMilli()), credential: stored},
		{name: "expired login, new sign-in", profile: openai, live: login("live", "old", earlier.UnixMilli()), credential: stored, replaced: true},
		{name: "expired login, same refresh token", profile: openai, live: login("live", "stored-refresh", earlier.UnixMilli()), credential: stored},
		{name: "expired login, same access token", profile: openai, live: login(storedAccess, "rotated", earlier.UnixMilli()), credential: stored},
		{name: "expired login, expired credential", profile: openai, live: login("live", "old", earlier.UnixMilli()), credential: storedExpired},
		{name: "refresh in progress", profile: openai, live: fence("", "old"), credential: stored},
		{name: "refresh failed for this credential", profile: openai, live: fence("failed:", "stored-refresh"), credential: stored},
		{name: "refresh failed for an older sign-in", profile: openai, live: fence("failed:", "old"), credential: stored, replaced: true},
		{name: "login rejected for good", profile: openai, live: login("live", "old", later.UnixMilli()), state: rejected(later), credential: stored, replaced: true},
		{name: "rejection has lapsed", profile: openai, live: login("live", "old", later.UnixMilli()), state: rejected(earlier), credential: stored},
		{name: "malformed credential", profile: openai, live: login("live", "old", earlier.UnixMilli()), credential: `{"tokens":{}}`, wantErr: true},
		{name: "healthy Google login", profile: google, live: googleLogin("live", "rotated", later), credential: string(storedGoogle)},
		{name: "expired Google login keeps its refresh token", profile: google, live: googleLogin("live", "stored-refresh", earlier), credential: string(storedGoogle), replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stores := newSubscriptionStores(t, coach)
			broker := obj{"type": "api_key", "provider": "openrouter", "key": "broker"}
			saved := obj{"openrouter:default": broker}
			if tc.live != nil {
				saved[tc.profile] = tc.live
			}
			stores.save(coach, saved)
			if tc.state != "" {
				stores.sql(coach, "INSERT INTO auth_profile_state VALUES ('primary', ?, 1)", tc.state)
			}
			before := stores.profiles(coach)
			provider, _, _ := strings.Cut(tc.profile, ":")
			out, err := stores.reconcile(subscriptionInput{AgentID: coach, AgentIDs: []string{coach}, Credentials: []fleetbroker.SubscriptionCredential{{Provider: provider, Credential: tc.credential}}})
			if (err != nil) != tc.wantErr || !tc.wantErr && out["ready"] != true {
				t.Fatalf("%v: %v", out, err)
			}
			after := stores.profiles(coach)
			if !reflect.DeepEqual(after["openrouter:default"], broker) {
				t.Fatal("the broker profile changed")
			}
			if tc.replaced {
				if asMap(after[tc.profile])["refresh"] != "stored-refresh" || reflect.DeepEqual(after, before) {
					t.Fatalf("kept %v", after[tc.profile])
				}
			} else if !reflect.DeepEqual(after, before) {
				t.Fatalf("replaced the live login with %v", after[tc.profile])
			}
		})
	}
}

func TestDisconnectedSubscriptionLeavesEveryStore(t *testing.T) {
	const coach, project = "octogee-alice-coach", "octogee-alice-proj-web-coach"
	const openai, claude, google = byosubsyncback.OpenAICodexDefaultProfileID, byosubsyncback.ClaudeCLIDefaultProfileID, byosubsyncback.GooglePlanDefaultProfileID
	type obj = map[string]any
	login := obj{"type": "oauth", "access": "live", "refresh": "live"}
	stored, _ := codexLogin("stored", "stored-refresh", time.Now().Add(time.Hour))
	connected := []fleetbroker.SubscriptionCredential{{Provider: "openai", Credential: stored}}
	expired := []fleetbroker.SubscriptionCredential{{Provider: "anthropic", Credential: `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`}}
	refuse := func(agent string) func(subscriptionStores) {
		return func(s subscriptionStores) {
			for _, change := range []string{"UPDATE", "DELETE"} {
				s.sql(agent, "CREATE TRIGGER refuse_"+change+" BEFORE "+change+" ON auth_profile_store BEGIN SELECT RAISE(ABORT, 'store refused'); END")
			}
		}
	}
	for _, tc := range []struct {
		name         string
		agents       []string
		saved        map[string]obj
		setup        func(subscriptionStores)
		credentials  []fleetbroker.SubscriptionCredential
		disconnected []string
		want         map[string][]string
		nativeStays  bool
		wantErr      bool
	}{
		{name: "one provider", agents: []string{coach, project}, saved: map[string]obj{coach: {claude: login, google: login, "openrouter:default": login}, project: {claude: login}},
			disconnected: []string{"anthropic"}, want: map[string][]string{coach: {google, "openrouter:default"}}},
		{name: "nothing of ours was stored", agents: []string{coach}, saved: map[string]obj{coach: {"openrouter:default": login}},
			disconnected: []string{"openai", "anthropic", "google"}, want: map[string][]string{coach: {"openrouter:default"}}, nativeStays: true},
		{name: "expired sign-in", agents: []string{coach}, saved: map[string]obj{coach: {claude: login, "openrouter:default": login}},
			credentials: expired, want: map[string][]string{coach: {"openrouter:default"}}},
		{name: "shared store keeps the only copy", agents: []string{"main", coach, project}, saved: map[string]obj{"main": {claude: login}, coach: {openai: login, claude: login}, project: {openai: login, google: login}},
			credentials: connected, disconnected: []string{"anthropic", "google"}, want: map[string][]string{"main": {openai}}},
		{name: "one store refuses the removal", agents: []string{coach, project}, saved: map[string]obj{coach: {claude: login, google: login}, project: {claude: login}}, setup: refuse(coach),
			disconnected: []string{"anthropic"}, want: map[string][]string{coach: {claude, google}}, wantErr: true},
		{name: "shared store refuses the removal", agents: []string{"main", coach}, saved: map[string]obj{"main": {claude: login}, coach: {claude: login}}, setup: refuse("main"),
			disconnected: []string{"anthropic"}, want: map[string][]string{"main": {claude}}, wantErr: true},
		{name: "agent keeps its own copy of a shared login", agents: []string{"main", coach}, saved: map[string]obj{"main": {}, coach: {openai: login}}, setup: refuse(coach),
			credentials: connected, disconnected: []string{"anthropic"}, want: map[string][]string{"main": {openai}, coach: {openai}}, nativeStays: true, wantErr: true},
		{name: "stuck Codex file blocks only the Codex login", agents: []string{"main", coach}, saved: map[string]obj{"main": {claude: login}, coach: {openai: login, claude: login}}, setup: func(s subscriptionStores) {
			if err := os.MkdirAll(filepath.Join(s.dir("main"), "codex-home", "auth.json", "held"), 0o700); err != nil {
				s.t.Fatal(err)
			}
		}, credentials: connected, disconnected: []string{"anthropic"}, want: map[string][]string{coach: {openai}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stores := newSubscriptionStores(t, tc.agents...)
			for agent, profiles := range tc.saved {
				stores.save(agent, profiles)
			}
			native := stores.nativeLogin()
			if tc.setup != nil {
				tc.setup(stores)
			}
			agents := slices.DeleteFunc(slices.Clone(tc.agents), func(id string) bool { return id == "main" })
			out, err := stores.reconcile(subscriptionInput{AgentID: coach, AgentIDs: agents, Credentials: tc.credentials, Disconnected: tc.disconnected})
			if (err != nil) != tc.wantErr || (out["ready"] == true) == tc.wantErr {
				t.Errorf("reported %v, %v", out, err)
			}
			for _, agent := range tc.agents {
				if got := slices.Sorted(maps.Keys(stores.profiles(agent))); !slices.Equal(got, tc.want[agent]) {
					t.Errorf("%s holds %v, want %v", agent, got, tc.want[agent])
				}
			}
			if _, err := os.Stat(native); (err == nil) != tc.nativeStays {
				t.Errorf("native Claude login: %v", err)
			}
		})
	}
}

func TestDisconnectRetriesUntilTheNativeClaudeLoginIsGone(t *testing.T) {
	const coach, project = "octogee-alice-coach", "octogee-alice-proj-web-coach"
	const claude, google = byosubsyncback.ClaudeCLIDefaultProfileID, byosubsyncback.GooglePlanDefaultProfileID
	stores := newSubscriptionStores(t, coach, project)
	login := map[string]any{"type": "oauth", "access": "live", "refresh": "live"}
	stores.save(coach, map[string]any{claude: login, google: login})
	stores.save(project, map[string]any{claude: login})
	native := stores.nativeLogin()
	disconnect := func() (map[string]any, error) {
		return stores.reconcile(subscriptionInput{AgentID: coach, AgentIDs: []string{coach, project}, Disconnected: []string{"anthropic", "google"}})
	}

	if err := errors.Join(os.Remove(native), os.MkdirAll(filepath.Join(native, "held"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if out, err := disconnect(); err == nil {
		t.Fatalf("reported %v while the login stays", out)
	}
	if _, kept := stores.profiles(coach)[google]; kept {
		t.Fatal("the held Claude login blocked another provider's removal")
	}

	if err := os.Remove(filepath.Join(native, "held")); err != nil {
		t.Fatal(err)
	}
	if out, err := disconnect(); err != nil || out["ready"] != true {
		t.Fatalf("retry: %v, %v", out, err)
	}
	if _, err := os.Stat(native); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the retry left the login: %v", err)
	}
	if len(stores.profiles(coach)) != 0 || len(stores.profiles(project)) != 0 {
		t.Fatal("the retry left a stored profile")
	}

	native = stores.nativeLogin()
	if out, err := disconnect(); err != nil || out["ready"] != true {
		t.Fatalf("after the owner signed in: %v, %v", out, err)
	}
	if _, err := os.Stat(native); err != nil {
		t.Fatalf("removed a login this gateway did not write: %v", err)
	}
}

func TestDisconnectSurvivesAnUnreadableStore(t *testing.T) {
	const broken, healthy = "octogee-alice-coach", "octogee-alice-proj-web-coach"
	const claude, google = byosubsyncback.ClaudeCLIDefaultProfileID, byosubsyncback.GooglePlanDefaultProfileID
	login := map[string]any{"type": "oauth", "access": "live", "refresh": "live"}
	corrupt := func(s subscriptionStores) { s.corrupt(broken) }
	truncated := func(s subscriptionStores) {
		s.sql(broken, "INSERT INTO auth_profile_store VALUES ('primary', ?, 1)", `{"version":1,"profiles":{`)
	}
	for name, tc := range map[string]struct {
		damage      func(subscriptionStores)
		saved       map[string]any
		nativeStays bool
	}{
		"corrupt file, another store proves the login is ours":       {damage: corrupt, saved: map[string]any{claude: login, google: login}},
		"corrupt file, nobody knows whose login it is":               {damage: corrupt, saved: map[string]any{google: login}, nativeStays: true},
		"malformed profiles, another store proves the login is ours": {damage: truncated, saved: map[string]any{claude: login, google: login}},
		"malformed profiles, nobody knows whose login it is":         {damage: truncated, saved: map[string]any{google: login}, nativeStays: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stores := newSubscriptionStores(t, broken, healthy)
			stores.save(healthy, tc.saved)
			native := stores.nativeLogin()
			tc.damage(stores)
			if out, err := stores.reconcile(subscriptionInput{AgentID: broken, AgentIDs: []string{broken, healthy}, Disconnected: []string{"anthropic", "google"}}); err == nil {
				t.Fatalf("reported %v with an unreadable store", out)
			}
			if left := stores.profiles(healthy); len(left) != 0 {
				t.Errorf("the healthy store still holds %v", slices.Sorted(maps.Keys(left)))
			}
			if _, err := os.Stat(native); (err == nil) != tc.nativeStays {
				t.Errorf("native Claude login: %v", err)
			}
		})
	}
}

func TestClaudeLoginIsNeverWrittenWithoutItsStoredProfile(t *testing.T) {
	const coach = "octogee-alice-coach"
	credential := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli())
	connect := subscriptionInput{AgentID: coach, AgentIDs: []string{coach}, Credentials: []fleetbroker.SubscriptionCredential{{Provider: "anthropic", Credential: credential}}}

	stores := newSubscriptionStores(t, coach)
	native := filepath.Join(stores.home, ".claude", ".credentials.json")
	if out, err := stores.reconcile(connect); err != nil || out["ready"] != true {
		t.Fatalf("connect: %v, %v", out, err)
	}
	if _, stored := stores.profiles(coach)[byosubsyncback.ClaudeCLIDefaultProfileID]; !stored {
		t.Fatal("the connected login has no stored profile")
	}
	if written, err := os.ReadFile(native); err != nil || !strings.Contains(string(written), `"refreshToken": "r"`) {
		t.Fatalf("native Claude login: %v", err)
	}

	if err := os.Remove(native); err != nil {
		t.Fatal(err)
	}
	stores.corrupt(coach)
	if out, err := stores.reconcile(connect); err == nil {
		t.Fatalf("reported %v without a stored profile", out)
	}
	if _, err := os.Stat(native); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote a login that no later disconnect can recognize: %v", err)
	}
}

func TestFailedClaudeConnectionLeavesTheOwnersLogin(t *testing.T) {
	const coach = "octogee-alice-coach"
	const claude, google = byosubsyncback.ClaudeCLIDefaultProfileID, byosubsyncback.GooglePlanDefaultProfileID
	credential := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"new-access","refreshToken":"new-refresh","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli())
	block := func(s subscriptionStores, path string) {
		if err := errors.Join(os.RemoveAll(path), os.MkdirAll(filepath.Join(path, "held"), 0o700)); err != nil {
			s.t.Fatal(err)
		}
	}
	saved := map[string]any{google: map[string]any{"type": "oauth", "access": "live", "refresh": "live"}}
	for name, tc := range map[string]struct {
		saved   map[string]any
		prevent func(stores subscriptionStores, native string)
	}{
		"login cannot be written": {saved: saved, prevent: func(s subscriptionStores, native string) { block(s, native+".tmp") }},
		"profile cannot be stored": {saved: saved, prevent: func(s subscriptionStores, _ string) {
			s.sql(coach, "CREATE TRIGGER refuse BEFORE INSERT ON auth_profile_store BEGIN SELECT RAISE(ABORT, 'refused'); END")
		}},
		"login cannot be replaced":                       {saved: saved, prevent: block},
		"login cannot be replaced, no profile before it": {prevent: block},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stores := newSubscriptionStores(t, coach)
			if tc.saved != nil {
				stores.save(coach, tc.saved)
			}
			native := stores.nativeLogin()
			tc.prevent(stores, native)
			before, err := os.Stat(native)
			if err != nil {
				t.Fatal(err)
			}
			intact := func(when string) {
				t.Helper()
				after, err := os.Stat(native)
				if err != nil || !os.SameFile(before, after) {
					t.Fatalf("%s: the owner's login changed: %v", when, err)
				}
				if got := stores.profiles(coach); len(got) != len(tc.saved) || got[claude] != nil {
					t.Fatalf("%s: stored profiles %v", when, slices.Sorted(maps.Keys(got)))
				}
			}

			if out, err := stores.reconcile(subscriptionInput{AgentID: coach, AgentIDs: []string{coach}, Credentials: []fleetbroker.SubscriptionCredential{{Provider: "anthropic", Credential: credential}}}); err == nil {
				t.Fatalf("reported %v", out)
			}
			intact("failed connection")
			if left, err := os.Stat(native + ".tmp"); err == nil && !left.IsDir() {
				t.Fatal("left the new login in its temporary file")
			}
			if out, err := stores.reconcile(subscriptionInput{AgentID: coach, AgentIDs: []string{coach}, Disconnected: []string{"anthropic"}}); err != nil {
				t.Fatalf("disconnect: %v, %v", out, err)
			}
			intact("disconnect")
		})
	}
}
