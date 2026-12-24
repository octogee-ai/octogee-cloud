package brokers

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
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
