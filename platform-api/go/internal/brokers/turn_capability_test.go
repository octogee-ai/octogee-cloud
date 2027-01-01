package brokers

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func generateTestTurnKeyPair(t *testing.T) (pubPEM string, privPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
}

func TestTurnVerifierFromEnvAndRequestVerification(t *testing.T) {
	pub1, priv1 := generateTestTurnKeyPair(t)
	pub2, priv2 := generateTestTurnKeyPair(t)
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	signer1, err := turncap.NewSignerFromPEM(priv1, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	signer2, err := turncap.NewSignerFromPEM(priv2, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}

	// Unconfigured env returns nil verifier, which MUST fail closed on VerifyRequest.
	nilV, err := TurnVerifierFromEnv(func(string) string { return "" })
	if err != nil || nilV != nil {
		t.Fatalf("expected (nil, nil) when env unset, got (%v, %v)", nilV, err)
	}
	reqEmpty := httptest.NewRequest(http.MethodPost, "/", nil)
	if _, err := nilV.VerifyRequest(reqEmpty, nil, "gw-1"); err == nil {
		t.Fatal("nil TurnVerifier must fail closed")
	}

	// Invalid PEM fails fast at startup.
	if _, err := TurnVerifierFromEnv(func(k string) string {
		if k == "TURN_CAPABILITY_PUBLIC_KEY" {
			return "not-a-pem"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for malformed TURN_CAPABILITY_PUBLIC_KEY")
	}

	// Multi-key rotation via TURN_CAPABILITY_PUBLIC_KEYS (comma-separated and newline-concatenated).
	v, err := TurnVerifierFromEnv(func(k string) string {
		if k == "TURN_CAPABILITY_PUBLIC_KEYS" {
			return pub1 + "," + pub2
		}
		return ""
	}, turncap.WithVerifierClock(clock))
	if err != nil || v == nil {
		t.Fatalf("TurnVerifierFromEnv multi-key failed: %v", err)
	}

	baseClaims := turncap.Claims{
		GatewayID:   "gw-1",
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   strings.Repeat("c", 26),
		TurnID:      "turn-1",
		TaintClass:  turncap.TaintTrustedOwner,
	}
	tok1, _, err := signer1.Mint(baseClaims)
	if err != nil {
		t.Fatal(err)
	}
	tok2, _, err := signer2.Mint(baseClaims)
	if err != nil {
		t.Fatal(err)
	}

	// Header token succeeds for both rotated keys.
	for i, tok := range []string{tok1, tok2} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set(turncap.HeaderName, tok)
		got, err := v.VerifyRequest(req, nil, "gw-1")
		if err != nil {
			t.Fatalf("key %d header verify failed: %v", i+1, err)
		}
		if got.ActorUID != "u-owner" || got.WorkspaceID != "alice" || !got.IsOwner {
			t.Fatalf("unexpected claims: %+v", got)
		}
	}

	// Body turnToken accepted when header absent.
	gotBody, err := v.VerifyRequest(httptest.NewRequest(http.MethodPost, "/", nil), map[string]any{"turnToken": tok1}, "gw-1")
	if err != nil || gotBody.TurnID != "turn-1" {
		t.Fatalf("body turnToken verify failed: %+v err=%v", gotBody, err)
	}

	// Matching header + body succeeds.
	reqBothMatch := httptest.NewRequest(http.MethodPost, "/", nil)
	reqBothMatch.Header.Set(turncap.HeaderName, tok1)
	if _, err := v.VerifyRequest(reqBothMatch, map[string]any{"turnToken": tok1}, "gw-1"); err != nil {
		t.Fatalf("matching header+body should succeed: %v", err)
	}

	// Mismatched header + body MUST be rejected.
	reqMismatch := httptest.NewRequest(http.MethodPost, "/", nil)
	reqMismatch.Header.Set(turncap.HeaderName, tok1)
	if _, err := v.VerifyRequest(reqMismatch, map[string]any{"turnToken": tok2}, "gw-1"); err == nil {
		t.Fatal("expected error when header and body turnToken differ")
	}

	// Wrong gatewayId MUST be rejected.
	reqWrongGW := httptest.NewRequest(http.MethodPost, "/", nil)
	reqWrongGW.Header.Set(turncap.HeaderName, tok1)
	if _, err := v.VerifyRequest(reqWrongGW, nil, "gw-other"); err == nil {
		t.Fatal("expected error on boundGatewayID mismatch")
	}

	// Empty boundGatewayID MUST be rejected (never skip binding).
	if _, err := v.VerifyRequest(reqWrongGW, nil, ""); err == nil {
		t.Fatal("expected error when boundGatewayID is empty")
	}

	// Missing token MUST be rejected.
	if _, err := v.VerifyRequest(httptest.NewRequest(http.MethodPost, "/", nil), map[string]any{}, "gw-1"); err == nil {
		t.Fatal("expected error when token is missing")
	}

	// Expired token MUST be rejected.
	now = now.Add(10 * time.Minute)
	if _, err := v.VerifyRequest(reqWrongGW, nil, "gw-1"); err == nil {
		t.Fatal("expected error for expired token")
	}
}

func mintRawTestTurnToken(t *testing.T, privPEM string, claims turncap.Claims) string {
	t.Helper()
	priv, err := turncap.ParsePrivateKeyPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.Public().(ed25519.PublicKey)
	claims.Version = turncap.TokenVersion
	claims.KeyID = turncap.KeyIDFromPublicKey(pub)
	if claims.JTI == "" {
		claims.JTI = "0123456789abcdef0123456789abcdef"
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sigB64 := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(turncap.SigningDomain+"\n"+payloadB64)))
	return turncap.TokenPrefix + payloadB64 + "." + sigB64
}

// ownerTurnFixture is one owner whose coach signs turns for gateway gw-1.
type ownerTurnFixture struct {
	owner             *platformstate.PlatformUserRecord
	store             *mockBrokerAllStore
	now               time.Time
	pubPEM, privPEM   string
	ownerMM, coachDM  string
	workspaceIsActive bool
}

const ownerTurnAgent = "octogee-alice-coach"

func newOwnerTurnFixture(t *testing.T) *ownerTurnFixture {
	t.Helper()
	f := &ownerTurnFixture{now: time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC), ownerMM: strings.Repeat("a", 26), coachDM: strings.Repeat("d", 26), workspaceIsActive: true}
	f.pubPEM, f.privPEM = generateTestTurnKeyPair(t)
	slug := "alice"
	f.owner = &platformstate.PlatformUserRecord{
		UID: "u-owner", Slug: &slug, WorkspaceID: &slug, MattermostUserID: &f.ownerMM,
		Gateway:  &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"},
		OpenClaw: platformstate.UserOpenClawState{Status: "complete", AgentID: ownerTurnAgent},
	}
	f.store = &mockBrokerAllStore{
		users:    map[string]*platformstate.PlatformUserRecord{"u-owner": f.owner},
		slugs:    map[string]*platformstate.PlatformUserRecord{"alice": f.owner},
		roots:    map[string]*platformstate.GatewayRoot{"gw-1": {GatewayID: "gw-1", GatewayClass: "isolated", OwnerUID: strPtr("u-owner")}},
		secrets:  map[string]*platformstate.UserSecret{"u-owner:coachMattermost": {SecretID: "coachMattermost", Kind: "coach-mattermost", PersonalToken: "coach-pat"}},
		ws:       map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "u-owner", OwnerActive: &f.workspaceIsActive}},
		channels: map[string]*platformstate.WorkspaceChannel{"alice:coach-dm": {MattermostChannelID: &f.coachDM}},
	}
	return f
}

func (f *ownerTurnFixture) clock() time.Time { return f.now }

// verifier reads its keys and enforcement from the environment. An empty enforce means no verifier is configured.
func (f *ownerTurnFixture) verifier(t *testing.T, enforce string) *TurnVerifier {
	t.Helper()
	env := map[string]string{}
	if enforce != "" {
		env = map[string]string{"TURN_CAPABILITY_PUBLIC_KEY": f.pubPEM, "TURN_CAPABILITY_ENFORCE": enforce}
	}
	v, err := TurnVerifierFromEnv(func(k string) string { return env[k] }, turncap.WithVerifierClock(f.clock))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// token signs the owner's own turn in the coach channel, after change.
func (f *ownerTurnFixture) token(t *testing.T, change func(*turncap.Claims)) string {
	t.Helper()
	claims := turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: ownerTurnAgent,
		ActorUID: "u-owner", ActorMattermostUserID: f.ownerMM, IsOwner: true,
		ChannelID: f.coachDM, TurnID: "turn-1", TaintClass: turncap.TaintTrustedOwner,
		IssuedAt: f.now.Unix(), ExpiresAt: f.now.Add(5 * time.Minute).Unix(),
	}
	if change != nil {
		change(&claims)
	}
	return mintRawTestTurnToken(t, f.privPEM, claims)
}

func (f *ownerTurnFixture) requestContext() map[string]any {
	return map[string]any{
		"channel": "mattermost", "accountId": "alice-coach", "requesterSenderId": f.ownerMM,
		"nativeChannelId": f.coachDM, "to": "channel:" + f.coachDM,
	}
}

func (f *ownerTurnFixture) post(t *testing.T, h http.Handler, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set(turncap.HeaderName, token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(middleware.WithBoundTenant(t.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u-owner"})))
	return rec
}

func TestOwnerTurnDecision(t *testing.T) {
	f := newOwnerTurnFixture(t)
	signed := func(change func(*turncap.Claims)) string { return f.token(t, change) }
	taint := func(class turncap.TaintClass) string { return signed(func(c *turncap.Claims) { c.TaintClass = class }) }
	for _, tc := range []struct {
		name             string
		enforce, token   string
		owner, automates bool
	}{
		// Without a token, enforcement decides. The request also carries the older unsigned context.
		{"no token, no verifier", "", "", true, true},
		{"no token, rollout", "false", "", true, true},
		{"no token, enforced", "true", "", false, false},
		// A token that is present must always be good.
		{"invalid token, no verifier", "", "v1.invalid.token", false, false},
		{"invalid token, rollout", "false", "v1.invalid.token", false, false},
		{"invalid token, enforced", "true", "v1.invalid.token", false, false},
		{"own turn, no verifier", "", signed(nil), false, false},
		{"own turn, rollout", "false", signed(nil), true, true},
		{"own turn, enforced", "true", signed(nil), true, true},
		{"external content, rollout", "false", taint(turncap.TaintUntrustedExternal), false, false},

		{"external content", "true", taint(turncap.TaintUntrustedExternal), false, false},
		{"scheduled turn", "true", taint(turncap.TaintScheduled), false, false},
		{"collaborator class", "true", taint(turncap.TaintCollaborator), false, false},
		{"no class", "true", taint(""), false, false},
		{"collaborator", "true", signed(func(c *turncap.Claims) {
			c.ActorUID, c.IsOwner, c.TaintClass = "u-collab", false, turncap.TaintCollaborator
		}), false, false},
		{"not marked as the owner", "true", signed(func(c *turncap.Claims) { c.IsOwner = false }), false, false},
		{"another actor marked as the owner", "true", signed(func(c *turncap.Claims) { c.ActorUID = "u-other" }), false, false},
		{"no agent", "true", signed(func(c *turncap.Claims) { c.AgentID = "" }), false, false},
		{"another agent", "true", signed(func(c *turncap.Claims) { c.AgentID = "octogee-bob-coach" }), false, false},
		{"another workspace", "true", signed(func(c *turncap.Claims) { c.WorkspaceID = "bob" }), false, false},
		{"another gateway", "true", signed(func(c *turncap.Claims) { c.GatewayID = "gw-2" }), false, false},
		// Automations also need the owner's coach channel and Mattermost account.
		{"another channel", "true", signed(func(c *turncap.Claims) { c.ChannelID = strings.Repeat("e", 26) }), true, false},
		{"another Mattermost account", "true", signed(func(c *turncap.Claims) { c.ActorMattermostUserID = strings.Repeat("b", 26) }), true, false},
		{"no Mattermost account", "true", signed(func(c *turncap.Claims) { c.ActorMattermostUserID = "" }), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := OpenClawRuntimeDeps{Store: f.store, TurnVerifier: f.verifier(t, tc.enforce)}
			req := httptest.NewRequest(http.MethodPost, "/agent-usage-status", nil)
			if tc.token != "" {
				req.Header.Set(turncap.HeaderName, tc.token)
			}
			if got := deps.VerifyAgentOwner(t.Context(), req, "gw-1", ownerTurnAgent, "u-owner", f.owner); got != tc.owner {
				t.Errorf("acts as the owner: %v, want %v", got, tc.owner)
			}
			mm, channel, ok := deps.VerifyOwnerAutomation(t.Context(), req, "gw-1", ownerTurnAgent, "u-owner", f.owner, map[string]any{"requestContext": f.requestContext()})
			want := [2]string{}
			if tc.automates {
				want = [2]string{f.ownerMM, f.coachDM}
			}
			if ok != tc.automates || [2]string{mm, channel} != want {
				t.Errorf("manages automations: %v as %q in %q, want %v %q", ok, mm, channel, tc.automates, want)
			}
		})
	}
}

// The owner's record and the store may hold nothing beyond what the turn itself is checked against.
func TestOwnerTurnNeedsNoCoachStateOnTheAccount(t *testing.T) {
	f := newOwnerTurnFixture(t)
	f.owner.OpenClaw = platformstate.UserOpenClawState{}
	f.store.slugs, f.store.roots, f.store.secrets = nil, nil, nil
	deps := OpenClawRuntimeDeps{Store: f.store, TurnVerifier: f.verifier(t, "true")}
	req := httptest.NewRequest(http.MethodPost, "/agent-usage-status", nil)
	req.Header.Set(turncap.HeaderName, f.token(t, nil))
	if !deps.VerifyAgentOwner(t.Context(), req, "gw-1", ownerTurnAgent, "u-owner", f.owner) {
		t.Error("the owner's turn does not act as the owner")
	}
	if mm, channel, ok := deps.VerifyOwnerAutomation(t.Context(), req, "gw-1", ownerTurnAgent, "u-owner", f.owner, nil); !ok || mm != f.ownerMM || channel != f.coachDM {
		t.Errorf("manages automations: %v as %q in %q", ok, mm, channel)
	}
}

func TestModelKeyBrokerRequiresAnOwnerTurnExceptToInspect(t *testing.T) {
	const usage, inspect = `{"agentId":"octogee-alice-coach"}`, `{"agentId":"octogee-alice-coach","requesterUid":"u-owner"}`
	f := newOwnerTurnFixture(t)
	for _, tc := range []struct {
		name, enforce, token, path, body string
		inactive                         bool
		want                             int
	}{
		{name: "usage without a turn", enforce: "true", path: "/agent-usage-status", body: usage, want: 403},
		{name: "usage without a turn during rollout", enforce: "false", path: "/agent-usage-status", body: usage, want: 200},
		{name: "usage without a turn or a verifier", path: "/agent-usage-status", body: usage, want: 200},
		{name: "usage with an invalid token and no verifier", token: "v1.invalid.token", path: "/agent-usage-status", body: usage, want: 403},
		{name: "usage with an invalid token during rollout", enforce: "false", token: "v1.invalid.token", path: "/agent-usage-status", body: usage, want: 403},
		{name: "usage in the owner's turn", enforce: "true", token: f.token(t, nil), path: "/agent-usage-status", body: usage, want: 200},
		{name: "usage in a tainted turn", enforce: "true", token: f.token(t, func(c *turncap.Claims) { c.TaintClass = turncap.TaintScheduled }), path: "/agent-usage-status", body: usage, want: 403},
		{name: "inspection without a turn", enforce: "true", path: "/broker-inspect", body: inspect, want: 200},
		{name: "inspection for another user", enforce: "true", path: "/broker-inspect", body: `{"agentId":"octogee-alice-coach","requesterUid":"u-other"}`, want: 403},
		{name: "inspection with an invalid token", enforce: "true", token: "invalid", path: "/broker-inspect", body: inspect, want: 403},
		{name: "inspection of an inactive workspace", enforce: "true", path: "/broker-inspect", body: inspect, inactive: true, want: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.workspaceIsActive = !tc.inactive
			h := NewByokBrokerHandler(ByokBrokerDeps{
				TurnVerifier: OpenClawRuntimeDeps{Store: f.store, TurnVerifier: f.verifier(t, tc.enforce)}.VerifyAgentOwner,
				Store:        f.store, Secrets: &mockSecretStore{values: map[string]string{}}, TokenStore: &mockTokenStore{}, Now: f.clock,
			})
			if rec := f.post(t, h, tc.path, tc.token, tc.body); rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestOwnerAutomationBrokerAcceptsASignedProofOnlyDuringRollout(t *testing.T) {
	f := newOwnerTurnFixture(t)
	encode := func(v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	input := map[string]any{"agentId": ownerTurnAgent, "action": "list", "requestContext": f.requestContext()}
	signedInput, ts := encode(input), strconv.FormatInt(f.now.UnixMilli(), 10)
	proof := encode(map[string]any{"gatewayId": "gw-1", "proof": map[string]any{
		"timestamp": ts, "body": signedInput,
		"signature": ComputeProofSignature("octogee-owner-automation-v1", "coach-pat", ts, OwnerAutomationsProofPath, signedInput),
	}})
	input["gatewayId"] = "gw-1"
	unsigned := encode(input)
	noAgent := f.token(t, func(c *turncap.Claims) { c.AgentID = "" })
	type row struct {
		name, enforce, token, body string
		want                       int
		ownCheck                   bool // no shared owner check is configured, so the handler checks the turn itself
	}
	rows := []row{
		{"signed proof during rollout", "false", "", proof, 200, false},
		{"signed proof once enforced", "true", "", proof, 403, false},
		{"unsigned request during rollout", "false", "", unsigned, 403, false},
		{"owner's turn once enforced", "true", f.token(t, nil), unsigned, 200, false},
		{"turn without an agent", "true", noAgent, unsigned, 403, false},
		{"own check: owner's turn", "true", f.token(t, nil), unsigned, 200, true},
		{"own check: no turn", "true", "", unsigned, 403, true},
	}
	for name, change := range map[string]func(*turncap.Claims){
		"no agent":                   func(c *turncap.Claims) { c.AgentID = "" },
		"another agent":              func(c *turncap.Claims) { c.AgentID = "octogee-bob-coach" },
		"another workspace":          func(c *turncap.Claims) { c.WorkspaceID = "bob" },
		"not marked as the owner":    func(c *turncap.Claims) { c.IsOwner = false },
		"another actor":              func(c *turncap.Claims) { c.ActorUID = "u-other" },
		"external content":           func(c *turncap.Claims) { c.TaintClass = turncap.TaintUntrustedExternal },
		"another Mattermost account": func(c *turncap.Claims) { c.ActorMattermostUserID = strings.Repeat("b", 26) },
		"another channel":            func(c *turncap.Claims) { c.ChannelID = strings.Repeat("e", 26) },
	} {
		rows = append(rows, row{"own check: " + name, "true", f.token(t, change), unsigned, 403, true})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			deps := AuthBrokersDeps{Store: f.store, TurnVerifier: f.verifier(t, tc.enforce), Now: f.clock}
			if !tc.ownCheck {
				deps.VerifyOwnerTurn = OpenClawRuntimeDeps{Store: f.store, TurnVerifier: deps.TurnVerifier}.VerifyOwnerAutomation
			}
			h := NewOwnerAutomationAuthorizationBrokerHandler(deps)
			if rec := f.post(t, h, "/authorize", tc.token, tc.body); rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestTurnVerifierFromKeysEnforcesTurns(t *testing.T) {
	f := newOwnerTurnFixture(t)
	v, err := NewTurnVerifierFromPEM(f.pubPEM, turncap.WithVerifierClock(f.clock))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": f.token(t, nil)}, "gw-1"); err != nil || !v.Enforce() {
		t.Fatalf("owner's turn: %v, enforced %v", err, v.Enforce())
	}
	if v, err := NewTurnVerifierFromPEM("not a key"); err == nil || v != nil {
		t.Fatalf("unusable key gave %v, %v", v, err)
	}
}

func TestTurnEnforcementSettingMustBeUsable(t *testing.T) {
	for _, value := range []string{"true", "maybe"} {
		if _, err := TurnVerifierFromEnv(func(k string) string { return map[string]string{"TURN_CAPABILITY_ENFORCE": value}[k] }); err == nil {
			t.Errorf("TURN_CAPABILITY_ENFORCE=%s without a key was accepted", value)
		}
	}
}

func TestTurnVerifierPerGatewayRegistryAndDualAccept(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	clock := func() time.Time { return now }

	pubA, privA := generateTestTurnKeyPair(t)
	pubA2, privA2 := generateTestTurnKeyPair(t)
	pubB, privB := generateTestTurnKeyPair(t)
	pubLegacy, privLegacy := generateTestTurnKeyPair(t)

	signWith := func(privPEM, gw string) string {
		t.Helper()
		s, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(clock))
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := s.Mint(turncap.Claims{
			GatewayID:   gw,
			WorkspaceID: "ws-1",
			ActorUID:    "u-owner",
			IsOwner:     true,
			ChannelID:   "ch-1",
			TurnID:      "turn-1",
			TaintClass:  turncap.TaintTrustedOwner,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	var rotated atomic.Bool
	var lookups atomic.Int32
	lookup := func(_ context.Context, gatewayID string) (string, error) {
		lookups.Add(1)
		switch gatewayID {
		case "gw-a":
			if rotated.Load() {
				return pubA2, nil
			}
			return pubA, nil
		case "gw-b":
			return pubB, nil
		default:
			return "", nil
		}
	}

	// 1. Dual-accept rollout: legacy global key + per-gateway keys.
	dualVerifier, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		switch k {
		case "TURN_CAPABILITY_ENFORCE":
			return "true"
		case "TURN_CAPABILITY_PUBLIC_KEY":
			return pubLegacy
		default:
			return ""
		}
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup failed: %v", err)
	}
	dualVerifier.now = clock

	tokAForA := signWith(privA, "gw-a")
	tokAForB := signWith(privA, "gw-b") // Forged claim gw-b signed by gw-a's key
	tokBForB := signWith(privB, "gw-b")
	tokLegacyForUnregistered := signWith(privLegacy, "gw-legacy")
	tokLegacyForA := signWith(privLegacy, "gw-a")

	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokAForA}, "gw-a"); err != nil {
		t.Fatalf("per-gateway key A for gw-a failed: %v", err)
	}
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokBForB}, "gw-b"); err != nil {
		t.Fatalf("per-gateway key B for gw-b failed: %v", err)
	}
	// Cross-gateway forgery (key A signing token claiming gw-b) MUST fail even with dual-accept.
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokAForB}, "gw-b"); err == nil {
		t.Fatal("expected key A token claiming gw-b to be rejected")
	}
	// Legacy key works during dual-accept rollout window.
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokLegacyForUnregistered}, "gw-legacy"); err != nil {
		t.Fatalf("legacy key for gw-legacy failed during dual-accept: %v", err)
	}
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokLegacyForA}, "gw-a"); err != nil {
		t.Fatalf("legacy key for gw-a failed during dual-accept: %v", err)
	}

	// 2. Per-gateway key rotation refreshes on unknown kid without restarting.
	rotated.Store(true)
	now = now.Add(10 * time.Second)
	tokA2ForA := signWith(privA2, "gw-a")
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA2ForA}, "gw-a"); err != nil {
		t.Fatalf("rotated key A2 for gw-a failed: %v", err)
	}

	// 3. Strict per-gateway-only verifier (legacy global key removed): legacy token rejected, per-gateway accepted.
	strictPerGW, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("strict TurnVerifierFromEnvWithLookup without global key failed: %v", err)
	}
	strictPerGW.now = clock
	if _, err := strictPerGW.VerifyRequest(nil, map[string]any{"turnToken": tokA2ForA}, "gw-a"); err != nil {
		t.Fatalf("strict per-gateway verify failed: %v", err)
	}
	if _, err := strictPerGW.VerifyRequest(nil, map[string]any{"turnToken": tokLegacyForA}, "gw-a"); err == nil {
		t.Fatal("expected legacy token to be rejected when global legacy keys are unset")
	}
	if _, err := strictPerGW.VerifyRequest(nil, map[string]any{"turnToken": tokLegacyForUnregistered}, "gw-legacy"); err == nil {
		t.Fatal("expected unregistered gateway without legacy key to be rejected")
	}
}

func mintTestPerGatewayToken(t *testing.T, privPEM, gatewayID string, clock func() time.Time) string {
	t.Helper()
	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := signer.Mint(turncap.Claims{
		GatewayID:   gatewayID,
		WorkspaceID: "ws-1",
		AgentID:     "octogee-ws-1-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   "ch-1",
		TurnID:      "turn-1",
		TaintClass:  turncap.TaintTrustedOwner,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestTurnCapabilityStaleCacheGraceAndExpiryOnLookupFailure(t *testing.T) {
	pubA, privA := generateTestTurnKeyPair(t)
	pubA2, privA2 := generateTestTurnKeyPair(t)
	pubLegacy, _ := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	outageErr := errors.New("registry unavailable")
	var currentPEM atomic.Value
	currentPEM.Store(pubA)
	var failLookup atomic.Bool

	lookup := func(_ context.Context, gatewayID string) (string, error) {
		if failLookup.Load() {
			return "", outageErr
		}
		if gatewayID == "gw-1" {
			return currentPEM.Load().(string), nil
		}
		return "", nil
	}

	strictVerifier, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup strict: %v", err)
	}
	strictVerifier.now = clock

	dualVerifier, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		switch k {
		case "TURN_CAPABILITY_ENFORCE":
			return "true"
		case "TURN_CAPABILITY_PUBLIC_KEY":
			return pubLegacy
		default:
			return ""
		}
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup dual: %v", err)
	}
	dualVerifier.now = clock

	// T=0: populate cache for gw-1 with pubA.
	tokA := mintTestPerGatewayToken(t, privA, "gw-1", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); err != nil {
		t.Fatalf("initial strict verify failed: %v", err)
	}
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); err != nil {
		t.Fatalf("initial dual verify failed: %v", err)
	}

	// T=65s (past 60s TTL, within 30s stale grace): outage falls back to cached key.
	failLookup.Store(true)
	advance(defaultGatewayTurnKeyCacheTTL + 5*time.Second)
	tokA = mintTestPerGatewayToken(t, privA, "gw-1", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); err != nil {
		t.Fatalf("expected stale grace fallback within TTL+staleGrace, got: %v", err)
	}

	// T=90s (exact TTL + staleGrace boundary): still allowed.
	advance(defaultGatewayTurnKeyStaleGrace - 5*time.Second)
	tokA = mintTestPerGatewayToken(t, privA, "gw-1", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); err != nil {
		t.Fatalf("expected stale grace fallback at exact boundary, got: %v", err)
	}

	// T=91s (past TTL + staleGrace): MUST evict stale entry and fail closed!
	advance(time.Second)
	tokA = mintTestPerGatewayToken(t, privA, "gw-1", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); !errors.Is(err, outageErr) {
		t.Fatalf("expected outage error past stale grace, got: %v", err)
	}
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); err == nil {
		t.Fatal("expected dual verifier to reject expired per-gateway key past stale grace")
	}

	// Subsequent attempt during continued outage must remain rejected (evicted).
	advance(time.Second)
	tokA = mintTestPerGatewayToken(t, privA, "gw-1", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); !errors.Is(err, outageErr) {
		t.Fatalf("expected continued rejection after eviction, got: %v", err)
	}

	// Outage recovers with rotated key pubA2 after the per-gateway failure backoff window.
	currentPEM.Store(pubA2)
	failLookup.Store(false)
	advance(defaultGatewayTurnKeyRefreshWindow)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-1"); err == nil {
		t.Fatal("expected revoked key privA to be rejected after recovery")
	}
	tokA2 := mintTestPerGatewayToken(t, privA2, "gw-1", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokA2}, "gw-1"); err != nil {
		t.Fatalf("expected rotated key privA2 to succeed after recovery, got: %v", err)
	}
}

func TestTurnCapabilityConcurrentLookupSerializationDuringRotation(t *testing.T) {
	pubA, privA := generateTestTurnKeyPair(t)
	pubA2, privA2 := generateTestTurnKeyPair(t)
	pubB, privB := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var gwACalls atomic.Int32
	var gwAActive atomic.Int32
	var gwAMaxConcurrent atomic.Int32
	slowLookupEntered := make(chan struct{})
	releaseSlowLookup := make(chan struct{})

	lookup := func(_ context.Context, gatewayID string) (string, error) {
		if gatewayID == "gw-b" {
			return pubB, nil
		}
		if gatewayID != "gw-a" {
			return "", nil
		}
		cur := gwAActive.Add(1)
		for {
			prev := gwAMaxConcurrent.Load()
			if cur <= prev || gwAMaxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer gwAActive.Add(-1)

		call := gwACalls.Add(1)
		switch call {
		case 1:
			// Initial cache warm-up.
			return pubA, nil
		case 2:
			// Slow pre-rotation lookup that returns retired key pubA.
			close(slowLookupEntered)
			<-releaseSlowLookup
			return pubA, nil
		default:
			// Post-rotation lookup returns replacement key pubA2.
			return pubA2, nil
		}
	}

	v, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
	}
	v.now = clock

	// Warm cache with pubA, then expire TTL so the next call triggers slow pre-rotation refresh.
	tokAInitial := mintTestPerGatewayToken(t, privA, "gw-a", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokAInitial}, "gw-a"); err != nil {
		t.Fatalf("initial verify failed: %v", err)
	}
	advance(defaultGatewayTurnKeyCacheTTL + 5*time.Second)

	tokA := mintTestPerGatewayToken(t, privA, "gw-a", clock)
	tokA2 := mintTestPerGatewayToken(t, privA2, "gw-a", clock)
	tokB := mintTestPerGatewayToken(t, privB, "gw-b", clock)

	var wg sync.WaitGroup
	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)

	// Caller 1 starts slow pre-rotation refresh for gw-a.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-a")
		errCh1 <- err
	}()

	<-slowLookupEntered

	// While gw-a lookup is blocked, a different gateway (gw-b) must not be blocked.
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokB}, "gw-b"); err != nil {
		t.Fatalf("gw-b should not be blocked by gw-a lookup: %v", err)
	}

	waitForGWLockRefs := func(minRefs int, desc string) {
		t.Helper()
		waitDeadline := time.Now().Add(5 * time.Second)
		for {
			v.mu.Lock()
			l := v.gwLocks["gw-a"]
			refs := 0
			if l != nil {
				refs = l.refs
			}
			v.mu.Unlock()
			if refs >= minRefs {
				return
			}
			if time.Now().After(waitDeadline) {
				t.Fatalf("timed out waiting for %s to register lock reference (refs=%d, want >=%d)", desc, refs, minRefs)
			}
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
	}

	// A request that registers a lock reference and blocks waiting on gw-a's per-gateway lock
	// must return context.Canceled promptly when canceled while Caller 1 is still blocked, and
	// release its lock reference cleanly.
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	defer cancelWaiter()
	waitingReq := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(waiterCtx)
	waitingReq.Header.Set(turncap.HeaderName, tokA2)
	waiterErrCh := make(chan error, 1)
	go func() {
		_, err := v.VerifyRequest(waitingReq, nil, "gw-a")
		waiterErrCh <- err
	}()

	waitForGWLockRefs(2, "canceled waiter")
	select {
	case err := <-waiterErrCh:
		t.Fatalf("waiter returned before context cancellation: %v", err)
	default:
	}

	cancelWaiter()
	select {
	case err := <-waiterErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled for canceled waiting request, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled lock waiter to return")
	}

	v.mu.Lock()
	refsAfterCancel := 0
	if l := v.gwLocks["gw-a"]; l != nil {
		refsAfterCancel = l.refs
	}
	v.mu.Unlock()
	if refsAfterCancel != 1 {
		t.Fatalf("expected lock refs=1 after waiter cancellation while caller 1 holds lock, got %d", refsAfterCancel)
	}

	// Caller 2 arrives concurrently with a token signed by the rotated replacement key pubA2.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA2}, "gw-a")
		errCh2 <- err
	}()

	// Deterministically confirm Caller 2 has queued on gw-a's per-gateway lock before releasing Caller 1.
	waitForGWLockRefs(2, "caller 2")

	// Release slow pre-rotation lookup; serialization guarantees it completes before Caller 2's
	// rotation refresh, so pubA can never overwrite pubA2.
	close(releaseSlowLookup)
	wg.Wait()

	v.mu.Lock()
	leakedLocks := len(v.gwLocks)
	v.mu.Unlock()
	if leakedLocks != 0 {
		t.Fatalf("expected all per-gateway locks to be cleaned up, got %d remaining", leakedLocks)
	}

	if err := <-errCh1; err != nil {
		t.Fatalf("caller 1 (pre-rotation token) failed: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 (post-rotation token) failed: %v", err)
	}
	if got := gwAMaxConcurrent.Load(); got != 1 {
		t.Fatalf("expected serialized per-gateway lookups (max concurrent=1), got %d", got)
	}

	// Cache must now hold pubA2: tokA2 succeeds with zero additional lookups, and retired tokA is rejected.
	callsBefore := gwACalls.Load()
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA2}, "gw-a"); err != nil {
		t.Fatalf("cached rotated key verification failed: %v", err)
	}
	if gwACalls.Load() != callsBefore {
		t.Fatalf("expected cached hit for tokA2, got extra lookups: before=%d after=%d", callsBefore, gwACalls.Load())
	}
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-a"); err == nil {
		t.Fatal("expected retired key tokA to be rejected after rotation")
	}
}

func TestTurnCapabilityNoNegativeCacheOnUnregisteredGateway(t *testing.T) {
	pubLegacy, privLegacy := generateTestTurnKeyPair(t)
	pubGW, privGW := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var keysMu sync.Mutex
	registered := map[string]string{}
	lookup := func(_ context.Context, gatewayID string) (string, error) {
		keysMu.Lock()
		defer keysMu.Unlock()
		return registered[gatewayID], nil
	}

	dualVerifier, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		switch k {
		case "TURN_CAPABILITY_ENFORCE":
			return "true"
		case "TURN_CAPABILITY_PUBLIC_KEY":
			return pubLegacy
		default:
			return ""
		}
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup dual: %v", err)
	}
	dualVerifier.now = clock

	strictVerifier, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup strict: %v", err)
	}
	strictVerifier.now = clock

	// Step 1: gw-rollout has no per-gateway key yet; legacy token verifies via fallback,
	// and strict per-gateway verifier rejects it.
	tokLegacy := mintTestPerGatewayToken(t, privLegacy, "gw-rollout", clock)
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokLegacy}, "gw-rollout"); err != nil {
		t.Fatalf("legacy fallback verify failed: %v", err)
	}
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokLegacy}, "gw-rollout"); err == nil {
		t.Fatal("expected strict verifier to reject unregistered gateway")
	}

	// Step 2: Register gw-rollout's per-gateway key WITHOUT advancing the clock (0s elapsed).
	keysMu.Lock()
	registered["gw-rollout"] = pubGW
	keysMu.Unlock()

	// Step 3: Token signed by the newly registered per-gateway key MUST verify immediately!
	tokGW := mintTestPerGatewayToken(t, privGW, "gw-rollout", clock)
	if _, err := dualVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokGW}, "gw-rollout"); err != nil {
		t.Fatalf("dual verifier failed to pick up newly registered per-gateway key immediately: %v", err)
	}
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokGW}, "gw-rollout"); err != nil {
		t.Fatalf("strict verifier failed to pick up newly registered per-gateway key immediately: %v", err)
	}

	// Step 4: If the per-gateway key is later removed and TTL expires, cached verifier is evicted.
	keysMu.Lock()
	delete(registered, "gw-rollout")
	keysMu.Unlock()
	advance(defaultGatewayTurnKeyCacheTTL + time.Second)
	tokGW = mintTestPerGatewayToken(t, privGW, "gw-rollout", clock)
	if _, err := strictVerifier.VerifyRequest(nil, map[string]any{"turnToken": tokGW}, "gw-rollout"); err == nil {
		t.Fatal("expected removed per-gateway key to be evicted after TTL expiry")
	}
}

func TestTurnCapabilityPerGatewayRefreshCooldownAndFailureBackoff(t *testing.T) {
	pubGW, privGW := generateTestTurnKeyPair(t)
	_, bogusPriv1 := generateTestTurnKeyPair(t)
	_, bogusPriv2 := generateTestTurnKeyPair(t)
	_, bogusPriv3 := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 7, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var calls atomic.Int32
	var failErr error
	var failMu sync.Mutex
	lookup := func(ctx context.Context, gatewayID string) (string, error) {
		calls.Add(1)
		if ctx != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		failMu.Lock()
		e := failErr
		failMu.Unlock()
		if e != nil {
			return "", e
		}
		if gatewayID == "gw-cached" {
			return pubGW, nil
		}
		return "", nil
	}

	v, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
	}
	v.now = clock

	// 1. Distinct bogus KIDs within the per-gateway cooldown window only trigger one refresh lookup.
	validTok := mintTestPerGatewayToken(t, privGW, "gw-cached", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": validTok}, "gw-cached"); err != nil {
		t.Fatalf("initial cached verify failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 initial lookup, got %d", calls.Load())
	}
	for i, bp := range []string{bogusPriv1, bogusPriv2, bogusPriv3} {
		tok := mintTestPerGatewayToken(t, bp, "gw-cached", clock)
		if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-cached"); !errors.Is(err, turncap.ErrKeyNotFound) {
			t.Fatalf("bogus kid %d expected ErrKeyNotFound, got %v", i+1, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("distinct bogus KIDs must share one per-gateway refresh cooldown lookup (want 2 total calls, got %d)", calls.Load())
	}

	// After the cooldown window elapses, another unknown KID is allowed to refresh again.
	advance(defaultGatewayTurnKeyRefreshWindow + time.Millisecond)
	tokAfterCooldown := mintTestPerGatewayToken(t, bogusPriv2, "gw-cached", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokAfterCooldown}, "gw-cached"); !errors.Is(err, turncap.ErrKeyNotFound) {
		t.Fatalf("expected ErrKeyNotFound after cooldown refresh, got %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected refresh after cooldown window (want 3 total calls, got %d)", calls.Load())
	}

	// 2. Caller context cancellation must NOT poison failure backoff for an uncached gateway.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledReq := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(canceledCtx)
	canceledReq.Header.Set(turncap.HeaderName, validTok)
	if _, err := v.VerifyRequest(canceledReq, nil, "gw-uncached"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	callsBefore := calls.Load()

	// Real lookup error populates per-gateway backoff when no entry is cached.
	outage := errors.New("db down")
	failMu.Lock()
	failErr = outage
	failMu.Unlock()
	uncachedTok := mintTestPerGatewayToken(t, privGW, "gw-uncached", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": uncachedTok}, "gw-uncached"); !errors.Is(err, outage) {
		t.Fatalf("expected outage error on first uncached failure, got %v", err)
	}
	if calls.Load() != callsBefore+1 {
		t.Fatalf("canceled call must not have poisoned backoff; expected %d calls, got %d", callsBefore+1, calls.Load())
	}
	// Repeat request within backoff window returns cached outage error without calling lookup again.
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": uncachedTok}, "gw-uncached"); !errors.Is(err, outage) {
		t.Fatalf("expected backed-off outage error, got %v", err)
	}
	if calls.Load() != callsBefore+1 {
		t.Fatalf("expected backoff to suppress lookup during window; want %d calls, got %d", callsBefore+1, calls.Load())
	}
	// After backoff window elapses, lookup is retried and succeeds.
	failMu.Lock()
	failErr = nil
	failMu.Unlock()
	advance(defaultGatewayTurnKeyRefreshWindow + time.Millisecond)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": uncachedTok}, "gw-uncached"); !errors.Is(err, turncap.ErrKeyNotFound) {
		t.Fatalf("expected lookup retry after backoff (ErrKeyNotFound for unregistered gw), got %v", err)
	}
	if calls.Load() != callsBefore+2 {
		t.Fatalf("expected lookup retry after backoff window; want %d calls, got %d", callsBefore+2, calls.Load())
	}
}

func TestTurnCapabilityStaleGraceRefreshCooldownDuringOutage(t *testing.T) {
	pubA, privA := generateTestTurnKeyPair(t)
	_, bogusPriv := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	outageErr := errors.New("registry outage")
	var calls atomic.Int32
	var failLookup atomic.Bool
	stallFirstOutage := make(chan struct{})
	releaseFirstOutage := make(chan struct{})
	var stallOnce sync.Once

	lookup := func(_ context.Context, gatewayID string) (string, error) {
		if gatewayID != "gw-stale" {
			return "", nil
		}
		calls.Add(1)
		if failLookup.Load() {
			stallOnce.Do(func() {
				close(stallFirstOutage)
				<-releaseFirstOutage
			})
			return "", outageErr
		}
		return pubA, nil
	}

	v, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
	}
	v.now = clock

	// T=0: warm cache with pubA.
	tok := mintTestPerGatewayToken(t, privA, "gw-stale", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale"); err != nil {
		t.Fatalf("initial verify failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 initial lookup, got %d", calls.Load())
	}

	// T=65s (past 60s TTL, within 30s stale grace): registry stalls and fails.
	// Launch 6 concurrent requests so 1 performs the failing refresh and 5 wait on the per-gateway lock;
	// after the failing lookup finishes, the 5 waiters must hit the post-lock cooldown check and return
	// the stale verifier immediately without repeating the failing lookup.
	failLookup.Store(true)
	advance(defaultGatewayTurnKeyCacheTTL + 5*time.Second)
	tok = mintTestPerGatewayToken(t, privA, "gw-stale", clock)

	const concurrentCallers = 6
	errCh := make(chan error, concurrentCallers)
	var wg sync.WaitGroup
	for range concurrentCallers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, verr := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale")
			errCh <- verr
		}()
	}

	<-stallFirstOutage
	waitDeadline := time.Now().Add(5 * time.Second)
	for {
		v.mu.Lock()
		refs := 0
		if l := v.gwLocks["gw-stale"]; l != nil {
			refs = l.refs
		}
		v.mu.Unlock()
		if refs == concurrentCallers {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for concurrent callers to queue on lock (refs=%d)", refs)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}

	close(releaseFirstOutage)
	wg.Wait()
	close(errCh)
	for verr := range errCh {
		if verr != nil {
			t.Fatalf("concurrent stale-grace verify failed: %v", verr)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected exactly 1 failing refresh lookup across %d concurrent callers (total=2), got %d", concurrentCallers, got)
	}

	// Repeated requests within the 5s refresh cooldown hit the pre-lock stale cooldown path (0 extra lookups).
	for i := range 4 {
		advance(time.Second) // T=66s..69s
		tok = mintTestPerGatewayToken(t, privA, "gw-stale", clock)
		if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale"); err != nil {
			t.Fatalf("repeated stale-grace request %d failed: %v", i+1, err)
		}
	}
	// Unknown KID during stale-grace cooldown also stays suppressed and fails closed.
	bogusTok := mintTestPerGatewayToken(t, bogusPriv, "gw-stale", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": bogusTok}, "gw-stale"); !errors.Is(err, turncap.ErrKeyNotFound) {
		t.Fatalf("expected ErrKeyNotFound for bogus KID during stale-grace cooldown, got %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 0 extra lookups during stale-grace cooldown (total=2), got %d", got)
	}

	// T=70s+1ms (cooldown elapsed, still within stale grace): exactly 1 retry occurs, followed by another cooldown.
	advance(time.Second + time.Millisecond)
	tok = mintTestPerGatewayToken(t, privA, "gw-stale", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale"); err != nil {
		t.Fatalf("stale-grace retry after cooldown failed: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("expected 1 retry lookup after cooldown elapsed (total=3), got %d", got)
	}
	advance(time.Second) // T=71s+1ms, within new cooldown
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale"); err != nil {
		t.Fatalf("stale-grace verify during second cooldown failed: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("expected second cooldown to suppress lookup (total=3), got %d", got)
	}

	// T=89s: refresh attempt fails and sets lastRefreshAttemptAt = T+89s.
	advance(18 * time.Second) // T=89s+1ms
	tok = mintTestPerGatewayToken(t, privA, "gw-stale", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale"); err != nil {
		t.Fatalf("expected stale verifier at T=89s, got: %v", err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("expected lookup at T=89s (total=4), got %d", got)
	}

	// T=91s (past absolute TTL + staleGrace ceiling, even though lastRefreshAttemptAt was only 2s ago!):
	// MUST NOT serve stale verifier from cooldown; must attempt lookup, evict entry, and fail closed!
	advance(2 * time.Second) // T=91s+1ms
	tok = mintTestPerGatewayToken(t, privA, "gw-stale", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-stale"); !errors.Is(err, outageErr) {
		t.Fatalf("expected outageErr past absolute TTL+staleGrace ceiling even within cooldown, got %v", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("expected expiry lookup past TTL+staleGrace (total=5), got %d", got)
	}
}

func TestTurnCapabilityMalformedPEMUsesBackoffAndRecovers(t *testing.T) {
	pubA, privA := generateTestTurnKeyPair(t)
	pubA2, privA2 := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var keysMu sync.Mutex
	keys := map[string]string{
		"gw-bad":    "not-a-valid-pem",
		"gw-cached": pubA,
	}
	var badCalls atomic.Int32
	var cachedCalls atomic.Int32
	lookup := func(_ context.Context, gatewayID string) (string, error) {
		switch gatewayID {
		case "gw-bad":
			badCalls.Add(1)
		case "gw-cached":
			cachedCalls.Add(1)
		}
		keysMu.Lock()
		defer keysMu.Unlock()
		return keys[gatewayID], nil
	}

	v, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
	}
	v.now = clock

	// 1. Uncached gateway returning malformed PEM records failBackoff: repeated requests within backoff
	//    must NOT repeat registry lookups or PEM parsing.
	tokBad := mintTestPerGatewayToken(t, privA, "gw-bad", clock)
	for i := range 4 {
		if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokBad}, "gw-bad"); err == nil {
			t.Fatalf("attempt %d: expected error for malformed PEM", i+1)
		}
	}
	if got := badCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 lookup during malformed-PEM backoff, got %d", got)
	}

	// Publish valid PEM and advance past backoff window -> recovers cleanly.
	keysMu.Lock()
	keys["gw-bad"] = pubA
	keysMu.Unlock()
	advance(defaultGatewayTurnKeyRefreshWindow + time.Millisecond)
	tokBad = mintTestPerGatewayToken(t, privA, "gw-bad", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokBad}, "gw-bad"); err != nil {
		t.Fatalf("expected recovery after valid PEM published and backoff elapsed, got: %v", err)
	}
	if got := badCalls.Load(); got != 2 {
		t.Fatalf("expected 1 retry lookup after backoff (total=2), got %d", got)
	}

	// 2. Cached gateway past TTL (within stale grace) whose refresh returns malformed PEM:
	//    records refresh cooldown, serves stale verifier during cooldown with 0 extra lookups,
	//    and picks up a valid rotated PEM once cooldown elapses.
	tokCached := mintTestPerGatewayToken(t, privA, "gw-cached", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokCached}, "gw-cached"); err != nil {
		t.Fatalf("initial cached verify failed: %v", err)
	}
	keysMu.Lock()
	keys["gw-cached"] = "corrupted-pem-payload"
	keysMu.Unlock()
	advance(defaultGatewayTurnKeyCacheTTL + 5*time.Second)

	for i := range 4 {
		tokCached = mintTestPerGatewayToken(t, privA, "gw-cached", clock)
		if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokCached}, "gw-cached"); err != nil {
			t.Fatalf("stale-grace request %d during malformed-PEM cooldown failed: %v", i+1, err)
		}
		advance(time.Second)
	}
	if got := cachedCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 1 malformed-PEM refresh during stale-grace cooldown (total=2), got %d", got)
	}

	// Publish valid rotated PEM and advance past cooldown -> refreshes and accepts rotated key.
	keysMu.Lock()
	keys["gw-cached"] = pubA2
	keysMu.Unlock()
	advance(2 * time.Second)
	tokCached2 := mintTestPerGatewayToken(t, privA2, "gw-cached", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokCached2}, "gw-cached"); err != nil {
		t.Fatalf("expected rotated key recovery after malformed-PEM cooldown elapsed, got: %v", err)
	}
	if got := cachedCalls.Load(); got != 3 {
		t.Fatalf("expected 1 recovery lookup after cooldown (total=3), got %d", got)
	}
}

func TestTurnCapabilityLegacyTokenDoesNotSpendRotationRefreshCooldown(t *testing.T) {
	pubLegacy, privLegacy := generateTestTurnKeyPair(t)
	pubA, privA := generateTestTurnKeyPair(t)
	pubA2, privA2 := generateTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var currentPEM atomic.Value
	currentPEM.Store(pubA)
	var lookups atomic.Int32
	lookup := func(_ context.Context, gatewayID string) (string, error) {
		if gatewayID != "gw-rot" {
			return "", nil
		}
		lookups.Add(1)
		return currentPEM.Load().(string), nil
	}

	v, err := TurnVerifierFromEnvWithLookup(func(k string) string {
		switch k {
		case "TURN_CAPABILITY_ENFORCE":
			return "true"
		case "TURN_CAPABILITY_PUBLIC_KEY":
			return pubLegacy
		default:
			return ""
		}
	}, lookup, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
	}
	v.now = clock

	// T=0: warm cache for gw-rot with per-gateway key pubA.
	tokA := mintTestPerGatewayToken(t, privA, "gw-rot", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-rot"); err != nil {
		t.Fatalf("initial per-gateway verify failed: %v", err)
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("expected 1 initial lookup, got %d", got)
	}

	// Valid legacy global token for registered gateway gw-rot must verify via global legacy verifier
	// WITHOUT triggering a per-gateway registry refresh or spending the 5s refresh cooldown.
	tokLegacy := mintTestPerGatewayToken(t, privLegacy, "gw-rot", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokLegacy}, "gw-rot"); err != nil {
		t.Fatalf("legacy global token for registered gateway failed: %v", err)
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("legacy global token must not trigger per-gateway registry lookup (want 1, got %d)", got)
	}

	// Immediately (<1s later) rotate gw-rot's per-gateway key to pubA2 and present tokA2.
	// Because the legacy token did not consume the 5s cooldown, rotation refresh succeeds immediately.
	currentPEM.Store(pubA2)
	advance(100 * time.Millisecond)
	tokA2 := mintTestPerGatewayToken(t, privA2, "gw-rot", clock)
	if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA2}, "gw-rot"); err != nil {
		t.Fatalf("rotated per-gateway token immediately after legacy token failed: %v", err)
	}
	if got := lookups.Load(); got != 2 {
		t.Fatalf("expected 1 rotation refresh lookup (total=2), got %d", got)
	}
}

func TestTurnCapabilitySlowFetchRejectsExpiredCachePublishAndPreservesErrors(t *testing.T) {
	pubLegacy, privLegacy := generateTestTurnKeyPair(t)
	pubA, privA := generateTestTurnKeyPair(t)
	_, privUnknown := generateTestTurnKeyPair(t)

	t.Run("rejects slow fetch exceeding TTL plus staleGrace before publishing", func(t *testing.T) {
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		var slowLookup atomic.Bool
		slowLookup.Store(true)
		lookup := func(_ context.Context, gatewayID string) (string, error) {
			if gatewayID != "gw-slow" {
				return "", nil
			}
			if slowLookup.Load() {
				clockMu.Lock()
				now = now.Add(defaultGatewayTurnKeyCacheTTL + defaultGatewayTurnKeyStaleGrace + time.Second)
				clockMu.Unlock()
			}
			return pubA, nil
		}

		v, err := TurnVerifierFromEnvWithLookup(func(k string) string {
			if k == "TURN_CAPABILITY_ENFORCE" {
				return "true"
			}
			return ""
		}, lookup, turncap.WithVerifierClock(clock))
		if err != nil {
			t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
		}
		v.now = clock

		tok := mintTestPerGatewayToken(t, privA, "gw-slow", clock)
		if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-slow"); err == nil {
			t.Fatal("expected slow lookup exceeding max cache lifetime to fail closed")
		}
		v.mu.Lock()
		_, cached := v.byGateway["gw-slow"]
		v.mu.Unlock()
		if cached {
			t.Fatal("expected expired slow lookup result NOT to be published to cache")
		}

		// Subsequent fast lookup succeeds cleanly.
		slowLookup.Store(false)
		tok = mintTestPerGatewayToken(t, privA, "gw-slow", clock)
		if _, err := v.VerifyRequest(nil, map[string]any{"turnToken": tok}, "gw-slow"); err != nil {
			t.Fatalf("expected fast lookup to succeed after rejected slow lookup, got %v", err)
		}
	})

	t.Run("global legacy verifier fast-paths before per-gateway lock and preserves registry and per-GW errors", func(t *testing.T) {
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time { return now }

		inStalledLookup := make(chan struct{})
		releaseStalledLookup := make(chan struct{})
		coldErr := errors.New("cold registry down")
		refreshErr := errors.New("refresh registry down")
		var gwACalls atomic.Int32

		lookup := func(_ context.Context, gatewayID string) (string, error) {
			switch gatewayID {
			case "gw-stalled":
				close(inStalledLookup)
				<-releaseStalledLookup
				return "", nil
			case "gw-cold-err":
				return "", coldErr
			case "gw-a":
				if gwACalls.Add(1) == 1 {
					return pubA, nil
				}
				return "", refreshErr
			default:
				return "", nil
			}
		}

		dual, err := TurnVerifierFromEnvWithLookup(func(k string) string {
			switch k {
			case "TURN_CAPABILITY_ENFORCE":
				return "true"
			case "TURN_CAPABILITY_PUBLIC_KEY":
				return pubLegacy
			default:
				return ""
			}
		}, lookup, turncap.WithVerifierClock(clock))
		if err != nil {
			t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
		}
		dual.now = clock

		// Hold per-gateway lock for gw-stalled using an unknown-KID token, then verify a legacy-signed
		// token for the SAME gateway succeeds immediately without blocking on the registry lock.
		tokUnknownStalled := mintTestPerGatewayToken(t, privUnknown, "gw-stalled", clock)
		doneStalled := make(chan error, 1)
		go func() {
			_, verr := dual.VerifyRequest(nil, map[string]any{"turnToken": tokUnknownStalled}, "gw-stalled")
			doneStalled <- verr
		}()
		<-inStalledLookup

		tokLegacyStalled := mintTestPerGatewayToken(t, privLegacy, "gw-stalled", clock)
		if _, err := dual.VerifyRequest(nil, map[string]any{"turnToken": tokLegacyStalled}, "gw-stalled"); err != nil {
			t.Fatalf("legacy token should bypass per-gateway registry lock, got %v", err)
		}
		close(releaseStalledLookup)
		if err := <-doneStalled; !errors.Is(err, turncap.ErrKeyNotFound) {
			t.Fatalf("stalled unknown token expected ErrKeyNotFound, got %v", err)
		}

		// Cold registry lookup error is preserved (not masked by global ErrKeyNotFound).
		tokCold := mintTestPerGatewayToken(t, privUnknown, "gw-cold-err", clock)
		if _, err := dual.VerifyRequest(nil, map[string]any{"turnToken": tokCold}, "gw-cold-err"); !errors.Is(err, coldErr) {
			t.Fatalf("expected cold registry error %v, got %v", coldErr, err)
		}

		// Warm cache for gw-a with pubA.
		tokA := mintTestPerGatewayToken(t, privA, "gw-a", clock)
		if _, err := dual.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-a"); err != nil {
			t.Fatalf("initial gw-a verify failed: %v", err)
		}

		// Non-ErrKeyNotFound per-GW verification error (tampered signature) is preserved.
		tampered := tokA[:len(tokA)-4] + "AAAA"
		if tampered == tokA {
			tampered = tokA[:len(tokA)-4] + "BBBB"
		}
		if _, err := dual.VerifyRequest(nil, map[string]any{"turnToken": tampered}, "gw-a"); !errors.Is(err, turncap.ErrInvalidSignature) {
			t.Fatalf("expected ErrInvalidSignature preserved, got %v", err)
		}

		// Unknown-KID refresh lookup error is preserved (not masked by global ErrKeyNotFound).
		tokUnknownA := mintTestPerGatewayToken(t, privUnknown, "gw-a", clock)
		if _, err := dual.VerifyRequest(nil, map[string]any{"turnToken": tokUnknownA}, "gw-a"); !errors.Is(err, refreshErr) {
			t.Fatalf("expected refresh registry error %v, got %v", refreshErr, err)
		}
	})
}

// turnKeyRegistry counts how often the verifier asks for a gateway's keys.
type turnKeyRegistry struct {
	verifier *TurnVerifier
	now      time.Time
	pem      string
	err      error
	lookups  map[string]int
}

func newTurnKeyRegistry(t *testing.T) (*turnKeyRegistry, string) {
	t.Helper()
	pub, priv := generateTestTurnKeyPair(t)
	r := &turnKeyRegistry{now: time.UnixMilli(1_800_000_000_000), pem: pub, lookups: map[string]int{}}
	v, err := TurnVerifierFromEnvWithLookup(func(string) string { return "" }, func(_ context.Context, gatewayID string) (string, error) {
		r.lookups[gatewayID]++
		return r.pem, r.err
	})
	if err != nil {
		t.Fatal(err)
	}
	r.verifier = v.WithClock(func() time.Time { return r.now })
	return r, priv
}

func TestTurnKeyCacheWindowsToTheNanosecond(t *testing.T) {
	outage := errors.New("registry unavailable")
	registry, priv := newTurnKeyRegistry(t)
	start := registry.now
	check := func(after time.Duration, lookups int, want error) {
		t.Helper()
		registry.now = start.Add(after)
		token := mintTestPerGatewayToken(t, priv, "gw-1", func() time.Time { return registry.now })
		if _, err := registry.verifier.VerifyRequest(nil, map[string]any{"turnToken": token}, "gw-1"); !errors.Is(err, want) {
			t.Fatalf("after %s: %v, want %v", after, err, want)
		}
		if got := registry.lookups["gw-1"]; got != lookups {
			t.Fatalf("after %s: %d lookups, want %d", after, got, lookups)
		}
	}
	const tick = time.Nanosecond
	check(0, 1, nil)
	check(60*time.Second-tick, 1, nil)
	registry.err = outage
	check(60*time.Second, 2, nil)
	check(65*time.Second-tick, 2, nil)
	check(65*time.Second, 3, nil)
	check(90*time.Second-tick, 4, nil)
	check(90*time.Second+tick, 5, outage)
	check(95*time.Second, 5, outage)
	registry.err = nil
	check(95*time.Second+tick, 6, nil)
}

func TestTurnKeyCacheDropsItsOldestGatewayAtCapacity(t *testing.T) {
	for name, outage := range map[string]error{"keys": nil, "failures": errors.New("registry unavailable")} {
		t.Run(name, func(t *testing.T) {
			registry, _ := newTurnKeyRegistry(t)
			registry.err = outage
			look := func(gateway string, lookups int) {
				t.Helper()
				if _, err := registry.verifier.verifierForGateway(t.Context(), gateway, ""); !errors.Is(err, outage) {
					t.Fatalf("%s: %v, want %v", gateway, err, outage)
				}
				if got := registry.lookups[gateway]; got != lookups {
					t.Fatalf("%s was looked up %d times, want %d", gateway, got, lookups)
				}
			}
			for i := range 2048 {
				look(fmt.Sprintf("gw-%d", i), 1)
			}
			look("gw-0", 1)
			look("gw-2048", 1)
			look("gw-1", 1)
			look("gw-0", 2)
		})
	}
}

// A token of the wrong type is still a token: it must neither verify nor open the legacy path.
func TestTurnTokenThatIsNotAStringIsRefused(t *testing.T) {
	registry, _ := newTurnKeyRegistry(t)
	for _, token := range []any{1.0, true, []any{"token"}, map[string]any{"token": "value"}} {
		body := map[string]any{"turnToken": token}
		if registry.verifier.AllowLegacyFallback(nil, body) {
			t.Errorf("turnToken %v opened the legacy path", token)
		}
		if _, err := registry.verifier.VerifyRequest(nil, body, "gw-1"); !errors.Is(err, turncap.ErrInvalidToken) {
			t.Errorf("turnToken %v: %v, want %v", token, err, turncap.ErrInvalidToken)
		}
	}
	if !registry.verifier.AllowLegacyFallback(nil, map[string]any{"turnToken": nil}) {
		t.Error("a null turnToken closed the legacy path before enforcement")
	}
}
