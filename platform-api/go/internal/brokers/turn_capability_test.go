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

	t.Run("only owner inspection works outside a turn", func(t *testing.T) {
		const inspect = `{"agentId":"octogee-alice-coach","requesterUid":"u-owner"}`
		check := func(path, body string, want int) {
			t.Helper()
			code, _, result := postJSONMap(t, byokH, gwCtx, path, body)
			if code != want {
				t.Fatalf("%s: got %d, want %d: %v", path, code, want, result)
			}
		}
		check("/agent-usage-status", `{"agentId":"octogee-alice-coach"}`, http.StatusForbidden)
		check("/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u-other"}`, http.StatusForbidden)
		req := httptest.NewRequest(http.MethodPost, "/broker-inspect", strings.NewReader(inspect)).WithContext(gwCtx)
		req.Header.Set(turncap.HeaderName, "invalid")
		rec := httptest.NewRecorder()
		byokH.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("inspection with invalid turn token: got %d", rec.Code)
		}
		check("/broker-inspect", inspect, http.StatusOK)
		active = false
		defer func() { active = true }()
		check("/broker-inspect", inspect, http.StatusForbidden)
	})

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
