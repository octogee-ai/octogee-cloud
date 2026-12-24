package brokers

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

var (
	ErrTurnVerifierUnconfigured = errors.New("turn capability verifier not configured")
	ErrTurnTokenMissing         = errors.New("turn capability token missing")
	ErrTurnTokenConflict        = errors.New("conflicting turn capability tokens in header and body")
)

// TurnVerifier wraps core/go/turncap.Verifier for HTTP broker request verification.
// A nil *TurnVerifier always fails closed.
type TurnVerifier struct {
	verifier *turncap.Verifier
}

// NewTurnVerifier constructs a TurnVerifier from an initialized core turncap.Verifier.
func NewTurnVerifier(v *turncap.Verifier) *TurnVerifier {
	if v == nil {
		return nil
	}
	return &TurnVerifier{verifier: v}
}

// NewTurnVerifierFromPEM parses one or more PKIX Ed25519 public keys (supporting rotation).
func NewTurnVerifierFromPEM(pemBundle string, opts ...turncap.VerifierOption) (*TurnVerifier, error) {
	normalized := normalizeTurnPublicKeyBundle(pemBundle)
	v, err := turncap.NewVerifierFromPEM(normalized, opts...)
	if err != nil {
		return nil, err
	}
	return &TurnVerifier{verifier: v}, nil
}

// TurnVerifierFromEnv loads TURN_CAPABILITY_PUBLIC_KEYS and/or TURN_CAPABILITY_PUBLIC_KEY.
// Returns (nil, nil) if neither environment variable is set; returns an error if configured
// with malformed PEM material.
func TurnVerifierFromEnv(getenv func(string) string, opts ...turncap.VerifierOption) (*TurnVerifier, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var parts []string
	if multi := strings.TrimSpace(getenv("TURN_CAPABILITY_PUBLIC_KEYS")); multi != "" {
		parts = append(parts, normalizeTurnPublicKeyBundle(multi))
	}
	if single := strings.TrimSpace(getenv("TURN_CAPABILITY_PUBLIC_KEY")); single != "" {
		parts = append(parts, normalizeTurnPublicKeyBundle(single))
	}
	if len(parts) == 0 {
		return nil, nil
	}
	v, err := turncap.NewVerifierFromPEM(strings.Join(parts, "\n"), opts...)
	if err != nil {
		return nil, err
	}
	return &TurnVerifier{verifier: v}, nil
}

func normalizeTurnPublicKeyBundle(raw string) string {
	s := strings.ReplaceAll(raw, `\n`, "\n")
	segments := strings.Split(s, ",")
	cleaned := make([]string, 0, len(segments))
	for _, seg := range segments {
		if trimmed := strings.TrimSpace(seg); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return strings.Join(cleaned, "\n")
}

// VerifyRequest extracts the signed turn capability token from X-Octogee-Turn-Token
// (or body["turnToken"] when header is absent, rejecting mismatches when both exist)
// and verifies the Ed25519 signature, validity window, and gateway binding.
// Fails closed if the verifier is nil, the token is missing/invalid/expired, or boundGatewayID mismatches.
func (v *TurnVerifier) VerifyRequest(r *http.Request, body map[string]any, boundGatewayID string) (*turncap.Claims, error) {
	if v == nil || v.verifier == nil {
		return nil, ErrTurnVerifierUnconfigured
	}
	boundGatewayID = strings.TrimSpace(boundGatewayID)
	if boundGatewayID == "" {
		return nil, turncap.ErrGatewayMismatch
	}
	var hdrTok string
	if r != nil {
		hdrTok = strings.TrimSpace(r.Header.Get(turncap.HeaderName))
	}
	var bodyTok string
	if body != nil {
		if raw, exists := body["turnToken"]; exists && raw != nil {
			s, ok := raw.(string)
			if !ok {
				return nil, turncap.ErrInvalidToken
			}
			bodyTok = strings.TrimSpace(s)
		}
	}
	if hdrTok != "" && bodyTok != "" && hdrTok != bodyTok {
		return nil, ErrTurnTokenConflict
	}
	tok := hdrTok
	if tok == "" {
		tok = bodyTok
	}
	if tok == "" {
		return nil, ErrTurnTokenMissing
	}
	return v.verifier.Verify(tok, boundGatewayID)
}
