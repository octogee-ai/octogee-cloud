package turncap

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"
)

func generatePEMPair(t *testing.T) (pubPEM, privPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("marshal pub: %v", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal priv: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
}

func validOwnerClaims() Claims {
	return Claims{
		GatewayID:             "gw-iso-1",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: strings.Repeat("a", 26),
		IsOwner:               true,
		ChannelID:             strings.Repeat("d", 26),
		TurnID:                "turn-001",
		TaintClass:            TaintTrustedOwner,
	}
}

func TestMintAndVerifyRoundTrip(t *testing.T) {
	pubPEM, privPEM := generatePEMPair(t)
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	signer, err := NewSignerFromPEM(privPEM, WithSignerClock(func() time.Time { return now }), WithTTL(3*time.Minute))
	if err != nil {
		t.Fatalf("NewSignerFromPEM: %v", err)
	}
	verifier, err := NewVerifierFromPEM(pubPEM, WithVerifierClock(func() time.Time { return now.Add(time.Minute) }))
	if err != nil {
		t.Fatalf("NewVerifierFromPEM: %v", err)
	}

	tok, minted, err := signer.Mint(validOwnerClaims())
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !strings.HasPrefix(tok, TokenPrefix) {
		t.Fatalf("expected prefix %q, got %q", TokenPrefix, tok)
	}
	if minted.Version != TokenVersion || minted.KeyID == "" || minted.JTI == "" {
		t.Fatalf("expected version, kid, and jti populated: %+v", minted)
	}

	verified, err := verifier.Verify(tok, "gw-iso-1")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.WorkspaceID != "alice" || verified.ActorUID != "u-owner" || !verified.IsOwner ||
		verified.ChannelID != strings.Repeat("d", 26) || verified.TurnID != "turn-001" ||
		verified.TaintClass != TaintTrustedOwner || verified.GatewayID != "gw-iso-1" {
		t.Fatalf("verified claims mismatch: %+v", verified)
	}
}

func TestKeyRotationMultiKeyVerifier(t *testing.T) {
	pub1, priv1 := generatePEMPair(t)
	pub2, priv2 := generatePEMPair(t)
	_, privUnknown := generatePEMPair(t)
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	s1, err := NewSignerFromPEM(priv1, WithSignerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewSignerFromPEM(priv2, WithSignerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	sUnknown, err := NewSignerFromPEM(privUnknown, WithSignerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	verifier, err := NewVerifierFromPEM(pub1+"\n"+pub2, WithVerifierClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewVerifierFromPEM multi: %v", err)
	}

	for name, s := range map[string]*Signer{"key1": s1, "key2": s2} {
		tok, _, err := s.Mint(validOwnerClaims())
		if err != nil {
			t.Fatalf("%s Mint: %v", name, err)
		}
		if _, err := verifier.Verify(tok, "gw-iso-1"); err != nil {
			t.Fatalf("%s Verify failed: %v", name, err)
		}
	}

	badTok, _, err := sUnknown.Mint(validOwnerClaims())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(badTok, "gw-iso-1"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("expected ErrKeyNotFound for unknown key, got %v", err)
	}
}

func TestVerifyRejectsTamperingExpiryGatewayMismatchAndOversizedTTL(t *testing.T) {
	pubPEM, privPEM := generatePEMPair(t)
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	signer, err := NewSignerFromPEM(privPEM, WithSignerClock(func() time.Time { return now }), WithTTL(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := signer.Mint(validOwnerClaims())
	if err != nil {
		t.Fatal(err)
	}

	verifier, err := NewVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}

	// Wrong gatewayId
	if _, err := verifier.VerifyAt(tok, "gw-other", now); !errors.Is(err, ErrGatewayMismatch) {
		t.Fatalf("expected ErrGatewayMismatch, got %v", err)
	}

	// Expired token (past exp + skew)
	if _, err := verifier.VerifyAt(tok, "gw-iso-1", now.Add(3*time.Minute)); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expected ErrExpiredToken, got %v", err)
	}

	// Future iat beyond clock skew
	if _, err := verifier.VerifyAt(tok, "gw-iso-1", now.Add(-2*time.Minute)); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expected ErrExpiredToken for future iat, got %v", err)
	}

	// Tampered payload
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 dot-separated parts, got %d", len(parts))
	}
	rawPayload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var mutated map[string]any
	_ = json.Unmarshal(rawPayload, &mutated)
	mutated["workspaceId"] = "mallory"
	tamperedPayload, _ := json.Marshal(mutated)
	tamperedTok := parts[0] + "." + base64.RawURLEncoding.EncodeToString(tamperedPayload) + "." + parts[2]
	if _, err := verifier.VerifyAt(tamperedTok, "gw-iso-1", now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered payload, got %v", err)
	}

	// Tampered signature
	sigBytes, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sigBytes[0] ^= 0xff
	badSigTok := parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(sigBytes)
	if _, err := verifier.VerifyAt(badSigTok, "gw-iso-1", now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for flipped sig byte, got %v", err)
	}

	// Oversized TTL forged with valid private key must still be rejected by verifier
	priv, _ := ParsePrivateKeyPEM(privPEM)
	oversized := validOwnerClaims()
	oversized.Version = TokenVersion
	oversized.KeyID = KeyIDFromPublicKey(priv.Public().(ed25519.PublicKey))
	oversized.IssuedAt = now.Unix()
	oversized.ExpiresAt = now.Add(2 * time.Hour).Unix()
	oversized.JTI = "0123456789abcdef0123456789abcdef"
	rawOver, _ := json.Marshal(oversized)
	pOver := base64.RawURLEncoding.EncodeToString(rawOver)
	sOver := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(SigningDomain+"\n"+pOver)))
	overTok := TokenPrefix + pOver + "." + sOver
	if _, err := verifier.VerifyAt(overTok, "gw-iso-1", now); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("expected ErrInvalidClaims for oversized TTL, got %v", err)
	}

	// Huge TTL (292-584 years, where seconds*time.Second overflows int64 ns to negative) MUST still be rejected.
	for _, deltaSec := range []int64{10_000_000_000, 1 << 34} {
		overflow := validOwnerClaims()
		overflow.Version = TokenVersion
		overflow.KeyID = KeyIDFromPublicKey(priv.Public().(ed25519.PublicKey))
		overflow.IssuedAt = now.Unix()
		overflow.ExpiresAt = now.Unix() + deltaSec
		overflow.JTI = "0123456789abcdef0123456789abcdef"
		rawOverflow, _ := json.Marshal(overflow)
		pOverflow := base64.RawURLEncoding.EncodeToString(rawOverflow)
		sOverflow := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(SigningDomain+"\n"+pOverflow)))
		overflowTok := TokenPrefix + pOverflow + "." + sOverflow
		if _, err := verifier.VerifyAt(overflowTok, "gw-iso-1", now); !errors.Is(err, ErrInvalidClaims) {
			t.Fatalf("delta=%d: expected ErrInvalidClaims for int64-overflow TTL, got %v", deltaSec, err)
		}
	}
}

func TestParsePublicKeysPEMAcceptsKeysSeparatedByWhitespace(t *testing.T) {
	pub1, _ := generatePEMPair(t)
	pub2, _ := generatePEMPair(t)
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	for name, bundle := range map[string]string{
		"nothing between":        pub1 + pub2,
		"blank line":             pub1 + "\n" + pub2,
		"several blank lines":    strings.TrimSpace(pub1) + "\n\n\n" + pub2,
		"spaces and tabs":        pub1 + " \t\n  " + pub2,
		"CRLF with a blank line": crlf(pub1) + "\r\n" + crlf(pub2),
		"whitespace around":      "\n \t" + pub1 + "\n" + pub2 + "\n\n ",
	} {
		keys, err := ParsePublicKeysPEM(bundle)
		if err != nil || len(keys) != 2 {
			t.Errorf("%s: got %d keys and error %v, want 2 keys", name, len(keys), err)
		}
	}
}

func TestParsePublicKeysPEMRejectsCorruptedInput(t *testing.T) {
	pub1, _ := generatePEMPair(t)
	for name, bundle := range map[string]string{
		"trailing garbage":     pub1 + "\ngarbage-not-a-pem-block",
		"truncated second key": pub1 + "\n-----BEGIN PUBLIC KEY-----\ntruncated",
		"leading garbage":      "garbage-not-a-pem-block\n" + pub1,
		"truncated first key":  "-----BEGIN PUBLIC KEY-----\ntruncated\n" + pub1,
		"unreadable first key": "-----BEGIN PUBLIC KEY-----\n!!!!\n-----END PUBLIC KEY-----\n" + pub1,
	} {
		if _, err := ParsePublicKeysPEM(bundle); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("%s: expected ErrInvalidKey, got %v", name, err)
		}
		if _, err := NewVerifierFromPEM(bundle); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("%s: NewVerifierFromPEM expected ErrInvalidKey, got %v", name, err)
		}
	}
}

func TestClaimsValidation(t *testing.T) {
	_, privPEM := generatePEMPair(t)
	signer, err := NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}

	// Impossible combination: owner with collaborator taint
	badOwner := validOwnerClaims()
	badOwner.TaintClass = TaintCollaborator
	if _, _, err := signer.Mint(badOwner); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("expected ErrInvalidClaims for owner+collaborator, got %v", err)
	}

	// Impossible combination: non-owner with trusted_owner taint
	badNonOwner := validOwnerClaims()
	badNonOwner.IsOwner = false
	badNonOwner.TaintClass = TaintTrustedOwner
	if _, _, err := signer.Mint(badNonOwner); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("expected ErrInvalidClaims for non-owner+trusted_owner, got %v", err)
	}

	// Missing required fields
	for name, mutate := range map[string]func(*Claims){
		"workspaceId": func(c *Claims) { c.WorkspaceID = "" },
		"actorUid":    func(c *Claims) { c.ActorUID = "" },
		"channelId":   func(c *Claims) { c.ChannelID = "" },
		"turnId":      func(c *Claims) { c.TurnID = "" },
		"gatewayId":   func(c *Claims) { c.GatewayID = "" },
		"taintClass":  func(c *Claims) { c.TaintClass = "arbitrary" },
	} {
		c := validOwnerClaims()
		mutate(&c)
		if _, _, err := signer.Mint(c); !errors.Is(err, ErrInvalidClaims) {
			t.Fatalf("missing/invalid %s: expected ErrInvalidClaims, got %v", name, err)
		}
	}
}

func TestEscalateTaintKeepsTheLeastTrustedClass(t *testing.T) {
	leastTrustedLast := []TaintClass{TaintTrustedOwner, TaintScheduled, TaintCollaborator, TaintUntrustedExternal}
	for i, current := range leastTrustedLast {
		for j, next := range leastTrustedLast {
			want := leastTrustedLast[max(i, j)]
			if got, err := EscalateTaint(current, next); err != nil || got != want {
				t.Errorf("%s then %s: got %q err=%v, want %q", current, next, got, err, want)
			}
		}
		for _, pair := range [][2]TaintClass{{current, "bogus"}, {"bogus", current}} {
			if _, err := EscalateTaint(pair[0], pair[1]); !errors.Is(err, ErrInvalidClaims) {
				t.Errorf("%q then %q: expected ErrInvalidClaims, got %v", pair[0], pair[1], err)
			}
		}
	}
}
