package turncap

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

func testKeyPairPEM(t *testing.T) (string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
}

func TestRegistryMintAndMonotonicTaintEscalation(t *testing.T) {
	pubPEM, privPEM := testKeyPairPEM(t)
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	signer, err := coreturncap.NewSignerFromPEM(privPEM, coreturncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM, coreturncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry(RegistryConfig{
		GatewayID: "gw-iso-1",
		Signer:    signer,
		Now:       clock,
	})

	ownerMM := strings.Repeat("a", 26)
	coachDM := strings.Repeat("d", 26)
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDM,
		TurnID:                "turn-123",
		TaintClass:            coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}

	handler := NewLoopbackHandler(HandlerDeps{
		Registry:     reg,
		GatewayToken: "gw-secret-token",
	})

	post := func(path, remoteAddr, authHeader string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.RemoteAddr = remoteAddr
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Non-loopback rejected
	if rec := post("/token", "10.0.0.5:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": coachDM, "turnId": "turn-123",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback, got %d", rec.Code)
	}

	// Wrong gateway token rejected
	if rec := post("/token", "127.0.0.1:4444", "Bearer wrong", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": coachDM, "turnId": "turn-123",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad bearer token, got %d", rec.Code)
	}

	// Unattested / forged turn rejected (OpenClaw cannot self-mint)
	if rec := post("/token", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": coachDM, "turnId": "forged-turn",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unattested turn, got %d: %s", rec.Code, rec.Body.String())
	}

	// Mismatched channelId rejected
	if rec := post("/token", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": strings.Repeat("x", 26), "turnId": "turn-123",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched channelId, got %d", rec.Code)
	}

	// Attested turn mints valid Ed25519 token
	rec := post("/token", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": coachDM, "turnId": "turn-123",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for attested turn, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expiresAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Token == "" {
		t.Fatalf("invalid token response: %s", rec.Body.String())
	}
	claims, err := verifier.Verify(out.Token, "gw-iso-1")
	if err != nil {
		t.Fatalf("Verify minted token: %v", err)
	}
	if claims.WorkspaceID != "alice" || claims.ActorUID != "u-owner" || !claims.IsOwner || claims.TaintClass != coreturncap.TaintTrustedOwner {
		t.Fatalf("unexpected minted claims: %+v", claims)
	}

	// Escalate taint to untrusted_external
	recTaint := post("/taint", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "turnId": "turn-123", "taintClass": string(coreturncap.TaintUntrustedExternal),
	})
	if recTaint.Code != http.StatusOK {
		t.Fatalf("expected 200 on taint escalation, got %d: %s", recTaint.Code, recTaint.Body.String())
	}

	// Attempt to downgrade back to trusted_owner MUST NOT downgrade
	recDowngrade := post("/taint", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "turnId": "turn-123", "taintClass": string(coreturncap.TaintTrustedOwner),
	})
	if recDowngrade.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent taint call, got %d", recDowngrade.Code)
	}

	// Newly minted token for same turn now carries untrusted_external
	recAfter := post("/token", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": coachDM, "turnId": "turn-123",
	})
	if recAfter.Code != http.StatusOK {
		t.Fatalf("expected 200 after taint, got %d", recAfter.Code)
	}
	var outAfter struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(recAfter.Body.Bytes(), &outAfter)
	claimsAfter, err := verifier.Verify(outAfter.Token, "gw-iso-1")
	if err != nil {
		t.Fatalf("Verify tainted token: %v", err)
	}
	if claimsAfter.TaintClass != coreturncap.TaintUntrustedExternal {
		t.Fatalf("expected untrusted_external after escalation, got %q", claimsAfter.TaintClass)
	}

	// Expired turn record cannot be re-minted
	now = now.Add(20 * time.Minute)
	if recExp := post("/token", "127.0.0.1:4444", "Bearer gw-secret-token", map[string]any{
		"agentId": "octogee-alice-coach", "channelId": coachDM, "turnId": "turn-123",
	}); recExp.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for expired turn record, got %d", recExp.Code)
	}

	// Caller-supplied isOwner / actorUid / taintClass in /token body MUST be ignored.
	collabCh := strings.Repeat("g", 26)
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-collab",
		IsOwner:     false,
		ChannelID:   collabCh,
		TurnID:      "turn-collab-1",
		TaintClass:  coreturncap.TaintCollaborator,
	}); err != nil {
		t.Fatalf("RecordTurn collaborator: %v", err)
	}
	recCollab := post("/token", "[::1]:4444", "Bearer gw-secret-token", map[string]any{
		"agentId":     "octogee-alice-coach",
		"channelId":   collabCh,
		"turnId":      "turn-collab-1",
		"isOwner":     true,
		"actorUid":    "u-owner",
		"taintClass":  string(coreturncap.TaintTrustedOwner),
		"workspaceId": "victim",
	})
	if recCollab.Code != http.StatusOK {
		t.Fatalf("expected 200 on IPv6 loopback collaborator mint, got %d: %s", recCollab.Code, recCollab.Body.String())
	}
	var outCollab struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(recCollab.Body.Bytes(), &outCollab)
	collabClaims, err := verifier.Verify(outCollab.Token, "gw-iso-1")
	if err != nil {
		t.Fatalf("Verify collaborator token: %v", err)
	}
	if collabClaims.IsOwner || collabClaims.ActorUID != "u-collab" || collabClaims.TaintClass != coreturncap.TaintCollaborator || collabClaims.WorkspaceID != "alice" {
		t.Fatalf("caller-supplied claims leaked into minted token: %+v", collabClaims)
	}
}
