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
	"net/http"
	"net/http/httptest"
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

func TestVerifyAgentOwnerAndVerifyOwnerAutomationRequireSignedTurnTokens(t *testing.T) {
	pubPEM, privPEM := generateTestTurnKeyPair(t)
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewTurnVerifierFromPEM(pubPEM, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatal(err)
	}

	slug := "alice"
	active := true
	ownerMM := strings.Repeat("a", 26)
	coachDM := strings.Repeat("d", 26)
	otherCh := strings.Repeat("e", 26)
	u := &platformstate.PlatformUserRecord{
		UID:              "u-owner",
		Slug:             &slug,
		WorkspaceID:      &slug,
		MattermostUserID: &ownerMM,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"},
	}
	store := &mockBrokerAllStore{
		users:    map[string]*platformstate.PlatformUserRecord{"u-owner": u},
		ws:       map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "u-owner", OwnerActive: &active}},
		channels: map[string]*platformstate.WorkspaceChannel{"alice:coach-dm": {MattermostChannelID: &coachDM}},
	}
	deps := OpenClawRuntimeDeps{Store: store, TurnVerifier: verifier}

	mint := func(c turncap.Claims) string {
		tok, _, err := signer.Mint(c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	validOwnerTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", ActorMattermostUserID: ownerMM, IsOwner: true,
		ChannelID: coachDM, TurnID: "turn-1", TaintClass: turncap.TaintTrustedOwner,
	})
	taintedOwnerTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", ActorMattermostUserID: ownerMM, IsOwner: true,
		ChannelID: coachDM, TurnID: "turn-2", TaintClass: turncap.TaintUntrustedExternal,
	})
	wrongChTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", ActorMattermostUserID: ownerMM, IsOwner: true,
		ChannelID: otherCh, TurnID: "turn-3", TaintClass: turncap.TaintTrustedOwner,
	})

	// VerifyAgentOwner: missing token fails closed, tainted fails closed, valid succeeds.
	reqNoTok := httptest.NewRequest(http.MethodPost, "/agent-usage-status", nil)
	if deps.VerifyAgentOwner(t.Context(), reqNoTok, "gw-1", "octogee-alice-coach", "u-owner", u) {
		t.Fatal("VerifyAgentOwner must reject missing token")
	}
	reqTainted := httptest.NewRequest(http.MethodPost, "/agent-usage-status", nil)
	reqTainted.Header.Set(turncap.HeaderName, taintedOwnerTok)
	if deps.VerifyAgentOwner(t.Context(), reqTainted, "gw-1", "octogee-alice-coach", "u-owner", u) {
		t.Fatal("VerifyAgentOwner must reject untrusted_external tainted turn")
	}
	reqValid := httptest.NewRequest(http.MethodPost, "/agent-usage-status", nil)
	reqValid.Header.Set(turncap.HeaderName, validOwnerTok)
	if !deps.VerifyAgentOwner(t.Context(), reqValid, "gw-1", "octogee-alice-coach", "u-owner", u) {
		t.Fatal("VerifyAgentOwner should accept valid owner turn token")
	}

	// VerifyOwnerAutomation: requires trusted_owner + coach-dm channel + valid signature.
	if _, _, ok := deps.VerifyOwnerAutomation(t.Context(), reqNoTok, "gw-1", "octogee-alice-coach", "u-owner", u, nil); ok {
		t.Fatal("VerifyOwnerAutomation must reject missing token")
	}
	if _, _, ok := deps.VerifyOwnerAutomation(t.Context(), reqTainted, "gw-1", "octogee-alice-coach", "u-owner", u, nil); ok {
		t.Fatal("VerifyOwnerAutomation must reject untrusted_external tainted turn")
	}
	reqWrongCh := httptest.NewRequest(http.MethodPost, "/authorize", nil)
	reqWrongCh.Header.Set(turncap.HeaderName, wrongChTok)
	if _, _, ok := deps.VerifyOwnerAutomation(t.Context(), reqWrongCh, "gw-1", "octogee-alice-coach", "u-owner", u, nil); ok {
		t.Fatal("VerifyOwnerAutomation must reject non-coach-dm channel")
	}
	mm, ch, ok := deps.VerifyOwnerAutomation(t.Context(), reqValid, "gw-1", "octogee-alice-coach", "u-owner", u, nil)
	if !ok || mm != ownerMM || ch != coachDM {
		t.Fatalf("VerifyOwnerAutomation valid token failed: ok=%v mm=%q ch=%q", ok, mm, ch)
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

func TestVerifyAgentOwnerEnforcesTrustedOwnerTaintAllowlistAndNonEmptyAgentID(t *testing.T) {
	pubPEM, privPEM := generateTestTurnKeyPair(t)
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewTurnVerifierFromPEM(pubPEM, turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatal(err)
	}

	slug := "alice"
	active := true
	ownerMM := strings.Repeat("a", 26)
	coachDM := strings.Repeat("d", 26)
	u := &platformstate.PlatformUserRecord{
		UID:              "u-owner",
		Slug:             &slug,
		WorkspaceID:      &slug,
		MattermostUserID: &ownerMM,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"},
		OpenClaw:         platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"},
	}
	store := &mockBrokerAllStore{
		users:    map[string]*platformstate.PlatformUserRecord{"u-owner": u},
		slugs:    map[string]*platformstate.PlatformUserRecord{"alice": u},
		roots:    map[string]*platformstate.GatewayRoot{"gw-1": {GatewayID: "gw-1", GatewayClass: "isolated", OwnerUID: strPtr("u-owner")}},
		ws:       map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "u-owner", OwnerActive: &active}},
		channels: map[string]*platformstate.WorkspaceChannel{"alice:coach-dm": {MattermostChannelID: &coachDM}},
	}
	rtDeps := OpenClawRuntimeDeps{Store: store, TurnVerifier: verifier}
	byokH := NewByokBrokerHandler(ByokBrokerDeps{
		TurnVerifier: rtDeps.VerifyAgentOwner,
		Store:        store,
		Secrets:      &mockSecretStore{values: map[string]string{}},
		TokenStore:   &mockTokenStore{},
		Now:          clock,
	})
	gwCtx := middleware.WithBoundTenant(t.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u-owner"})

	mint := func(c turncap.Claims) string {
		t.Helper()
		tok, _, err := signer.Mint(c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	scheduledOwnerTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", IsOwner: true, ChannelID: coachDM, TurnID: "turn-sched",
		TaintClass: turncap.TaintScheduled,
	})
	collabTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-collab", IsOwner: false, ChannelID: coachDM, TurnID: "turn-collab",
		TaintClass: turncap.TaintCollaborator,
	})
	collabOwnerRawTok := mintRawTestTurnToken(t, privPEM, turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", IsOwner: true, ChannelID: coachDM, TurnID: "turn-collab-owner",
		TaintClass: turncap.TaintCollaborator, IssuedAt: now.Unix(), ExpiresAt: now.Add(5 * time.Minute).Unix(),
	})
	emptyTaintOwnerRawTok := mintRawTestTurnToken(t, privPEM, turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", IsOwner: true, ChannelID: coachDM, TurnID: "turn-empty-taint",
		TaintClass: "", IssuedAt: now.Unix(), ExpiresAt: now.Add(5 * time.Minute).Unix(),
	})
	emptyAgentIDTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "",
		ActorUID: "u-owner", ActorMattermostUserID: ownerMM, IsOwner: true,
		ChannelID: coachDM, TurnID: "turn-no-agent", TaintClass: turncap.TaintTrustedOwner,
	})

	for name, tok := range map[string]string{
		"scheduled owner taint":    scheduledOwnerTok,
		"collaborator non-owner":   collabTok,
		"collaborator owner taint": collabOwnerRawTok,
		"empty owner taint":        emptyTaintOwnerRawTok,
		"empty agentId":            emptyAgentIDTok,
	} {
		req := httptest.NewRequest(http.MethodPost, "/agent-usage-status", strings.NewReader(`{"agentId":"octogee-alice-coach"}`)).WithContext(gwCtx)
		req.Header.Set(turncap.HeaderName, tok)
		rec := httptest.NewRecorder()
		byokH.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403 from byok /agent-usage-status, got %d: %s", name, rec.Code, rec.Body.String())
		}
	}

	validOwnerTok := mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", ActorMattermostUserID: ownerMM, IsOwner: true,
		ChannelID: coachDM, TurnID: "turn-valid-owner", TaintClass: turncap.TaintTrustedOwner,
	})
	reqValidOwner := httptest.NewRequest(http.MethodPost, "/agent-usage-status", strings.NewReader(`{"agentId":"octogee-alice-coach"}`)).WithContext(gwCtx)
	reqValidOwner.Header.Set(turncap.HeaderName, validOwnerTok)
	recValidOwner := httptest.NewRecorder()
	byokH.ServeHTTP(recValidOwner, reqValidOwner)
	if recValidOwner.Code != http.StatusOK {
		t.Fatalf("valid trusted_owner token: expected 200 from byok /agent-usage-status, got %d: %s", recValidOwner.Code, recValidOwner.Body.String())
	}

	// VerifyOwnerAutomation and OwnerAutomationAuthorizationBroker must also reject empty agentId.
	reqEmptyAgent := httptest.NewRequest(http.MethodPost, "/authorize", nil)
	reqEmptyAgent.Header.Set(turncap.HeaderName, emptyAgentIDTok)
	if _, _, ok := rtDeps.VerifyOwnerAutomation(t.Context(), reqEmptyAgent, "gw-1", "octogee-alice-coach", "u-owner", u, nil); ok {
		t.Fatal("VerifyOwnerAutomation must reject empty agentId")
	}
	oaH := NewOwnerAutomationAuthorizationBrokerHandler(AuthBrokersDeps{Store: store, TurnVerifier: verifier, Now: clock})
	oaBody := `{"gatewayId":"gw-1","agentId":"octogee-alice-coach","action":"list"}`
	reqOA := httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(oaBody)).WithContext(gwCtx)
	reqOA.Header.Set(turncap.HeaderName, emptyAgentIDTok)
	recOA := httptest.NewRecorder()
	oaH.ServeHTTP(recOA, reqOA)
	if recOA.Code != http.StatusForbidden {
		t.Fatalf("owner-automations with empty agentId expected 403, got %d: %s", recOA.Code, recOA.Body.String())
	}
}

func TestTurnCapabilityStagedRolloutFallbackAndStrictEnforcement(t *testing.T) {
	pubPEM, privPEM := generateTestTurnKeyPair(t)
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// TURN_CAPABILITY_ENFORCE=true without keys fails fast at startup.
	if _, err := TurnVerifierFromEnv(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error when TURN_CAPABILITY_ENFORCE=true without public keys")
	}
	// Invalid TURN_CAPABILITY_ENFORCE fails fast at startup.
	if _, err := TurnVerifierFromEnv(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "maybe"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for invalid TURN_CAPABILITY_ENFORCE")
	}

	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	rolloutVerifier, err := TurnVerifierFromEnv(func(k string) string {
		switch k {
		case "TURN_CAPABILITY_PUBLIC_KEY":
			return pubPEM
		case "TURN_CAPABILITY_ENFORCE":
			return "false"
		}
		return ""
	}, turncap.WithVerifierClock(clock))
	if err != nil || rolloutVerifier == nil || rolloutVerifier.Enforce() {
		t.Fatalf("expected non-enforcing TurnVerifier from env, got %+v err=%v", rolloutVerifier, err)
	}
	strictVerifier, err := TurnVerifierFromEnv(func(k string) string {
		switch k {
		case "TURN_CAPABILITY_PUBLIC_KEY":
			return pubPEM
		case "TURN_CAPABILITY_ENFORCE":
			return "true"
		}
		return ""
	}, turncap.WithVerifierClock(clock))
	if err != nil || strictVerifier == nil || !strictVerifier.Enforce() {
		t.Fatalf("expected enforcing TurnVerifier from env, got %+v err=%v", strictVerifier, err)
	}

	slug := "alice"
	active := true
	ownerMM := strings.Repeat("a", 26)
	coachDM := strings.Repeat("d", 26)
	u := &platformstate.PlatformUserRecord{
		UID:              "u-owner",
		Slug:             &slug,
		WorkspaceID:      &slug,
		MattermostUserID: &ownerMM,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"},
		OpenClaw:         platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"},
	}
	store := &mockBrokerAllStore{
		users:    map[string]*platformstate.PlatformUserRecord{"u-owner": u},
		slugs:    map[string]*platformstate.PlatformUserRecord{"alice": u},
		roots:    map[string]*platformstate.GatewayRoot{"gw-1": {GatewayID: "gw-1", GatewayClass: "isolated", OwnerUID: strPtr("u-owner")}},
		secrets:  map[string]*platformstate.UserSecret{"u-owner:coachMattermost": {SecretID: "coachMattermost", Kind: "coach-mattermost", PersonalToken: "coach-pat"}},
		ws:       map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "u-owner", OwnerActive: &active}},
		channels: map[string]*platformstate.WorkspaceChannel{"alice:coach-dm": {MattermostChannelID: &coachDM}},
	}
	gwCtx := middleware.WithBoundTenant(t.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u-owner"})

	// 1. Unconfigured verifier (nil) and rollout verifier (enforce=false) allow legacy tokenless VerifyAgentOwner,
	//    but strictly reject any invalid/tainted token when presented.
	for name, tv := range map[string]*TurnVerifier{"unconfigured": nil, "rollout": rolloutVerifier} {
		deps := OpenClawRuntimeDeps{Store: store, TurnVerifier: tv}
		byokH := NewByokBrokerHandler(ByokBrokerDeps{
			TurnVerifier: deps.VerifyAgentOwner,
			Store:        store,
			Secrets:      &mockSecretStore{values: map[string]string{}},
			TokenStore:   &mockTokenStore{},
			Now:          clock,
		})
		recLegacy := httptest.NewRecorder()
		byokH.ServeHTTP(recLegacy, httptest.NewRequest(http.MethodPost, "/agent-usage-status", strings.NewReader(`{"agentId":"octogee-alice-coach"}`)).WithContext(gwCtx))
		if recLegacy.Code != http.StatusOK {
			t.Fatalf("%s: expected 200 on tokenless legacy fallback, got %d: %s", name, recLegacy.Code, recLegacy.Body.String())
		}

		reqBadTok := httptest.NewRequest(http.MethodPost, "/agent-usage-status", strings.NewReader(`{"agentId":"octogee-alice-coach"}`)).WithContext(gwCtx)
		reqBadTok.Header.Set(turncap.HeaderName, "v1.invalid.token")
		recBadTok := httptest.NewRecorder()
		byokH.ServeHTTP(recBadTok, reqBadTok)
		if recBadTok.Code != http.StatusForbidden {
			t.Fatalf("%s: invalid turn token must still return 403, got %d", name, recBadTok.Code)
		}
	}

	// 2. Rollout verifier strictly verifies valid tokens AND rejects tainted tokens when presented.
	taintedTok, _, err := signer.Mint(turncap.Claims{
		GatewayID: "gw-1", WorkspaceID: "alice", AgentID: "octogee-alice-coach",
		ActorUID: "u-owner", IsOwner: true, ChannelID: coachDM, TurnID: "turn-tainted",
		TaintClass: turncap.TaintUntrustedExternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	rolloutDeps := OpenClawRuntimeDeps{Store: store, TurnVerifier: rolloutVerifier}
	reqTainted := httptest.NewRequest(http.MethodPost, "/agent-usage-status", nil)
	reqTainted.Header.Set(turncap.HeaderName, taintedTok)
	if rolloutDeps.VerifyAgentOwner(t.Context(), reqTainted, "gw-1", "octogee-alice-coach", "u-owner", u) {
		t.Fatal("rollout verifier must reject tainted token when presented")
	}

	// 3. Legacy HMAC proof on owner-automations/authorize succeeds during rollout, fails under strict enforcement,
	//    and unsigned body with requestContext (no proof, no token) is always rejected.
	legacySignedRaw, _ := json.Marshal(map[string]any{
		"agentId": "octogee-alice-coach",
		"action":  "list",
		"requestContext": map[string]any{
			"channel":           "mattermost",
			"accountId":         "alice-coach",
			"requesterSenderId": ownerMM,
			"nativeChannelId":   coachDM,
			"to":                "channel:" + coachDM,
		},
	})
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	sig := ComputeProofSignature("octogee-owner-automation-v1", "coach-pat", ts, OwnerAutomationsProofPath, string(legacySignedRaw))
	legacyReqBody, _ := json.Marshal(map[string]any{
		"gatewayId": "gw-1",
		"proof": map[string]any{
			"timestamp": ts,
			"signature": sig,
			"body":      string(legacySignedRaw),
		},
	})

	oaRollout := NewOwnerAutomationAuthorizationBrokerHandler(AuthBrokersDeps{
		Store:           store,
		TurnVerifier:    rolloutVerifier,
		VerifyOwnerTurn: rolloutDeps.VerifyOwnerAutomation,
		Now:             clock,
	})
	recOALegacy := httptest.NewRecorder()
	oaRollout.ServeHTTP(recOALegacy, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(string(legacyReqBody))).WithContext(gwCtx))
	if recOALegacy.Code != http.StatusOK {
		t.Fatalf("owner-automations legacy HMAC proof during rollout expected 200, got %d: %s", recOALegacy.Code, recOALegacy.Body.String())
	}

	// Unsigned request without proof and without turn token MUST still be rejected even during rollout.
	unsignedBody, _ := json.Marshal(map[string]any{
		"gatewayId": "gw-1",
		"agentId":   "octogee-alice-coach",
		"action":    "list",
		"requestContext": map[string]any{
			"channel":           "mattermost",
			"accountId":         "alice-coach",
			"requesterSenderId": ownerMM,
			"nativeChannelId":   coachDM,
			"to":                "channel:" + coachDM,
		},
	})
	recOAUnsigned := httptest.NewRecorder()
	oaRollout.ServeHTTP(recOAUnsigned, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(string(unsignedBody))).WithContext(gwCtx))
	if recOAUnsigned.Code != http.StatusForbidden {
		t.Fatalf("owner-automations unsigned request without proof/token expected 403, got %d: %s", recOAUnsigned.Code, recOAUnsigned.Body.String())
	}

	// Under strict enforcement, legacy HMAC proof is rejected with 403.
	strictDeps := OpenClawRuntimeDeps{Store: store, TurnVerifier: strictVerifier}
	oaStrict := NewOwnerAutomationAuthorizationBrokerHandler(AuthBrokersDeps{
		Store:           store,
		TurnVerifier:    strictVerifier,
		VerifyOwnerTurn: strictDeps.VerifyOwnerAutomation,
		Now:             clock,
	})
	recOAStrict := httptest.NewRecorder()
	oaStrict.ServeHTTP(recOAStrict, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(string(legacyReqBody))).WithContext(gwCtx))
	if recOAStrict.Code != http.StatusForbidden {
		t.Fatalf("owner-automations legacy HMAC proof under strict enforcement expected 403, got %d", recOAStrict.Code)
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

	// Outage recovers with rotated key pubA2: old key stays rejected, new key succeeds.
	currentPEM.Store(pubA2)
	failLookup.Store(false)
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

	// A canceled request waiting on gw-a's per-gateway lock must return context.Canceled cleanly.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledReq := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(cancelCtx)
	canceledReq.Header.Set(turncap.HeaderName, tokA2)
	if _, err := v.VerifyRequest(canceledReq, nil, "gw-a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for canceled waiting request, got: %v", err)
	}

	// Caller 2 arrives concurrently with a token signed by the rotated replacement key pubA2.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := v.VerifyRequest(nil, map[string]any{"turnToken": tokA2}, "gw-a")
		errCh2 <- err
	}()

	// Release slow pre-rotation lookup; serialization guarantees it completes before Caller 2's
	// rotation refresh, so pubA can never overwrite pubA2.
	close(releaseSlowLookup)
	wg.Wait()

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
