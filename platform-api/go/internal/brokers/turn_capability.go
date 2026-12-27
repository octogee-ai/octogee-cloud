package brokers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

const (
	defaultGatewayTurnKeyCacheTTL      = 60 * time.Second
	defaultGatewayTurnKeyStaleGrace    = 30 * time.Second
	defaultGatewayTurnKeyRefreshWindow = 5 * time.Second
	defaultGatewayTurnKeyCacheMax      = 2048
)

var (
	ErrTurnVerifierUnconfigured = errors.New("turn capability verifier not configured")
	ErrTurnTokenMissing         = errors.New("turn capability token missing")
	ErrTurnTokenConflict        = errors.New("conflicting turn capability tokens in header and body")
)

// GatewayTurnKeyLookup returns the PKIX Ed25519 public key PEM bundle registered
// for gatewayID, or "" when no per-gateway key is registered yet.
type GatewayTurnKeyLookup func(ctx context.Context, gatewayID string) (string, error)

type cachedGatewayTurnVerifier struct {
	pubPEM        string
	verifier      *turncap.Verifier
	fetchedAt     time.Time
	lastMissedKID string
	lastMissAt    time.Time
}

type gatewayLookupLock struct {
	ch   chan struct{}
	refs int
}

// TurnVerifier wraps core/go/turncap.Verifier for HTTP broker request verification.
// A nil *TurnVerifier always fails closed on VerifyRequest; AllowLegacyFallback
// controls whether tokenless requests may fall back to legacy validation during
// staged rollout.
type TurnVerifier struct {
	verifier      *turncap.Verifier
	enforce       bool
	gatewayLookup GatewayTurnKeyLookup
	verifierOpts  []turncap.VerifierOption
	now           func() time.Time
	cacheTTL      time.Duration
	staleGrace    time.Duration
	mu            sync.Mutex
	byGateway     map[string]cachedGatewayTurnVerifier
	order         []string
	gwLocks       map[string]*gatewayLookupLock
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
	return &TurnVerifier{
		verifier:      v.verifier,
		enforce:       enforce,
		gatewayLookup: v.gatewayLookup,
		verifierOpts:  append([]turncap.VerifierOption(nil), v.verifierOpts...),
		now:           v.now,
		cacheTTL:      v.cacheTTL,
		staleGrace:    v.staleGrace,
		byGateway:     make(map[string]cachedGatewayTurnVerifier),
	}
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
	return TurnVerifierFromEnvWithLookup(getenv, nil, opts...)
}

// TurnVerifierFromEnvWithLookup loads legacy global TURN_CAPABILITY_PUBLIC_KEY(S) for
// dual-accept rollout compatibility alongside a per-gateway public-key registry lookup.
func TurnVerifierFromEnvWithLookup(getenv func(string) string, gatewayLookup GatewayTurnKeyLookup, opts ...turncap.VerifierOption) (*TurnVerifier, error) {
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
	optsCopy := append([]turncap.VerifierOption(nil), opts...)
	if len(parts) == 0 {
		if gatewayLookup == nil {
			if enforce {
				return nil, ErrTurnVerifierUnconfigured
			}
			return nil, nil
		}
		return &TurnVerifier{
			enforce:       enforce,
			gatewayLookup: gatewayLookup,
			verifierOpts:  optsCopy,
			byGateway:     make(map[string]cachedGatewayTurnVerifier),
		}, nil
	}
	v, err := turncap.NewVerifierFromPEM(strings.Join(parts, "\n"), optsCopy...)
	if err != nil {
		return nil, err
	}
	return &TurnVerifier{
		verifier:      v,
		enforce:       enforce,
		gatewayLookup: gatewayLookup,
		verifierOpts:  optsCopy,
		byGateway:     make(map[string]cachedGatewayTurnVerifier),
	}, nil
}

func extractTurnTokenKID(tok string) string {
	rest, ok := strings.CutPrefix(tok, turncap.TokenPrefix)
	if !ok {
		return ""
	}
	payloadB64, _, ok := strings.Cut(rest, ".")
	if !ok || payloadB64 == "" {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return ""
	}
	var hdr struct {
		KeyID string `json:"kid"`
	}
	if json.Unmarshal(raw, &hdr) != nil {
		return ""
	}
	return hdr.KeyID
}

func (v *TurnVerifier) currentTime() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

func (v *TurnVerifier) keyCacheTTL() time.Duration {
	if v.cacheTTL > 0 {
		return v.cacheTTL
	}
	return defaultGatewayTurnKeyCacheTTL
}

func (v *TurnVerifier) keyStaleGrace() time.Duration {
	if v.staleGrace > 0 {
		return v.staleGrace
	}
	return defaultGatewayTurnKeyStaleGrace
}

func (v *TurnVerifier) deleteCachedLocked(gatewayID string) {
	if _, exists := v.byGateway[gatewayID]; !exists {
		return
	}
	delete(v.byGateway, gatewayID)
	for i, id := range v.order {
		if id == gatewayID {
			v.order = append(v.order[:i], v.order[i+1:]...)
			break
		}
	}
}

func (v *TurnVerifier) lockGateway(ctx context.Context, gatewayID string) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	v.mu.Lock()
	if v.gwLocks == nil {
		v.gwLocks = make(map[string]*gatewayLookupLock)
	}
	l := v.gwLocks[gatewayID]
	if l == nil {
		l = &gatewayLookupLock{ch: make(chan struct{}, 1)}
		v.gwLocks[gatewayID] = l
	}
	l.refs++
	v.mu.Unlock()

	releaseRef := func() {
		v.mu.Lock()
		l.refs--
		if l.refs == 0 && v.gwLocks[gatewayID] == l {
			delete(v.gwLocks, gatewayID)
		}
		v.mu.Unlock()
	}

	if ctx == nil {
		l.ch <- struct{}{}
	} else {
		select {
		case l.ch <- struct{}{}:
		case <-ctx.Done():
			releaseRef()
			return nil, ctx.Err()
		}
	}

	return func() {
		<-l.ch
		releaseRef()
	}, nil
}

func (v *TurnVerifier) verifierForGateway(ctx context.Context, gatewayID, missedKID string) (*turncap.Verifier, error) {
	if v.gatewayLookup == nil || gatewayID == "" {
		return nil, nil
	}
	ttl := v.keyCacheTTL()
	staleGrace := v.keyStaleGrace()
	forceRefresh := missedKID != ""

	now := v.currentTime()
	v.mu.Lock()
	if entry, ok := v.byGateway[gatewayID]; ok && entry.verifier != nil && now.Sub(entry.fetchedAt) < ttl {
		if !forceRefresh || (missedKID == entry.lastMissedKID && now.Sub(entry.lastMissAt) < defaultGatewayTurnKeyRefreshWindow) {
			v.mu.Unlock()
			return entry.verifier, nil
		}
	}
	v.mu.Unlock()

	unlockGW, err := v.lockGateway(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	defer unlockGW()

	now = v.currentTime()
	v.mu.Lock()
	entry, ok := v.byGateway[gatewayID]
	if ok && entry.verifier != nil && now.Sub(entry.fetchedAt) < ttl {
		if !forceRefresh || (missedKID == entry.lastMissedKID && now.Sub(entry.lastMissAt) < defaultGatewayTurnKeyRefreshWindow) {
			v.mu.Unlock()
			return entry.verifier, nil
		}
	}
	v.mu.Unlock()

	fetchTime := v.currentTime()
	rawPEM, err := v.gatewayLookup(ctx, gatewayID)
	if err != nil {
		checkNow := v.currentTime()
		if ok && entry.verifier != nil {
			if checkNow.Sub(entry.fetchedAt) > ttl+staleGrace {
				v.mu.Lock()
				v.deleteCachedLocked(gatewayID)
				v.mu.Unlock()
				return nil, err
			}
			if !forceRefresh {
				return entry.verifier, nil
			}
		}
		return nil, err
	}

	normalized := normalizeTurnPublicKeyBundle(rawPEM)
	if normalized == "" {
		v.mu.Lock()
		v.deleteCachedLocked(gatewayID)
		v.mu.Unlock()
		return nil, nil
	}

	perGW, err := turncap.NewVerifierFromPEM(normalized, v.verifierOpts...)
	if err != nil {
		return nil, err
	}

	v.mu.Lock()
	if v.byGateway == nil {
		v.byGateway = make(map[string]cachedGatewayTurnVerifier)
	}
	if _, exists := v.byGateway[gatewayID]; !exists {
		if len(v.byGateway) >= defaultGatewayTurnKeyCacheMax && len(v.order) > 0 {
			evict := v.order[0]
			v.order = v.order[1:]
			delete(v.byGateway, evict)
		}
		v.order = append(v.order, gatewayID)
	}
	updated := cachedGatewayTurnVerifier{
		pubPEM:    normalized,
		verifier:  perGW,
		fetchedAt: fetchTime,
	}
	if forceRefresh {
		updated.lastMissedKID = missedKID
		updated.lastMissAt = fetchTime
	}
	v.byGateway[gatewayID] = updated
	v.mu.Unlock()
	return perGW, nil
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
// Fails closed if neither a per-gateway verifier nor legacy global verifier matches.
func (v *TurnVerifier) VerifyRequest(r *http.Request, body map[string]any, boundGatewayID string) (*turncap.Claims, error) {
	if v == nil || (v.verifier == nil && v.gatewayLookup == nil) {
		return nil, ErrTurnVerifierUnconfigured
	}
	boundGatewayID = strings.TrimSpace(boundGatewayID)
	if boundGatewayID == "" {
		return nil, turncap.ErrGatewayMismatch
	}
	var hdrTok string
	ctx := context.Background()
	if r != nil {
		hdrTok = strings.TrimSpace(r.Header.Get(turncap.HeaderName))
		ctx = r.Context()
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

	var perGWErr error
	if v.gatewayLookup != nil {
		perGW, err := v.verifierForGateway(ctx, boundGatewayID, "")
		if err != nil {
			perGWErr = err
		} else if perGW != nil {
			claims, verifyErr := perGW.Verify(tok, boundGatewayID)
			if verifyErr == nil {
				return claims, nil
			}
			if errors.Is(verifyErr, turncap.ErrKeyNotFound) {
				if kid := extractTurnTokenKID(tok); kid != "" {
					if refreshed, refErr := v.verifierForGateway(ctx, boundGatewayID, kid); refErr == nil && refreshed != nil {
						if claims, rVerifyErr := refreshed.Verify(tok, boundGatewayID); rVerifyErr == nil {
							return claims, nil
						} else {
							verifyErr = rVerifyErr
						}
					} else if refErr != nil {
						verifyErr = refErr
					}
				}
			}
			perGWErr = verifyErr
		}
	}

	if v.verifier != nil {
		return v.verifier.Verify(tok, boundGatewayID)
	}
	if perGWErr != nil {
		return nil, perGWErr
	}
	return nil, turncap.ErrKeyNotFound
}
