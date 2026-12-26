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
// A nil *TurnVerifier always fails closed on VerifyRequest; AllowLegacyFallback
// controls whether tokenless requests may fall back to legacy validation during
// staged rollout.
type TurnVerifier struct {
	verifier *turncap.Verifier
	enforce  bool
}

// NewTurnVerifier constructs a strict TurnVerifier from an initialized core turncap.Verifier.
func NewTurnVerifier(v *turncap.Verifier) *TurnVerifier {
	if v == nil {
		return nil
	}
	return &TurnVerifier{verifier: v, enforce: true}
}

// NewTurnVerifierFromPEM parses one or more PKIX Ed25519 public keys (supporting rotation)
// and returns a strict TurnVerifier.
func NewTurnVerifierFromPEM(pemBundle string, opts ...turncap.VerifierOption) (*TurnVerifier, error) {
	normalized := normalizeTurnPublicKeyBundle(pemBundle)
	v, err := turncap.NewVerifierFromPEM(normalized, opts...)
	if err != nil {
		return nil, err
	}
	return &TurnVerifier{verifier: v, enforce: true}, nil
}

// WithEnforce returns a copy of v with staged enforcement toggled.
func (v *TurnVerifier) WithEnforce(enforce bool) *TurnVerifier {
	if v == nil {
		return nil
	}
	cp := *v
	cp.enforce = enforce
	return &cp
}

// Enforce reports whether missing turn capability tokens must fail closed.
func (v *TurnVerifier) Enforce() bool {
	return v != nil && v.enforce
}

// HasTurnToken reports whether a turn capability token (or non-nil turnToken field)
// is present in the HTTP header or JSON body.
func HasTurnToken(r *http.Request, body map[string]any) bool {
	if r != nil && strings.TrimSpace(r.Header.Get(turncap.HeaderName)) != "" {
		return true
	}
	if body != nil {
		if raw, exists := body["turnToken"]; exists && raw != nil {
			s, ok := raw.(string)
			if !ok || strings.TrimSpace(s) != "" {
				return true
			}
		}
	}
	return false
}

// AllowLegacyFallback reports whether a tokenless request may use legacy validation
// during staged rollout before gateway-turn-capability secrets and upgraded gateway
// extensions are provisioned everywhere. Whenever a turn token is presented on the
// request or enforcement is enabled, legacy fallback is never permitted.
func (v *TurnVerifier) AllowLegacyFallback(r *http.Request, body map[string]any) bool {
	if HasTurnToken(r, body) {
		return false
	}
	return v == nil || !v.enforce
}

func parseTurnEnforceEnv(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, errors.New("invalid TURN_CAPABILITY_ENFORCE value")
	}
}

// TurnVerifierFromEnv loads TURN_CAPABILITY_PUBLIC_KEYS, TURN_CAPABILITY_PUBLIC_KEY,
// and TURN_CAPABILITY_ENFORCE.
// Returns (nil, nil) when no keys are set and enforcement is disabled; returns an
// error if enforcement is enabled without keys or if PEM material / enforce flag is malformed.
func TurnVerifierFromEnv(getenv func(string) string, opts ...turncap.VerifierOption) (*TurnVerifier, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	enforce, err := parseTurnEnforceEnv(getenv("TURN_CAPABILITY_ENFORCE"))
	if err != nil {
		return nil, err
	}
	var parts []string
	if multi := strings.TrimSpace(getenv("TURN_CAPABILITY_PUBLIC_KEYS")); multi != "" {
		parts = append(parts, normalizeTurnPublicKeyBundle(multi))
	}
	if single := strings.TrimSpace(getenv("TURN_CAPABILITY_PUBLIC_KEY")); single != "" {
		parts = append(parts, normalizeTurnPublicKeyBundle(single))
	}
	if len(parts) == 0 {
		if enforce {
			return nil, ErrTurnVerifierUnconfigured
		}
		return nil, nil
	}
	v, err := turncap.NewVerifierFromPEM(strings.Join(parts, "\n"), opts...)
	if err != nil {
		return nil, err
	}
	return &TurnVerifier{verifier: v, enforce: enforce}, nil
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
