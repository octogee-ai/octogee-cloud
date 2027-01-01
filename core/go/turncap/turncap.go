package turncap

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// HeaderName is the HTTP header carrying the signed per-turn capability token.
	HeaderName = "X-Octogee-Turn-Token"
	// TokenVersion is the current capability token wire version.
	TokenVersion = 1
	// TokenPrefix precedes the base64url payload and signature segments.
	TokenPrefix = "v1."
	// SigningDomain domain-separates Ed25519 turn capability signatures.
	SigningDomain = "octogee-turn-cap-v1"
	// DefaultTTL is the default validity window for a minted turn token.
	DefaultTTL = 5 * time.Minute
	// MaxTTL is the maximum lifetime accepted by a verifier.
	MaxTTL = 15 * time.Minute
	// MaxClockSkew is the allowed clock drift on iat/exp checks.
	MaxClockSkew = 30 * time.Second
	// MaxTokenLength bounds token parsing against oversized headers/bodies.
	MaxTokenLength = 4096
)

var (
	ErrInvalidToken     = errors.New("invalid turn capability token")
	ErrInvalidSignature = errors.New("invalid turn capability signature")
	ErrExpiredToken     = errors.New("expired turn capability token")
	ErrGatewayMismatch  = errors.New("turn capability gateway mismatch")
	ErrInvalidClaims    = errors.New("invalid turn capability claims")
	ErrKeyNotFound      = errors.New("turn capability signing key not found")
	ErrInvalidKey       = errors.New("invalid Ed25519 key")
)

// TaintClass represents the monotonic trust classification of a turn.
type TaintClass string

const (
	TaintTrustedOwner      TaintClass = "trusted_owner"
	TaintScheduled         TaintClass = "scheduled"
	TaintCollaborator      TaintClass = "collaborator"
	TaintUntrustedExternal TaintClass = "untrusted_external"
)

var taintRank = map[TaintClass]int{
	TaintTrustedOwner:      0,
	TaintScheduled:         1,
	TaintCollaborator:      2,
	TaintUntrustedExternal: 3,
}

// ValidTaintClass reports whether t is a recognized turn taint classification.
func ValidTaintClass(t TaintClass) bool {
	_, ok := taintRank[t]
	return ok
}

// EscalateTaint monotonically combines current and next taint classes.
// A turn may only move to an equal or higher taint rank; downgrades are ignored.
func EscalateTaint(current, next TaintClass) (TaintClass, error) {
	curRank, okCur := taintRank[current]
	nextRank, okNext := taintRank[next]
	if !okCur || !okNext {
		return "", ErrInvalidClaims
	}
	if nextRank > curRank {
		return next, nil
	}
	return current, nil
}

// Claims are the signed, gateway-edge-attested attributes of a single agent turn.
type Claims struct {
	Version               int        `json:"v"`
	KeyID                 string     `json:"kid"`
	GatewayID             string     `json:"gatewayId"`
	WorkspaceID           string     `json:"workspaceId"`
	AgentID               string     `json:"agentId,omitempty"`
	ActorUID              string     `json:"actorUid"`
	ActorMattermostUserID string     `json:"actorMmUserId,omitempty"`
	IsOwner               bool       `json:"isOwner"`
	ChannelID             string     `json:"channelId"`
	TurnID                string     `json:"turnId"`
	TaintClass            TaintClass `json:"taintClass"`
	Tainted               bool       `json:"tainted,omitempty"`
	IssuedAt              int64      `json:"iat"`
	ExpiresAt             int64      `json:"exp"`
	JTI                   string     `json:"jti"`
}

// IsTainted reports whether the turn capability carries any non-owner or external taint.
func (c *Claims) IsTainted() bool {
	return c == nil || c.Tainted || c.TaintClass != TaintTrustedOwner
}

var (
	gatewayIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	workspaceIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	agentIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	safeTokenIDRe = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,128}$`)
)

func validateCoreClaims(c *Claims) error {
	if c == nil {
		return ErrInvalidClaims
	}
	if !gatewayIDRe.MatchString(c.GatewayID) ||
		!workspaceIDRe.MatchString(c.WorkspaceID) ||
		!safeTokenIDRe.MatchString(c.ActorUID) ||
		!safeTokenIDRe.MatchString(c.ChannelID) ||
		!safeTokenIDRe.MatchString(c.TurnID) {
		return ErrInvalidClaims
	}
	if c.AgentID != "" && !agentIDRe.MatchString(c.AgentID) {
		return ErrInvalidClaims
	}
	if c.ActorMattermostUserID != "" && !safeTokenIDRe.MatchString(c.ActorMattermostUserID) {
		return ErrInvalidClaims
	}
	if !ValidTaintClass(c.TaintClass) {
		return ErrInvalidClaims
	}
	if c.IsOwner && c.TaintClass == TaintCollaborator {
		return ErrInvalidClaims
	}
	if !c.IsOwner && c.TaintClass == TaintTrustedOwner {
		return ErrInvalidClaims
	}
	return nil
}

// KeyIDFromPublicKey derives a deterministic 16-hex key identifier from an Ed25519 public key.
func KeyIDFromPublicKey(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// ParsePrivateKeyPEM parses a PKCS8-encoded Ed25519 private key PEM block.
func ParsePrivateKeyPEM(pemStr string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemStr)))
	if block == nil {
		return nil, ErrInvalidKey
	}
	raw, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, ErrInvalidKey
	}
	priv, ok := raw.(ed25519.PrivateKey)
	if !ok || len(priv) != ed25519.PrivateKeySize {
		return nil, ErrInvalidKey
	}
	return priv, nil
}

// ParsePublicKeyPEM parses a single PKIX-encoded Ed25519 public key PEM block.
func ParsePublicKeyPEM(pemStr string) (ed25519.PublicKey, error) {
	keys, err := ParsePublicKeysPEM(pemStr)
	if err != nil {
		return nil, err
	}
	if len(keys) != 1 {
		return nil, ErrInvalidKey
	}
	for _, k := range keys {
		return k, nil
	}
	return nil, ErrInvalidKey
}

// ParsePublicKeysPEM parses one or more concatenated PKIX Ed25519 public key PEM blocks
// (supporting zero-downtime key rotation), keyed by KeyIDFromPublicKey. It refuses
// a bundle with anything else in it, because pem.Decode skips a damaged block.
func ParsePublicKeysPEM(pemBundle string) (map[string]ed25519.PublicKey, error) {
	rest := []byte(strings.TrimSpace(pemBundle))
	keys := make(map[string]ed25519.PublicKey)
	for len(rest) > 0 {
		var block *pem.Block
		unread := rest
		block, rest = pem.Decode(unread)
		if block == nil {
			return nil, ErrInvalidKey
		}
		read := unread[:len(unread)-len(rest)]
		if !bytes.HasPrefix(read, []byte("-----BEGIN ")) || bytes.Count(read, []byte("-----BEGIN ")) != 1 {
			return nil, ErrInvalidKey
		}
		if block.Type != "PUBLIC KEY" {
			return nil, ErrInvalidKey
		}
		raw, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, ErrInvalidKey
		}
		pub, ok := raw.(ed25519.PublicKey)
		if !ok || len(pub) != ed25519.PublicKeySize {
			return nil, ErrInvalidKey
		}
		keys[KeyIDFromPublicKey(pub)] = pub
		rest = []byte(strings.TrimSpace(string(rest)))
	}
	if len(keys) == 0 {
		return nil, ErrInvalidKey
	}
	return keys, nil
}

// SignerOption configures a turn capability Signer.
type SignerOption func(*Signer)

// WithSignerClock overrides the clock used by Signer.Mint.
func WithSignerClock(now func() time.Time) SignerOption {
	return func(s *Signer) {
		if now != nil {
			s.now = now
		}
	}
}

// WithTTL sets the token validity duration (clamped to (0, MaxTTL]).
func WithTTL(ttl time.Duration) SignerOption {
	return func(s *Signer) {
		if ttl > 0 && ttl <= MaxTTL {
			s.ttl = ttl
		}
	}
}

// Signer mints signed Ed25519 per-turn capability tokens.
type Signer struct {
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
	kid  string
	ttl  time.Duration
	now  func() time.Time
}

// NewSigner constructs a Signer from an Ed25519 private key.
func NewSigner(priv ed25519.PrivateKey, opts ...SignerOption) (*Signer, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, ErrInvalidKey
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, ErrInvalidKey
	}
	s := &Signer{
		priv: priv,
		pub:  pub,
		kid:  KeyIDFromPublicKey(pub),
		ttl:  DefaultTTL,
		now:  time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// NewSignerFromPEM constructs a Signer from a PKCS8 Ed25519 private key PEM string.
func NewSignerFromPEM(pemStr string, opts ...SignerOption) (*Signer, error) {
	priv, err := ParsePrivateKeyPEM(pemStr)
	if err != nil {
		return nil, err
	}
	return NewSigner(priv, opts...)
}

// PublicKey returns the Signer's Ed25519 public key.
func (s *Signer) PublicKey() ed25519.PublicKey { return s.pub }

// KeyID returns the Signer's deterministic key identifier.
func (s *Signer) KeyID() string { return s.kid }

// Mint validates claims, populates version/kid/iat/exp/jti, and returns the signed token.
func (s *Signer) Mint(claims Claims) (string, Claims, error) {
	if s == nil || len(s.priv) != ed25519.PrivateKeySize {
		return "", Claims{}, ErrInvalidKey
	}
	if err := validateCoreClaims(&claims); err != nil {
		return "", Claims{}, err
	}
	now := s.now().UTC()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", Claims{}, fmt.Errorf("mint turn token nonce: %w", err)
	}
	claims.Version = TokenVersion
	claims.KeyID = s.kid
	claims.Tainted = claims.Tainted || claims.TaintClass != TaintTrustedOwner
	claims.IssuedAt = now.Unix()
	claims.ExpiresAt = now.Add(s.ttl).Unix()
	claims.JTI = hex.EncodeToString(nonce[:])

	rawPayload, err := json.Marshal(claims)
	if err != nil {
		return "", Claims{}, fmt.Errorf("marshal turn token claims: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawPayload)
	sig := ed25519.Sign(s.priv, []byte(SigningDomain+"\n"+payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(sig)
	return TokenPrefix + payloadB64 + "." + sigB64, claims, nil
}

// VerifierOption configures a turn capability Verifier.
type VerifierOption func(*Verifier)

// WithVerifierClock overrides the clock used by Verifier.Verify.
func WithVerifierClock(now func() time.Time) VerifierOption {
	return func(v *Verifier) {
		if now != nil {
			v.now = now
		}
	}
}

// Verifier verifies signed Ed25519 per-turn capability tokens against one or more trusted public keys.
type Verifier struct {
	keys map[string]ed25519.PublicKey
	now  func() time.Time
}

// NewVerifier constructs a Verifier from a map of kid -> Ed25519 public key.
func NewVerifier(keys map[string]ed25519.PublicKey, opts ...VerifierOption) (*Verifier, error) {
	if len(keys) == 0 {
		return nil, ErrInvalidKey
	}
	copied := make(map[string]ed25519.PublicKey, len(keys))
	for kid, pub := range keys {
		if len(pub) != ed25519.PublicKeySize {
			return nil, ErrInvalidKey
		}
		if kid == "" {
			kid = KeyIDFromPublicKey(pub)
		}
		copied[kid] = pub
	}
	v := &Verifier{
		keys: copied,
		now:  time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v, nil
}

// NewVerifierFromPEM constructs a Verifier from one or more concatenated PKIX Ed25519 public key PEM blocks.
func NewVerifierFromPEM(pemBundle string, opts ...VerifierOption) (*Verifier, error) {
	keys, err := ParsePublicKeysPEM(pemBundle)
	if err != nil {
		return nil, err
	}
	return NewVerifier(keys, opts...)
}

// Verify checks the token signature, validity window, claims, and gateway binding at the current clock time.
func (v *Verifier) Verify(token, expectedGatewayID string) (*Claims, error) {
	if v == nil {
		return nil, ErrInvalidKey
	}
	return v.VerifyAt(token, expectedGatewayID, v.now())
}

// VerifyAt checks the token signature, validity window, claims, and gateway binding at the given time.
func (v *Verifier) VerifyAt(token, expectedGatewayID string, now time.Time) (*Claims, error) {
	if v == nil || len(v.keys) == 0 {
		return nil, ErrInvalidKey
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > MaxTokenLength || !strings.HasPrefix(token, TokenPrefix) {
		return nil, ErrInvalidToken
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "v1" || parts[1] == "" || parts[2] == "" {
		return nil, ErrInvalidToken
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrInvalidToken
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, ErrInvalidSignature
	}

	var claims Claims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, ErrInvalidToken
	}
	if claims.Version != TokenVersion || claims.KeyID == "" {
		return nil, ErrInvalidClaims
	}

	pub, ok := v.keys[claims.KeyID]
	if !ok {
		return nil, ErrKeyNotFound
	}
	if !ed25519.Verify(pub, []byte(SigningDomain+"\n"+parts[1]), sigBytes) {
		return nil, ErrInvalidSignature
	}

	if err := validateCoreClaims(&claims); err != nil {
		return nil, err
	}
	if claims.JTI == "" || len(claims.JTI) > 64 {
		return nil, ErrInvalidClaims
	}
	if claims.IssuedAt <= 0 || claims.ExpiresAt <= claims.IssuedAt {
		return nil, ErrInvalidClaims
	}
	if claims.ExpiresAt-claims.IssuedAt > int64(MaxTTL/time.Second) {
		return nil, ErrInvalidClaims
	}
	nowSec := now.UTC().Unix()
	skewSec := int64(MaxClockSkew / time.Second)
	if nowSec > claims.ExpiresAt+skewSec || claims.IssuedAt > nowSec+skewSec {
		return nil, ErrExpiredToken
	}
	if expectedGatewayID != "" && claims.GatewayID != expectedGatewayID {
		return nil, ErrGatewayMismatch
	}
	claims.Tainted = claims.Tainted || claims.TaintClass != TaintTrustedOwner
	return &claims, nil
}
