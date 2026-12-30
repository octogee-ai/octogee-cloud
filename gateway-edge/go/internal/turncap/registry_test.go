package turncap

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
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

func TestRegistryActiveTurnSurvivesPastTokenMaxTTLAndExpiresWhenIdleOrRemoved(t *testing.T) {
	pubPEM, privPEM := testKeyPairPEM(t)
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	signer, err := coreturncap.NewSignerFromPEM(privPEM, coreturncap.WithSignerClock(clock), coreturncap.WithTTL(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM, coreturncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry(RegistryConfig{
		GatewayID: "gw-long-1",
		Signer:    signer,
		Now:       clock,
	})
	ch := strings.Repeat("d", 26)
	rec := TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   ch,
		TurnID:      "turn-long-1",
		TaintClass:  coreturncap.TaintTrustedOwner,
	}
	if err := reg.RecordTurn(rec); err != nil {
		t.Fatalf("RecordTurn at T0: %v", err)
	}

	// T0+8m: verified activity renews idle expiration.
	now = now.Add(8 * time.Minute)
	if !reg.TouchTurn(rec.AgentID, rec.TurnID) {
		t.Fatal("expected TouchTurn at T0+8m to renew active turn")
	}

	// T0+16m (past 15m coreturncap.MaxTTL from T0): minting MUST still succeed with a fresh short-lived token.
	now = now.Add(8 * time.Minute)
	tok16, claims16, err := reg.MintForTurn(rec.AgentID, ch, rec.TurnID)
	if err != nil {
		t.Fatalf("MintForTurn at T0+16m failed: %v", err)
	}
	if claims16.ExpiresAt-claims16.IssuedAt > int64(coreturncap.MaxTTL/time.Second) {
		t.Fatalf("minted token lifetime exceeded MaxTTL: %d", claims16.ExpiresAt-claims16.IssuedAt)
	}
	if _, err := verifier.Verify(tok16, "gw-long-1"); err != nil {
		t.Fatalf("Verify token minted at T0+16m failed: %v", err)
	}

	// T0+25m: re-recording the active turn also renews idle expiration; T0+33m minting succeeds.
	now = now.Add(9 * time.Minute)
	if err := reg.RecordTurn(rec); err != nil {
		t.Fatalf("re-RecordTurn at T0+25m failed: %v", err)
	}
	now = now.Add(8 * time.Minute)
	if _, _, err := reg.MintForTurn(rec.AgentID, ch, rec.TurnID); err != nil {
		t.Fatalf("MintForTurn at T0+33m failed: %v", err)
	}

	// Terminal event removes the turn immediately and records a finalized tombstone.
	if !reg.RemoveTurn(rec.AgentID, rec.TurnID) {
		t.Fatal("expected RemoveTurn to remove active turn")
	}
	if _, _, err := reg.MintForTurn(rec.AgentID, ch, rec.TurnID); !errors.Is(err, ErrTurnFinalized) {
		t.Fatalf("expected ErrTurnFinalized after RemoveTurn, got %v", err)
	}

	// An idle turn with no activity expires after the idle TTL.
	idleRec := rec
	idleRec.TurnID = "turn-idle-1"
	if err := reg.RecordTurn(idleRec); err != nil {
		t.Fatalf("RecordTurn idle: %v", err)
	}
	now = now.Add(16 * time.Minute)
	if _, _, err := reg.MintForTurn(idleRec.AgentID, ch, idleRec.TurnID); !errors.Is(err, ErrTurnNotFound) {
		t.Fatalf("expected ErrTurnNotFound for idle expired turn, got %v", err)
	}
}

func TestLoopbackHandlerReturns503WhenSignerUnconfigured(t *testing.T) {
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-no-signer"})
	handler := NewLoopbackHandler(HandlerDeps{
		Registry:     reg,
		GatewayToken: "gw-secret-token",
	})
	body := `{"agentId":"octogee-alice-coach","channelId":"` + strings.Repeat("d", 26) + `","turnId":"turn-1"}`
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("Authorization", "Bearer gw-secret-token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when signer is not configured, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRegistryConcurrentCollaboratorAndOwnerRunsRefuseOwnerMintUntilDisambiguated(t *testing.T) {
	pubPEM, privPEM := testKeyPairPEM(t)
	signer, err := coreturncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-overlap", Signer: signer})
	ch := strings.Repeat("c", 26)

	// Collaborator run is active in thread turn-shared.
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-collab",
		IsOwner:     false,
		ChannelID:   ch,
		TurnID:      "turn-shared",
		RunID:       "run-collab",
		TaintClass:  coreturncap.TaintCollaborator,
	}); err != nil {
		t.Fatalf("RecordTurn collab: %v", err)
	}

	// Owner run starts concurrently in the same thread while collaborator run is still active.
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   ch,
		TurnID:      "turn-shared",
		RunID:       "run-owner",
		TaintClass:  coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn owner: %v", err)
	}

	// While both runs overlap, unkeyed MintForTurn MUST fail closed with ErrTurnConflict so the
	// collaborator run can never mint an owner capability token.
	if _, _, err := reg.MintForTurn("octogee-alice-coach", ch, "turn-shared"); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("expected ErrTurnConflict during overlapping collaborator+owner runs, got %v", err)
	}

	// Run-scoped minting isolates each run cleanly while they overlap.
	collabTok, _, err := reg.MintForTurnRun("octogee-alice-coach", ch, "turn-shared", "run-collab")
	if err != nil {
		t.Fatalf("MintForTurnRun(run-collab) failed: %v", err)
	}
	collabClaims, err := verifier.Verify(collabTok, "gw-overlap")
	if err != nil || collabClaims.IsOwner || collabClaims.ActorUID != "u-collab" {
		t.Fatalf("unexpected collaborator claims: %+v err=%v", collabClaims, err)
	}

	// Once the collaborator run finalizes during overlap, its run-scoped mint MUST be refused
	// (ErrTurnFinalized) and MUST NOT inherit the remaining active owner run; unkeyed mint also
	// stays blocked until the conflicted slot clears.
	if !reg.RemoveTurnForRun("octogee-alice-coach", "turn-shared", "run-collab") {
		t.Fatal("expected RemoveTurnForRun(run-collab) to succeed")
	}
	if _, _, err := reg.MintForTurnRun("octogee-alice-coach", ch, "turn-shared", "run-collab"); !errors.Is(err, ErrTurnFinalized) {
		t.Fatalf("expected ErrTurnFinalized for finalized collaborator run during overlap, got %v", err)
	}
	handler := NewLoopbackHandler(HandlerDeps{Registry: reg, GatewayToken: "gw-secret"})
	reqFin := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(`{"agentId":"octogee-alice-coach","channelId":"`+ch+`","turnId":"turn-shared","runId":"run-collab"}`))
	reqFin.RemoteAddr = "127.0.0.1:4444"
	reqFin.Header.Set("Authorization", "Bearer gw-secret")
	recFin := httptest.NewRecorder()
	handler.ServeHTTP(recFin, reqFin)
	if recFin.Code != http.StatusForbidden || !strings.Contains(recFin.Body.String(), `"forbidden"`) {
		t.Fatalf("expected 403 forbidden for finalized run on loopback /token, got %d: %s", recFin.Code, recFin.Body.String())
	}
	if _, _, err := reg.MintForTurn("octogee-alice-coach", ch, "turn-shared"); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("expected unkeyed MintForTurn to stay ErrTurnConflict on conflicted slot, got %v", err)
	}
	tok, _, err := reg.MintForTurnRun("octogee-alice-coach", ch, "turn-shared", "run-owner")
	if err != nil {
		t.Fatalf("MintForTurnRun(run-owner) failed: %v", err)
	}
	claims, err := verifier.Verify(tok, "gw-overlap")
	if err != nil || !claims.IsOwner || claims.ActorUID != "u-owner" {
		t.Fatalf("unexpected owner claims after disambiguation: claims=%+v err=%v", claims, err)
	}
}

func TestRegistryPreservesIdentityConflictAcrossCapacityEviction(t *testing.T) {
	_, privPEM := testKeyPairPEM(t)
	signer, err := coreturncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-cap1", Signer: signer, MaxEntries: 1})
	ch := strings.Repeat("c", 26)

	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-collab",
		IsOwner:     false,
		ChannelID:   ch,
		TurnID:      "turn-evict",
		RunID:       "run-collab",
		TaintClass:  coreturncap.TaintCollaborator,
	}); err != nil {
		t.Fatalf("RecordTurn collab: %v", err)
	}
	// Recording an owner run in the same thread evicts the collaborator run (MaxEntries=1),
	// yet MUST preserve hadIdentityConflict so unkeyed MintForTurn still fails closed.
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   ch,
		TurnID:      "turn-evict",
		RunID:       "run-owner",
		TaintClass:  coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn owner: %v", err)
	}
	if _, _, err := reg.MintForTurn("octogee-alice-coach", ch, "turn-evict"); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("expected ErrTurnConflict after capacity eviction during conflict, got %v", err)
	}
}

func TestRegistryPreservesEscalatedTaintAcrossNewRunsAndFinalization(t *testing.T) {
	pubPEM, privPEM := testKeyPairPEM(t)
	signer, err := coreturncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-taint", Signer: signer})
	ch := strings.Repeat("c", 26)

	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: strings.Repeat("a", 26),
		IsOwner:               true,
		ChannelID:             ch,
		TurnID:                "turn-taint",
		RunID:                 "run-1",
		TaintClass:            coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn run-1: %v", err)
	}
	if _, err := reg.EscalateTaint("octogee-alice-coach", "turn-taint", coreturncap.TaintUntrustedExternal); err != nil {
		t.Fatalf("EscalateTaint: %v", err)
	}
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: strings.Repeat("a", 26),
		IsOwner:               true,
		ChannelID:             ch,
		TurnID:                "turn-taint",
		RunID:                 "run-2",
		TaintClass:            coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn run-2: %v", err)
	}

	// Keyed mint for run-2 MUST inherit the escalated taint class.
	tok2, _, err := reg.MintForTurnRun("octogee-alice-coach", ch, "turn-taint", "run-2")
	if err != nil {
		t.Fatalf("MintForTurnRun(run-2): %v", err)
	}
	claims2, err := verifier.Verify(tok2, "gw-taint")
	if err != nil || claims2.TaintClass != coreturncap.TaintUntrustedExternal {
		t.Fatalf("expected run-2 to inherit untrusted_external, got %+v err=%v", claims2, err)
	}

	// Unkeyed mint after run-1 finalizes MUST still preserve the escalated taint class.
	if !reg.RemoveTurnForRun("octogee-alice-coach", "turn-taint", "run-1") {
		t.Fatal("expected RemoveTurnForRun(run-1) to succeed")
	}
	tokUnkeyed, _, err := reg.MintForTurn("octogee-alice-coach", ch, "turn-taint")
	if err != nil {
		t.Fatalf("MintForTurn after run-1 finalized: %v", err)
	}
	claimsUnkeyed, err := verifier.Verify(tokUnkeyed, "gw-taint")
	if err != nil || claimsUnkeyed.TaintClass != coreturncap.TaintUntrustedExternal {
		t.Fatalf("expected unkeyed mint to preserve untrusted_external, got %+v err=%v", claimsUnkeyed, err)
	}
}

func TestRegistryRefusesRebindingSubagentToDifferentRoot(t *testing.T) {
	pubPEM, privPEM := testKeyPairPEM(t)
	signer, err := coreturncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-rebind", Signer: signer})
	ch := strings.Repeat("c", 26)
	ownerMM := strings.Repeat("a", 26)
	collabMM := strings.Repeat("b", 26)

	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-collab",
		ActorMattermostUserID: collabMM,
		IsOwner:               false,
		ChannelID:             ch,
		TurnID:                "turn-rebind",
		RunID:                 "run-collab",
		TaintClass:            coreturncap.TaintCollaborator,
	}); err != nil {
		t.Fatalf("RecordTurn collab: %v", err)
	}
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             ch,
		TurnID:                "turn-rebind",
		RunID:                 "run-owner",
		TaintClass:            coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn owner: %v", err)
	}
	if !reg.RegisterSubagentRun("octogee-alice-coach", "turn-rebind", "child-1", "run-collab", collabMM) {
		t.Fatal("expected initial RegisterSubagentRun for collab child to succeed")
	}
	// Attempting to rebind child-1 onto run-owner MUST be refused.
	if reg.RegisterSubagentRun("octogee-alice-coach", "turn-rebind", "child-1", "run-owner", ownerMM) {
		t.Fatal("expected rebinding existing child-1 to run-owner to be refused")
	}
	tok, _, err := reg.MintForTurnRun("octogee-alice-coach", ch, "turn-rebind", "child-1")
	if err != nil {
		t.Fatalf("MintForTurnRun(child-1): %v", err)
	}
	claims, err := verifier.Verify(tok, "gw-rebind")
	if err != nil || claims.IsOwner || claims.ActorUID != "u-collab" {
		t.Fatalf("expected child-1 to remain bound to u-collab, got %+v err=%v", claims, err)
	}
}

func TestMintForTurnRunRejectsRunIDAsTurnID(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifier(map[string]ed25519.PublicKey{"": pub})
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-strict", Signer: signer})
	const agent = "octogee-alice-coach"
	const ch = "ch123456789012345678901234"
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID: "alice",
		AgentID:     agent,
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   ch,
		TurnID:      "turn-real",
		RunID:       "run-only",
		TaintClass:  coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}

	// Passing runId in place of turnId MUST fail with ErrTurnNotFound.
	if _, _, err := reg.MintForTurnRun(agent, ch, "run-only", ""); err != ErrTurnNotFound {
		t.Fatalf("MintForTurnRun with runId as turnId got %v, want ErrTurnNotFound", err)
	}
	if _, _, err := reg.MintForTurnRun(agent, ch, "", "run-only"); err != ErrTurnNotFound {
		t.Fatalf("MintForTurnRun with empty turnId got %v, want ErrTurnNotFound", err)
	}

	// Exact turnId + runId succeeds and verifies.
	tok, _, err := reg.MintForTurnRun(agent, ch, "turn-real", "run-only")
	if err != nil {
		t.Fatalf("MintForTurnRun exact failed: %v", err)
	}
	if claims, err := verifier.Verify(tok, "gw-strict"); err != nil || claims.TurnID != "turn-real" {
		t.Fatalf("Verify got (%+v, %v)", claims, err)
	}
}

func TestNativeFinishPreservesConventionalParentAndChild(t *testing.T) {
	_, priv := testKeyPairPEM(t)
	signer, err := coreturncap.NewSignerFromPEM(priv)
	if err != nil {
		t.Fatal(err)
	}
	const agent = "octogee-alice-coach"
	activity := TurnRecord{WorkspaceID: "alice", AgentID: agent, ActorUID: "owner", ActorMattermostUserID: strings.Repeat("u", 26), IsOwner: true, ChannelID: strings.Repeat("c", 26), TurnID: strings.Repeat("p", 26), RunID: "parent", TaintClass: coreturncap.TaintTrustedOwner}
	native := activity
	native.NativeInputPostID = activity.TurnID
	native.NativeSessionKey = "agent:" + agent + ":mattermost:group:" + activity.ChannelID
	for _, tc := range []struct {
		name   string
		starts []TurnRecord
	}{
		{"native first", []TurnRecord{native, activity}},
		{"conventional first", []TurnRecord{activity, native}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(RegistryConfig{GatewayID: "gw", Signer: signer})
			for _, s := range tc.starts {
				if err := r.RecordTurn(s); err != nil {
					t.Fatal(err)
				}
			}
			if !r.RegisterSubagentRun(agent, activity.TurnID, "child", activity.RunID, activity.ActorMattermostUserID) {
				t.Fatal("child not bound")
			}
			if done, err := r.FinishNativeRun(native, false); err != nil || !done {
				t.Fatalf("finish %t: %v", done, err)
			}
			if r.IsFinalizedRun(agent, activity.TurnID, activity.RunID) {
				t.Fatal("native finish finalized conventional run")
			}
			if err := r.RecordTurn(native); !errors.Is(err, ErrTurnFinalized) {
				t.Fatalf("delayed native start: %v", err)
			}
			for _, run := range []string{activity.RunID, "child"} {
				if _, _, err := r.MintForTurnRun(agent, activity.ChannelID, activity.TurnID, run); err != nil {
					t.Fatalf("lost %s: %v", run, err)
				}
			}
		})
	}
}

func TestLoopbackHandlerTaintEscalationByRunIDAndSubagentRunTaintsMintedToken(t *testing.T) {
	// 1. Unconfigured signer returns 503 turn_capability_unavailable on /taint (matching /token).
	unconfigured := NewLoopbackHandler(HandlerDeps{
		Registry:     NewRegistry(RegistryConfig{GatewayID: "gw-no-signer"}),
		GatewayToken: "gw-tok",
	})
	req503 := httptest.NewRequest(http.MethodPost, "/taint", strings.NewReader(`{"agentId":"octogee-alice-coach","turnId":"turn-1","taintClass":"untrusted_external"}`))
	req503.RemoteAddr = "127.0.0.1:4444"
	req503.Header.Set("Authorization", "Bearer gw-tok")
	rec503 := httptest.NewRecorder()
	unconfigured.ServeHTTP(rec503, req503)
	if rec503.Code != http.StatusServiceUnavailable || !strings.Contains(rec503.Body.String(), "turn_capability_unavailable") {
		t.Fatalf("expected 503 turn_capability_unavailable on /taint without signer, got %d: %s", rec503.Code, rec503.Body.String())
	}

	// 2. Active owner turn + registered subagent run: /taint with runId (or subagent runId) escalates root turn taint.
	pubPEM, privPEM := testKeyPairPEM(t)
	signer, err := coreturncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig{GatewayID: "gw-saif", Signer: signer})
	ownerMM := strings.Repeat("a", 26)
	coachDM := strings.Repeat("d", 26)
	if err := reg.RecordTurn(TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDM,
		TurnID:                "turn-saif-1",
		RunID:                 "run-root-1",
		TaintClass:            coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if !reg.RegisterSubagentRun("octogee-alice-coach", "turn-saif-1", "run-sub-1", "run-root-1", ownerMM) {
		t.Fatal("expected RegisterSubagentRun to succeed")
	}

	handler := NewLoopbackHandler(HandlerDeps{
		Registry:     reg,
		GatewayToken: "gw-tok",
	})
	post := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.RemoteAddr = "127.0.0.1:4444"
		req.Header.Set("Authorization", "Bearer gw-tok")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Unknown turn/run returns 403 turn_not_found.
	if recUnknown := post("/taint", map[string]any{
		"agentId":    "octogee-alice-coach",
		"runId":      "run-nonexistent",
		"taintClass": string(coreturncap.TaintUntrustedExternal),
	}); recUnknown.Code != http.StatusForbidden || !strings.Contains(recUnknown.Body.String(), "turn_not_found") {
		t.Fatalf("expected 403 turn_not_found for unknown runId, got %d: %s", recUnknown.Code, recUnknown.Body.String())
	}

	// Tainting via subagent runId alone (without turnId) escalates the active owner turn slot to untrusted_external.
	recTaint := post("/taint", map[string]any{
		"agentId":    "octogee-alice-coach",
		"runId":      "run-sub-1",
		"taintClass": string(coreturncap.TaintUntrustedExternal),
	})
	if recTaint.Code != http.StatusOK {
		t.Fatalf("expected 200 on subagent runId taint escalation, got %d: %s", recTaint.Code, recTaint.Body.String())
	}

	// Subsequent /token mint for the root owner turn carries TaintUntrustedExternal,
	// causing downstream tainted-turn guards (e.g. owner_automations save/remove) to reject with turn_tainted.
	recTok := post("/token", map[string]any{
		"agentId":   "octogee-alice-coach",
		"channelId": coachDM,
		"turnId":    "turn-saif-1",
		"runId":     "run-root-1",
	})
	if recTok.Code != http.StatusOK {
		t.Fatalf("expected 200 from /token, got %d: %s", recTok.Code, recTok.Body.String())
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(recTok.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	claims, err := verifier.Verify(out.Token, "gw-saif")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.TaintClass != coreturncap.TaintUntrustedExternal {
		t.Fatalf("expected tainted untrusted_external claims after web/chat read escalation, got %+v", claims)
	}

	// 3. Native-only Mattermost turn: /taint by runId escalates the native token without enabling conventional lookup.
	nativeSession := "agent:octogee-alice-coach:mattermost:group:" + coachDM
	nativeRec := TurnRecord{
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDM,
		TurnID:                strings.Repeat("p", 26),
		RunID:                 "run-native-1",
		NativeSessionKey:      nativeSession,
		NativeInputPostID:     strings.Repeat("p", 26),
		TaintClass:            coreturncap.TaintTrustedOwner,
	}
	if err := reg.RecordTurn(nativeRec); err != nil {
		t.Fatalf("RecordTurn native: %v", err)
	}
	if recNativeTaint := post("/taint", map[string]any{
		"agentId":    "octogee-alice-coach",
		"runId":      "run-native-1",
		"taintClass": string(coreturncap.TaintUntrustedExternal),
	}); recNativeTaint.Code != http.StatusOK {
		t.Fatalf("expected 200 on native runId taint escalation, got %d: %s", recNativeTaint.Code, recNativeTaint.Body.String())
	}
	if _, _, err := reg.MintForTurnRun("octogee-alice-coach", coachDM, nativeRec.TurnID, "run-native-1"); !errors.Is(err, ErrTurnNotFound) {
		t.Fatalf("expected native-only turn to remain ineligible for conventional MintForTurnRun, got %v", err)
	}
	recNativeTok := post("/token", map[string]any{
		"agentId":    "octogee-alice-coach",
		"channelId":  coachDM,
		"runId":      "run-native-1",
		"sessionKey": nativeSession,
		"senderId":   ownerMM,
	})
	if recNativeTok.Code != http.StatusOK {
		t.Fatalf("expected 200 from native /token, got %d: %s", recNativeTok.Code, recNativeTok.Body.String())
	}
	if err := json.Unmarshal(recNativeTok.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	nativeClaims, err := verifier.Verify(out.Token, "gw-saif")
	if err != nil || nativeClaims.TaintClass != coreturncap.TaintUntrustedExternal {
		t.Fatalf("expected tainted native claims, got (%+v, %v)", nativeClaims, err)
	}
}
