package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SleepStateAwake        = "awake"
	SleepStateSleepingPrep = "sleeping_prep"
	SleepStateSleeping     = "sleeping"
	SleepStateWaking       = "waking"

	DefaultWakeTimeoutMs            = 15000
	MaxWakeTimeoutMs                = 30000
	DefaultActivityFlushInterval    = 15 * time.Second
	MaxActivityBatchSize            = 500
	DefaultMaxGlobalHoldWaiters     = 2000
	DefaultMaxPerGatewayHoldWaiters = 64
	DefaultMaxPerIPHoldWaiters      = 32
	DefaultHoldRetryAfterSeconds    = 2
	DefaultSSEInitialBackoff        = 250 * time.Millisecond
	DefaultSSEMaxBackoff            = 15 * time.Second
	DefaultTicketVerifyTimeout      = 2 * time.Second
	DefaultTicketCacheTTL           = 15 * time.Second
	DefaultTicketCacheMaxEntries    = 1024
	maxOpaqueTicketLength           = 512
	maxOpaqueTicketsPerRequest      = 4
	maxSSEEventBytes                = 16 * 1024 * 1024

	DefaultEdgeSessionCookieName     = "octogee_gw_session"
	DefaultOpenClawSessionCookieName = "__Secure-octogee-openclaw"
)

var (
	ErrWakeAuthRequired = errors.New("authentication required to wake sleeping gateway")
	ErrHoldQueueFull    = errors.New("wake hold queue full")
	ErrOriginNotAllowed = errors.New("woken gateway origin is outside allowed CIDRs")
)

// SleepSummary mirrors GatewaySleepSummary from the Sleep & Wake wire contract.
type SleepSummary struct {
	GatewayID         string `json:"gatewayId"`
	SleepState        string `json:"sleepState"`
	SleepEpoch        int64  `json:"sleepEpoch"`
	WakeMode          string `json:"wakeMode"`
	Origin            string `json:"origin,omitempty"`
	LastStateChangeAt int64  `json:"lastStateChangeAt"`
}

// WakeResult mirrors the 200 OK payload of POST /internal/sleep/{gatewayId}/wake.
type WakeResult struct {
	GatewayID     string `json:"gatewayId"`
	SleepState    string `json:"sleepState"`
	SleepEpoch    int64  `json:"sleepEpoch"`
	Origin        string `json:"origin"`
	WakeMode      string `json:"wakeMode"`
	CacheTier     string `json:"cacheTier"`
	WakeLatencyMs int64  `json:"wakeLatencyMs"`
}

// WakeHTTPError represents a structured non-200 error from fleet-controller's wake endpoint.
type WakeHTTPError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter string
}

func (e *WakeHTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("wake failed with HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("wake failed with HTTP %d: %s", e.StatusCode, e.Message)
}

// WakeAuthenticator verifies whether an inbound request carries a valid,
// non-expired caller credential authorized to wake gatewayID.
type WakeAuthenticator func(r *http.Request, gatewayID string) bool

// WakeAuthConfig configures the built-in HMAC-SHA256 / Ed25519 wake authenticator.
type WakeAuthConfig struct {
	HMACSecrets       [][]byte
	Ed25519PublicKeys []ed25519.PublicKey
	CookieNames       []string
	AllowedIssuers    []string
	AllowedAudiences  []string
	Now               func() time.Time
}

// SleepWakeOptions configures SleepWakeCoordinator.
type SleepWakeOptions struct {
	ControllerURL            string
	TicketVerifyURL          string
	TicketVerifyTimeout      time.Duration
	TicketCacheTTL           time.Duration
	TicketCacheMaxEntries    int
	SATokenFile              string
	TokenProvider            func() (string, error)
	AllowedOriginCIDRs       []netip.Prefix
	Authenticator            WakeAuthenticator
	AuthConfig               WakeAuthConfig
	WakeTimeout              time.Duration
	ActivityFlushInterval    time.Duration
	MaxActivityBatchSize     int
	MaxGlobalHoldWaiters     int
	MaxPerGatewayHoldWaiters int
	MaxPerIPHoldWaiters      int
	HoldRetryAfterSeconds    int
	SSEInitialBackoff        time.Duration
	SSEMaxBackoff            time.Duration
	DialContext              func(ctx context.Context, network, addr string) (net.Conn, error)
	HTTPClient               *http.Client
	SSEHTTPClient            *http.Client
	Now                      func() time.Time
	Log                      LogFunc
	Warn                     LogFunc
	Info                     LogFunc
}

type wakeFlight struct {
	done    chan struct{}
	result  WakeResult
	err     error
	waiters int
	cancel  context.CancelFunc
}

type gatewayActivity struct {
	activeConnections int64
	lastActivityMs    int64
	dirty             bool
	inFlightFlushes   int
}

// SleepWakeCoordinator maintains a lock-free view of gateway sleep state from
// fleet-controller's SSE stream, enforces auth-before-wake and bounded
// single-flight wake holding, validates woken origins against allowed CIDRs,
// and flushes active connection / byte-transfer activity heartbeats.
type SleepWakeCoordinator struct {
	controllerURL            string
	ticketVerifyURL          string
	ticketVerifyTimeout      time.Duration
	ticketCacheTTL           time.Duration
	ticketCacheMaxEntries    int
	tokenProvider            func() (string, error)
	allowedOriginCIDRs       []netip.Prefix
	authenticator            WakeAuthenticator
	wakeTimeout              time.Duration
	activityFlushInterval    time.Duration
	maxActivityBatchSize     int
	maxGlobalHoldWaiters     int
	maxPerGatewayHoldWaiters int
	maxPerIPHoldWaiters      int
	holdRetryAfterSeconds    int
	sseInitialBackoff        time.Duration
	sseMaxBackoff            time.Duration
	httpClient               *http.Client
	ticketHTTPClient         *http.Client
	sseHTTPClient            *http.Client
	ownTransport             *http.Transport
	now                      func() time.Time
	log                      LogFunc
	warn                     LogFunc
	info                     LogFunc

	// Lock-free reads via atomic.Pointer; writers serialize copy-on-write via stateWriteMu.
	states       atomic.Pointer[map[string]SleepSummary]
	stateWriteMu sync.Mutex

	// Bounded positive cache for remote opaque ticket verification.
	ticketCacheMu    sync.Mutex
	ticketCache      map[[sha256.Size]byte]time.Time
	ticketCacheOrder [][sha256.Size]byte

	// Bounded hold concurrency accounting.
	holdMu            sync.Mutex
	globalHoldWaiters int
	perGatewayWaiters map[string]int
	perIPWaiters      map[string]int

	// Single-flight wake registry.
	flightMu sync.Mutex
	inFlight map[string]*wakeFlight

	// Per-gateway active connection and activity timestamp tracker.
	activityMu sync.RWMutex
	activity   map[string]*gatewayActivity

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	startOnce sync.Once
	closeOnce sync.Once
}

func isSleepingOrTransitioning(state string) bool {
	switch state {
	case SleepStateSleeping, SleepStateSleepingPrep, SleepStateWaking:
		return true
	default:
		return false
	}
}

// ParseAllowedCIDRs parses comma or whitespace separated CIDR prefixes.
func ParseAllowedCIDRs(raw string) ([]netip.Prefix, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	out := make([]netip.Prefix, 0, len(fields))
	for _, field := range fields {
		p, err := netip.ParsePrefix(field)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", field, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// ParseEd25519PublicKey parses an Ed25519 public key from PEM (PKIX), base64,
// base64url, or hex encoding.
func ParseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty Ed25519 public key")
	}
	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 public key")
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse Ed25519 PEM public key: %w", err)
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok || len(pub) != ed25519.PublicKeySize {
			return nil, errors.New("PEM key is not an Ed25519 public key")
		}
		return pub, nil
	}
	if dec, err := hex.DecodeString(trimmed); err == nil && len(dec) == ed25519.PublicKeySize {
		return ed25519.PublicKey(dec), nil
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if dec, err := enc.DecodeString(trimmed); err == nil && len(dec) == ed25519.PublicKeySize {
			return ed25519.PublicKey(dec), nil
		}
	}
	return nil, errors.New("unsupported Ed25519 public key encoding")
}

func parseEd25519PublicKeys(raw string) ([]ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.Contains(trimmed, "-----BEGIN") {
		var keys []ed25519.PublicKey
		rest := []byte(trimmed)
		for {
			block, remaining := pem.Decode(rest)
			if block == nil {
				break
			}
			parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parse Ed25519 PEM public key: %w", err)
			}
			pub, ok := parsed.(ed25519.PublicKey)
			if !ok || len(pub) != ed25519.PublicKeySize {
				return nil, errors.New("PEM key is not an Ed25519 public key")
			}
			keys = append(keys, pub)
			rest = remaining
		}
		if len(keys) == 0 {
			return nil, errors.New("no valid PEM Ed25519 public keys found")
		}
		return keys, nil
	}
	fields := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	keys := make([]ed25519.PublicKey, 0, len(fields))
	for _, field := range fields {
		pub, err := ParseEd25519PublicKey(field)
		if err != nil {
			return nil, err
		}
		keys = append(keys, pub)
	}
	return keys, nil
}

func parseHMACSecrets(raw string) [][]byte {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([][]byte, 0, len(parts))
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s == "" {
			continue
		}
		if b64, ok := strings.CutPrefix(s, "base64:"); ok {
			if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64)); err == nil && len(dec) > 0 {
				out = append(out, dec)
			}
			continue
		}
		if hx, ok := strings.CutPrefix(s, "hex:"); ok {
			if dec, err := hex.DecodeString(strings.TrimSpace(hx)); err == nil && len(dec) > 0 {
				out = append(out, dec)
			}
			continue
		}
		out = append(out, []byte(s))
	}
	return out
}

type wakeTokenHeader struct {
	Alg string          `json:"alg"`
	Typ json.RawMessage `json:"typ,omitempty"`
}

type wakeTokenClaims struct {
	GID       string          `json:"gid"`
	GatewayID string          `json:"gatewayId"`
	GW        string          `json:"gw"`
	AbsMs     int64           `json:"abs"`
	Exp       int64           `json:"exp"`
	Nbf       int64           `json:"nbf"`
	Iss       json.RawMessage `json:"iss,omitempty"`
	Aud       json.RawMessage `json:"aud,omitempty"`
}

type wakeClaimPolicy struct {
	allowedIssuers   []string
	allowedAudiences []string
}

func normalizeClaimAllowlist(values []string) []string {
	var out []string
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func verifyTokenTyp(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var typ string
	if err := json.Unmarshal(raw, &typ); err != nil {
		return false
	}
	return strings.EqualFold(typ, "JWT")
}

func verifyIssuerClaim(raw json.RawMessage, allowed []string) bool {
	if len(raw) == 0 {
		return len(allowed) == 0
	}
	var iss string
	if err := json.Unmarshal(raw, &iss); err != nil || strings.TrimSpace(iss) == "" {
		return false
	}
	if len(allowed) == 0 {
		return false
	}
	for _, candidate := range allowed {
		if iss == candidate {
			return true
		}
	}
	return false
}

func parseAudienceClaim(raw json.RawMessage) ([]string, bool) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if strings.TrimSpace(single) == "" {
			return nil, false
		}
		return []string{single}, true
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		return nil, false
	}
	for _, entry := range list {
		if strings.TrimSpace(entry) == "" {
			return nil, false
		}
	}
	return list, true
}

func verifyAudienceClaim(raw json.RawMessage, gatewayID string, allowed []string) bool {
	if len(raw) == 0 {
		return len(allowed) == 0
	}
	auds, ok := parseAudienceClaim(raw)
	if !ok {
		return false
	}
	targets := allowed
	if len(targets) == 0 {
		targets = []string{gatewayID}
	}
	for _, aud := range auds {
		for _, target := range targets {
			if aud == target {
				return true
			}
		}
	}
	return false
}

func timestampFromClaim(raw int64) time.Time {
	// Values > 1e12 are Unix milliseconds; smaller positive values are Unix seconds.
	if raw > 1_000_000_000_000 {
		return time.UnixMilli(raw)
	}
	return time.Unix(raw, 0)
}

func verifyWakeClaims(rawPayload []byte, gatewayID string, now time.Time) bool {
	return verifyWakeClaimsWithPolicy(rawPayload, gatewayID, now, wakeClaimPolicy{})
}

func verifyWakeClaimsWithPolicy(rawPayload []byte, gatewayID string, now time.Time, policy wakeClaimPolicy) bool {
	var claims wakeTokenClaims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return false
	}
	claimGW := claims.GID
	if claimGW == "" {
		claimGW = claims.GatewayID
	}
	if claimGW == "" {
		claimGW = claims.GW
	}
	if claimGW == "" || claimGW != gatewayID {
		return false
	}
	if !verifyIssuerClaim(claims.Iss, policy.allowedIssuers) {
		return false
	}
	if !verifyAudienceClaim(claims.Aud, gatewayID, policy.allowedAudiences) {
		return false
	}
	var expiresAt time.Time
	switch {
	case claims.AbsMs > 0:
		expiresAt = time.UnixMilli(claims.AbsMs)
	case claims.Exp > 0:
		expiresAt = timestampFromClaim(claims.Exp)
	default:
		return false
	}
	if !expiresAt.After(now) {
		return false
	}
	if claims.Nbf > 0 {
		nbfTime := timestampFromClaim(claims.Nbf)
		if now.Before(nbfTime) {
			return false
		}
	}
	return true
}

func verifyHMACSignature(signingInput, providedSig []byte, secrets [][]byte) bool {
	if len(providedSig) != sha256.Size {
		return false
	}
	for _, secret := range secrets {
		if len(secret) == 0 {
			continue
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write(signingInput)
		if hmac.Equal(providedSig, mac.Sum(nil)) {
			return true
		}
	}
	return false
}

func verifyEd25519Signature(signingInput, providedSig []byte, pubKeys []ed25519.PublicKey) bool {
	if len(providedSig) != ed25519.SignatureSize {
		return false
	}
	for _, pub := range pubKeys {
		if len(pub) != ed25519.PublicKeySize {
			continue
		}
		if ed25519.Verify(pub, signingInput, providedSig) {
			return true
		}
	}
	return false
}

func verifySignedCredential(token, gatewayID string, hmacSecrets [][]byte, ed25519Keys []ed25519.PublicKey, now time.Time) bool {
	return verifySignedCredentialWithPolicy(token, gatewayID, hmacSecrets, ed25519Keys, now, wakeClaimPolicy{})
}

func verifySignedCredentialWithPolicy(token, gatewayID string, hmacSecrets [][]byte, ed25519Keys []ed25519.PublicKey, now time.Time, policy wakeClaimPolicy) bool {
	token = strings.TrimSpace(token)
	if token == "" || gatewayID == "" {
		return false
	}
	parts := strings.Split(token, ".")
	switch len(parts) {
	case 2:
		// Two-part format: <base64url(json_payload)>.<base64url(sig)>
		// Matches gateway-edge's __Secure-octogee-openclaw and signed edge cookies/tickets.
		if parts[0] == "" || parts[1] == "" {
			return false
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return false
		}
		signingInput := []byte(parts[0])
		sigOK := verifyHMACSignature(signingInput, sig, hmacSecrets) ||
			verifyEd25519Signature(signingInput, sig, ed25519Keys)
		if !sigOK {
			return false
		}
		payload, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			return false
		}
		return verifyWakeClaimsWithPolicy(payload, gatewayID, now, policy)

	case 3:
		// Standard three-part JWS/JWT: <header>.<payload>.<sig> (HS256 or EdDSA).
		if parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return false
		}
		rawHdr, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			return false
		}
		var hdr wakeTokenHeader
		if err := json.Unmarshal(rawHdr, &hdr); err != nil {
			return false
		}
		if !verifyTokenTyp(hdr.Typ) {
			return false
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			return false
		}
		signingInput := []byte(parts[0] + "." + parts[1])
		var sigOK bool
		switch hdr.Alg {
		case "HS256":
			sigOK = verifyHMACSignature(signingInput, sig, hmacSecrets)
		case "EdDSA":
			sigOK = verifyEd25519Signature(signingInput, sig, ed25519Keys)
		default:
			return false
		}
		if !sigOK {
			return false
		}
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return false
		}
		return verifyWakeClaimsWithPolicy(payload, gatewayID, now, policy)

	default:
		return false
	}
}

func extractLaunchTicketFromRequest(r *http.Request, gatewayID string) string {
	pathname, _ := splitRawTarget(requestRawURL(r))
	var tail string
	switch {
	case strings.HasPrefix(pathname, "/g/"+gatewayID+"/"):
		tail = pathname[len("/g/"+gatewayID):]
	case strings.HasPrefix(pathname, "/api/g/"+gatewayID+"/"):
		tail = pathname[len("/api/g/"+gatewayID):]
	default:
		return ""
	}
	if strings.HasPrefix(tail, "/r/") {
		rest := tail[len("/r/"):]
		if idx := strings.IndexByte(rest, '/'); idx > 0 && isPositiveIntDigits(rest[:idx]) {
			tail = rest[idx:]
		}
	}
	for _, prefix := range []string{
		"/openclaw/launch/",
		"/api/openclaw/ws/",
		"/openclaw/ws/",
		"/api/voice/ws/",
		"/voice/ws/",
	} {
		if rest, ok := strings.CutPrefix(tail, prefix); ok && rest != "" && !strings.Contains(rest, "/") {
			if decoded, err := url.PathUnescape(rest); err == nil {
				return decoded
			}
			return rest
		}
	}
	return ""
}

func isValidOpaqueTicketCandidate(raw string) bool {
	if raw == "" || len(raw) > maxOpaqueTicketLength {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x21 || raw[i] == 0x7f {
			return false
		}
	}
	return true
}

func extractOpaqueTicketCandidates(r *http.Request, gatewayID string) []string {
	if r == nil || gatewayID == "" {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, maxOpaqueTicketsPerRequest)
	add := func(val string) {
		val = strings.TrimSpace(val)
		if !isValidOpaqueTicketCandidate(val) || len(out) >= maxOpaqueTicketsPerRequest {
			return
		}
		if _, dup := seen[val]; dup {
			return
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}

	if pathTicket := extractLaunchTicketFromRequest(r, gatewayID); pathTicket != "" {
		add(pathTicket)
	}
	if r.URL != nil && r.URL.RawQuery != "" {
		q := r.URL.Query()
		for _, param := range []string{"ticket", "ws_ticket", "launch_ticket"} {
			for _, val := range q[param] {
				add(val)
			}
		}
	}
	for _, hdr := range []string{"X-Octogee-Wake-Ticket", "X-Gateway-Ticket"} {
		if val := r.Header.Get(hdr); val != "" {
			add(val)
		}
	}
	return out
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

// NewSignedWakeAuthenticator returns a fail-closed WakeAuthenticator that
// verifies HMAC-SHA256 and/or Ed25519 signed edge session cookies, launch/WS
// tickets, or Authorization: Bearer tokens bound to gatewayID.
// When no keys are configured, it always returns false (fail-closed).
func NewSignedWakeAuthenticator(cfg WakeAuthConfig) WakeAuthenticator {
	hmacSecrets := make([][]byte, 0, len(cfg.HMACSecrets))
	for _, s := range cfg.HMACSecrets {
		if len(s) > 0 {
			hmacSecrets = append(hmacSecrets, append([]byte(nil), s...))
		}
	}
	edKeys := make([]ed25519.PublicKey, 0, len(cfg.Ed25519PublicKeys))
	for _, k := range cfg.Ed25519PublicKeys {
		if len(k) == ed25519.PublicKeySize {
			edKeys = append(edKeys, append(ed25519.PublicKey(nil), k...))
		}
	}
	if len(hmacSecrets) == 0 && len(edKeys) == 0 {
		return func(_ *http.Request, _ string) bool {
			return false
		}
	}
	cookieNames := cfg.CookieNames
	if len(cookieNames) == 0 {
		cookieNames = []string{DefaultEdgeSessionCookieName, DefaultOpenClawSessionCookieName}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	policy := wakeClaimPolicy{
		allowedIssuers:   normalizeClaimAllowlist(cfg.AllowedIssuers),
		allowedAudiences: normalizeClaimAllowlist(cfg.AllowedAudiences),
	}

	return func(r *http.Request, gatewayID string) bool {
		if r == nil || gatewayID == "" {
			return false
		}
		now := nowFn()

		// 1. Signed edge session cookies (octogee_gw_session / __Secure-octogee-openclaw).
		for _, cookieName := range cookieNames {
			for _, c := range r.Cookies() {
				if c.Name == cookieName && verifySignedCredentialWithPolicy(c.Value, gatewayID, hmacSecrets, edKeys, now, policy) {
					return true
				}
			}
		}

		// 2. Authorization: Bearer <token>.
		if bearer := extractBearerToken(r); bearer != "" {
			if verifySignedCredentialWithPolicy(bearer, gatewayID, hmacSecrets, edKeys, now, policy) {
				return true
			}
		}

		// 3. Signed gateway launch ticket in path (/g/<gwId>/openclaw/launch/<ticket>).
		if launchTicket := extractLaunchTicketFromRequest(r, gatewayID); launchTicket != "" {
			if verifySignedCredentialWithPolicy(launchTicket, gatewayID, hmacSecrets, edKeys, now, policy) {
				return true
			}
		}

		// 4. Signed WS/launch ticket in query string or explicit ticket header.
		if r.URL != nil && r.URL.RawQuery != "" {
			q := r.URL.Query()
			for _, param := range []string{"ticket", "ws_ticket", "launch_ticket"} {
				for _, val := range q[param] {
					if verifySignedCredentialWithPolicy(val, gatewayID, hmacSecrets, edKeys, now, policy) {
						return true
					}
				}
			}
		}
		for _, hdr := range []string{"X-Octogee-Wake-Ticket", "X-Gateway-Ticket"} {
			if val := strings.TrimSpace(r.Header.Get(hdr)); val != "" {
				if verifySignedCredentialWithPolicy(val, gatewayID, hmacSecrets, edKeys, now, policy) {
					return true
				}
			}
		}

		return false
	}
}

func parsePositiveEnvInt(getenv func(string) string, key string, fallback int) int {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// NewSleepWakeCoordinatorFromEnv constructs a SleepWakeCoordinator from
// environment variables, or returns nil when SLEEP_WAKE_CONTROLLER_URL is unset.
func NewSleepWakeCoordinatorFromEnv(
	getenv func(string) string,
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
	logFn, warnFn, infoFn LogFunc,
) *SleepWakeCoordinator {
	controllerURL := strings.TrimSpace(getenv("SLEEP_WAKE_CONTROLLER_URL"))
	if controllerURL == "" {
		return nil
	}

	var allowedCIDRs []netip.Prefix
	if rawCIDRs := strings.TrimSpace(getenv("ALLOWED_GATEWAY_ORIGIN_CIDRS")); rawCIDRs != "" {
		parsed, err := ParseAllowedCIDRs(rawCIDRs)
		if err != nil {
			if warnFn != nil {
				warnFn("[gateway-router] invalid ALLOWED_GATEWAY_ORIGIN_CIDRS; dynamic wake origins will be rejected", map[string]any{
					"error": err.Error(),
				})
			}
		} else {
			allowedCIDRs = parsed
		}
	}

	hmacSecrets := parseHMACSecrets(getenv("SLEEP_WAKE_AUTH_HMAC_SECRETS"))
	if len(hmacSecrets) == 0 {
		hmacSecrets = parseHMACSecrets(getenv("SLEEP_WAKE_AUTH_HMAC_SECRET"))
	}

	var edKeys []ed25519.PublicKey
	rawEd := strings.TrimSpace(getenv("SLEEP_WAKE_AUTH_ED25519_PUBLIC_KEYS"))
	if rawEd == "" {
		rawEd = strings.TrimSpace(getenv("SLEEP_WAKE_AUTH_ED25519_PUBLIC_KEY"))
	}
	if rawEd != "" {
		parsedKeys, err := parseEd25519PublicKeys(rawEd)
		if err != nil {
			if warnFn != nil {
				warnFn("[gateway-router] invalid SLEEP_WAKE_AUTH_ED25519_PUBLIC_KEY", map[string]any{
					"error": err.Error(),
				})
			}
		} else {
			edKeys = parsedKeys
		}
	}

	ticketVerifyURL := strings.TrimSpace(getenv("SLEEP_WAKE_TICKET_VERIFY_URL"))
	if len(hmacSecrets) == 0 && len(edKeys) == 0 && ticketVerifyURL == "" && warnFn != nil {
		warnFn("[gateway-router] sleep-wake enabled without wake auth keys; all sleeping gateway wake attempts will fail closed with 401", nil)
	}

	wakeTimeoutMs := parsePositiveEnvInt(getenv, "SLEEP_WAKE_TIMEOUT_MS", DefaultWakeTimeoutMs)
	if wakeTimeoutMs > MaxWakeTimeoutMs {
		wakeTimeoutMs = MaxWakeTimeoutMs
	}
	flushMs := parsePositiveEnvInt(getenv, "SLEEP_WAKE_ACTIVITY_FLUSH_INTERVAL_MS", int(DefaultActivityFlushInterval/time.Millisecond))
	ticketVerifyTimeoutMs := parsePositiveEnvInt(getenv, "SLEEP_WAKE_TICKET_VERIFY_TIMEOUT_MS", int(DefaultTicketVerifyTimeout/time.Millisecond))
	ticketCacheTTLMs := parsePositiveEnvInt(getenv, "SLEEP_WAKE_TICKET_CACHE_TTL_MS", int(DefaultTicketCacheTTL/time.Millisecond))

	return NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:            controllerURL,
		TicketVerifyURL:          ticketVerifyURL,
		TicketVerifyTimeout:      time.Duration(ticketVerifyTimeoutMs) * time.Millisecond,
		TicketCacheTTL:           time.Duration(ticketCacheTTLMs) * time.Millisecond,
		SATokenFile:              strings.TrimSpace(getenv("SLEEP_WAKE_SA_TOKEN_FILE")),
		AllowedOriginCIDRs:       allowedCIDRs,
		AuthConfig:               WakeAuthConfig{HMACSecrets: hmacSecrets, Ed25519PublicKeys: edKeys},
		WakeTimeout:              time.Duration(wakeTimeoutMs) * time.Millisecond,
		ActivityFlushInterval:    time.Duration(flushMs) * time.Millisecond,
		MaxGlobalHoldWaiters:     parsePositiveEnvInt(getenv, "SLEEP_WAKE_MAX_GLOBAL_HOLD_WAITERS", DefaultMaxGlobalHoldWaiters),
		MaxPerGatewayHoldWaiters: parsePositiveEnvInt(getenv, "SLEEP_WAKE_MAX_PER_GATEWAY_HOLD_WAITERS", DefaultMaxPerGatewayHoldWaiters),
		MaxPerIPHoldWaiters:      parsePositiveEnvInt(getenv, "SLEEP_WAKE_MAX_PER_IP_HOLD_WAITERS", DefaultMaxPerIPHoldWaiters),
		DialContext:              dialContext,
		Log:                      logFn,
		Warn:                     warnFn,
		Info:                     infoFn,
	})
}

// NewSleepWakeCoordinator initializes a SleepWakeCoordinator without starting
// background loops until Start is called.
func NewSleepWakeCoordinator(opts SleepWakeOptions) *SleepWakeCoordinator {
	controllerURL := strings.TrimRight(strings.TrimSpace(opts.ControllerURL), "/")
	ticketVerifyURL := strings.TrimSpace(opts.TicketVerifyURL)
	ticketVerifyTimeout := opts.TicketVerifyTimeout
	if ticketVerifyTimeout <= 0 {
		ticketVerifyTimeout = DefaultTicketVerifyTimeout
	}
	ticketCacheTTL := opts.TicketCacheTTL
	if ticketCacheTTL <= 0 {
		ticketCacheTTL = DefaultTicketCacheTTL
	}
	ticketCacheMax := opts.TicketCacheMaxEntries
	if ticketCacheMax <= 0 {
		ticketCacheMax = DefaultTicketCacheMaxEntries
	}

	tokenProvider := opts.TokenProvider
	if tokenProvider == nil && opts.SATokenFile != "" {
		tokenFile := opts.SATokenFile
		tokenProvider = func() (string, error) {
			data, err := os.ReadFile(tokenFile)
			if err != nil {
				return "", fmt.Errorf("read SA token file: %w", err)
			}
			tok := strings.TrimSpace(string(data))
			if tok == "" {
				return "", errors.New("SA token file is empty")
			}
			return tok, nil
		}
	}

	authenticator := opts.Authenticator
	if authenticator == nil {
		authenticator = NewSignedWakeAuthenticator(opts.AuthConfig)
	}

	wakeTimeout := opts.WakeTimeout
	if wakeTimeout <= 0 {
		wakeTimeout = time.Duration(DefaultWakeTimeoutMs) * time.Millisecond
	}
	if wakeTimeout > time.Duration(MaxWakeTimeoutMs)*time.Millisecond {
		wakeTimeout = time.Duration(MaxWakeTimeoutMs) * time.Millisecond
	}

	flushInterval := opts.ActivityFlushInterval
	if flushInterval <= 0 {
		flushInterval = DefaultActivityFlushInterval
	}

	maxBatch := opts.MaxActivityBatchSize
	if maxBatch <= 0 || maxBatch > MaxActivityBatchSize {
		maxBatch = MaxActivityBatchSize
	}

	maxGlobal := opts.MaxGlobalHoldWaiters
	if maxGlobal <= 0 {
		maxGlobal = DefaultMaxGlobalHoldWaiters
	}
	maxPerGW := opts.MaxPerGatewayHoldWaiters
	if maxPerGW <= 0 {
		maxPerGW = DefaultMaxPerGatewayHoldWaiters
	}
	maxPerIP := opts.MaxPerIPHoldWaiters
	if maxPerIP <= 0 {
		maxPerIP = DefaultMaxPerIPHoldWaiters
	}
	retryAfter := opts.HoldRetryAfterSeconds
	if retryAfter <= 0 {
		retryAfter = DefaultHoldRetryAfterSeconds
	}

	sseInit := opts.SSEInitialBackoff
	if sseInit <= 0 {
		sseInit = DefaultSSEInitialBackoff
	}
	sseMax := opts.SSEMaxBackoff
	if sseMax <= 0 {
		sseMax = DefaultSSEMaxBackoff
	}
	if sseMax < sseInit {
		sseMax = sseInit
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	warnFn := opts.Warn
	if warnFn == nil {
		warnFn = logFn
	}
	infoFn := opts.Info
	if infoFn == nil {
		infoFn = func(string, map[string]any) {}
	}

	var ownTransport *http.Transport
	httpClient := opts.HTTPClient
	sseHTTPClient := opts.SSEHTTPClient
	if httpClient == nil || sseHTTPClient == nil {
		baseDial := opts.DialContext
		if baseDial == nil {
			baseDial = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		}
		ownTransport = &http.Transport{
			DialContext:         baseDial,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     60 * time.Second,
		}
		if httpClient == nil {
			httpClient = &http.Client{
				Transport: ownTransport,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
		}
		if sseHTTPClient == nil {
			sseHTTPClient = &http.Client{
				Transport: ownTransport,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
		}
	}

	ticketHTTPClient := &http.Client{
		Transport: httpClient.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	cidrs := make([]netip.Prefix, len(opts.AllowedOriginCIDRs))
	for i, p := range opts.AllowedOriginCIDRs {
		cidrs[i] = p.Masked()
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &SleepWakeCoordinator{
		controllerURL:            controllerURL,
		ticketVerifyURL:          ticketVerifyURL,
		ticketVerifyTimeout:      ticketVerifyTimeout,
		ticketCacheTTL:           ticketCacheTTL,
		ticketCacheMaxEntries:    ticketCacheMax,
		tokenProvider:            tokenProvider,
		allowedOriginCIDRs:       cidrs,
		authenticator:            authenticator,
		wakeTimeout:              wakeTimeout,
		activityFlushInterval:    flushInterval,
		maxActivityBatchSize:     maxBatch,
		maxGlobalHoldWaiters:     maxGlobal,
		maxPerGatewayHoldWaiters: maxPerGW,
		maxPerIPHoldWaiters:      maxPerIP,
		holdRetryAfterSeconds:    retryAfter,
		sseInitialBackoff:        sseInit,
		sseMaxBackoff:            sseMax,
		httpClient:               httpClient,
		ticketHTTPClient:         ticketHTTPClient,
		sseHTTPClient:            sseHTTPClient,
		ownTransport:             ownTransport,
		now:                      nowFn,
		log:                      logFn,
		warn:                     warnFn,
		info:                     infoFn,
		ticketCache:              make(map[[sha256.Size]byte]time.Time),
		perGatewayWaiters:        make(map[string]int),
		perIPWaiters:             make(map[string]int),
		inFlight:                 make(map[string]*wakeFlight),
		activity:                 make(map[string]*gatewayActivity),
		ctx:                      ctx,
		cancel:                   cancel,
	}
	empty := make(map[string]SleepSummary)
	c.states.Store(&empty)
	return c
}

// Start launches the background SSE state-sync client and periodic activity
// flusher. It is safe to call Start at most once (subsequent calls are no-ops).
func (c *SleepWakeCoordinator) Start(parentCtx context.Context) {
	if c == nil || c.controllerURL == "" {
		return
	}
	c.startOnce.Do(func() {
		if parentCtx != nil {
			go func() {
				select {
				case <-parentCtx.Done():
					c.cancel()
				case <-c.ctx.Done():
				}
			}()
		}
		c.wg.Add(2)
		go func() {
			defer c.wg.Done()
			c.runSSELoop()
		}()
		go func() {
			defer c.wg.Done()
			c.runActivityFlushLoop()
		}()
	})
}

// Close cancels background goroutines, waits for them to exit, and closes idle
// HTTP connections.
func (c *SleepWakeCoordinator) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.cancel()
		c.wg.Wait()
		if c.ownTransport != nil {
			c.ownTransport.CloseIdleConnections()
		}
	})
}

// Lookup performs a lock-free read of the current sleep summary for gatewayID.
func (c *SleepWakeCoordinator) Lookup(gatewayID string) (SleepSummary, bool) {
	if c == nil {
		return SleepSummary{}, false
	}
	m := c.states.Load()
	if m == nil {
		return SleepSummary{}, false
	}
	s, ok := (*m)[gatewayID]
	return s, ok
}

// AuthenticateWake evaluates the configured fail-closed wake authenticator,
// falling back to remote opaque ticket verification when SLEEP_WAKE_TICKET_VERIFY_URL
// is configured and the request carries an opaque launch/WS ticket.
func (c *SleepWakeCoordinator) AuthenticateWake(r *http.Request, gatewayID string) bool {
	if c == nil || r == nil || gatewayID == "" {
		return false
	}
	if c.authenticator != nil && c.authenticator(r, gatewayID) {
		return true
	}
	if c.ticketVerifyURL == "" {
		return false
	}
	for _, ticket := range extractOpaqueTicketCandidates(r, gatewayID) {
		if c.verifyOpaqueTicket(r.Context(), gatewayID, ticket) {
			return true
		}
	}
	return false
}

func (c *SleepWakeCoordinator) lookupVerifiedTicket(key [sha256.Size]byte, now time.Time) bool {
	c.ticketCacheMu.Lock()
	defer c.ticketCacheMu.Unlock()
	exp, ok := c.ticketCache[key]
	if !ok {
		return false
	}
	if !exp.After(now) {
		delete(c.ticketCache, key)
		return false
	}
	return true
}

func (c *SleepWakeCoordinator) cacheVerifiedTicket(key [sha256.Size]byte, now time.Time) {
	c.ticketCacheMu.Lock()
	defer c.ticketCacheMu.Unlock()
	if _, exists := c.ticketCache[key]; !exists {
		if len(c.ticketCache) >= c.ticketCacheMaxEntries || len(c.ticketCacheOrder) >= c.ticketCacheMaxEntries*2 {
			for k, exp := range c.ticketCache {
				if !exp.After(now) {
					delete(c.ticketCache, k)
				}
			}
			compacted := c.ticketCacheOrder[:0]
			for _, k := range c.ticketCacheOrder {
				if _, stillPresent := c.ticketCache[k]; stillPresent {
					compacted = append(compacted, k)
				}
			}
			c.ticketCacheOrder = compacted
			for len(c.ticketCache) >= c.ticketCacheMaxEntries && len(c.ticketCacheOrder) > 0 {
				oldest := c.ticketCacheOrder[0]
				c.ticketCacheOrder = c.ticketCacheOrder[1:]
				delete(c.ticketCache, oldest)
			}
		}
		c.ticketCacheOrder = append(c.ticketCacheOrder, key)
	}
	c.ticketCache[key] = now.Add(c.ticketCacheTTL)
}

type opaqueTicketVerifyRequest struct {
	GatewayID string `json:"gatewayId"`
	Ticket    string `json:"ticket"`
}

type opaqueTicketVerifyResponse struct {
	Valid bool `json:"valid"`
}

func (c *SleepWakeCoordinator) verifyOpaqueTicket(reqCtx context.Context, gatewayID, ticket string) bool {
	now := c.now()
	cacheKey := sha256.Sum256([]byte(gatewayID + "\x00" + ticket))
	if c.lookupVerifiedTicket(cacheKey, now) {
		return true
	}

	bodyBytes, err := json.Marshal(opaqueTicketVerifyRequest{
		GatewayID: gatewayID,
		Ticket:    ticket,
	})
	if err != nil {
		return false
	}

	baseCtx := reqCtx
	if baseCtx == nil {
		baseCtx = c.ctx
	}
	ctx, cancel := context.WithTimeout(baseCtx, c.ticketVerifyTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ticketVerifyURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if err := c.applyAuthHeader(req); err != nil {
		c.warn("[gateway-router] opaque ticket verification failed to load SA token", map[string]any{
			"gatewayId": gatewayID,
			"error":     err.Error(),
		})
		return false
	}

	resp, err := c.ticketHTTPClient.Do(req)
	if err != nil {
		c.warn("[gateway-router] opaque ticket verification request failed", map[string]any{
			"gatewayId": gatewayID,
			"error":     err.Error(),
		})
		return false
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		return false
	}

	var parsed opaqueTicketVerifyResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil || !parsed.Valid {
		return false
	}

	c.cacheVerifiedTicket(cacheKey, c.now())
	return true
}

// ValidateOrigin checks that rawOrigin is a bare http(s)://ip[:port] URL whose
// literal IP falls within ALLOWED_GATEWAY_ORIGIN_CIDRS.
func (c *SleepWakeCoordinator) ValidateOrigin(rawOrigin string) error {
	if len(c.allowedOriginCIDRs) == 0 {
		return ErrOriginNotAllowed
	}
	u, err := url.Parse(rawOrigin)
	if err != nil {
		return ErrOriginNotAllowed
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" {
		return ErrOriginNotAllowed
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ErrOriginNotAllowed
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return ErrOriginNotAllowed
		}
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil || addr.Zone() != "" {
		return ErrOriginNotAllowed
	}
	addr = addr.Unmap()
	for _, prefix := range c.allowedOriginCIDRs {
		if prefix.Contains(addr) {
			return nil
		}
	}
	return ErrOriginNotAllowed
}

func (c *SleepWakeCoordinator) replaceStates(next map[string]SleepSummary) {
	c.stateWriteMu.Lock()
	c.states.Store(&next)
	c.stateWriteMu.Unlock()
}

func (c *SleepWakeCoordinator) clearStates() {
	empty := make(map[string]SleepSummary)
	c.replaceStates(empty)
}

func (c *SleepWakeCoordinator) upsertState(summary SleepSummary) {
	if summary.GatewayID == "" {
		return
	}
	c.stateWriteMu.Lock()
	cur := c.states.Load()
	if cur != nil {
		if existing, ok := (*cur)[summary.GatewayID]; ok && summary.SleepEpoch < existing.SleepEpoch {
			c.stateWriteMu.Unlock()
			return
		}
	}
	var next map[string]SleepSummary
	if cur != nil {
		next = maps.Clone(*cur)
	} else {
		next = make(map[string]SleepSummary, 1)
	}
	next[summary.GatewayID] = summary
	c.states.Store(&next)
	c.stateWriteMu.Unlock()
}

func (c *SleepWakeCoordinator) removeState(gatewayID string) {
	if gatewayID == "" {
		return
	}
	c.stateWriteMu.Lock()
	cur := c.states.Load()
	if cur == nil {
		c.stateWriteMu.Unlock()
		return
	}
	if _, ok := (*cur)[gatewayID]; !ok {
		c.stateWriteMu.Unlock()
		return
	}
	next := maps.Clone(*cur)
	delete(next, gatewayID)
	c.states.Store(&next)
	c.stateWriteMu.Unlock()

	c.activityMu.Lock()
	if entry := c.activity[gatewayID]; entry != nil && entry.activeConnections <= 0 && !entry.dirty && entry.inFlightFlushes == 0 {
		delete(c.activity, gatewayID)
	}
	c.activityMu.Unlock()
}

func (c *SleepWakeCoordinator) applyAuthHeader(req *http.Request) error {
	if c.tokenProvider == nil {
		return nil
	}
	tok, err := c.tokenProvider()
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return nil
}

// --- SSE Sleep-State Client ---

type sseSnapshotPayload struct {
	Cursor   string         `json:"cursor"`
	Gateways []SleepSummary `json:"gateways"`
}

type sseRemovePayload struct {
	GatewayID string `json:"gatewayId"`
}

func (c *SleepWakeCoordinator) runSSELoop() {
	backoff := c.sseInitialBackoff
	var lastEventID string

	for {
		if c.ctx.Err() != nil {
			return
		}
		receivedEvent, nextID, retryAfter, err := c.consumeSSEStream(lastEventID)
		lastEventID = nextID
		if c.ctx.Err() != nil {
			return
		}
		if receivedEvent {
			backoff = c.sseInitialBackoff
		}
		wait := backoff
		if retryAfter > wait {
			wait = retryAfter
		}
		if err != nil {
			c.warn("[gateway-router] sleep-state SSE disconnected; reconnecting", map[string]any{
				"error":     err.Error(),
				"backoffMs": wait.Milliseconds(),
			})
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if !receivedEvent {
			backoff *= 2
			if backoff > c.sseMaxBackoff {
				backoff = c.sseMaxBackoff
			}
		}
	}
}

func parseRetryAfterHeader(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

func (c *SleepWakeCoordinator) consumeSSEStream(lastEventID string) (receivedEvent bool, nextEventID string, retryAfter time.Duration, err error) {
	nextEventID = lastEventID
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, c.controllerURL+"/internal/sleep/events", nil)
	if err != nil {
		return false, nextEventID, 0, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	if err := c.applyAuthHeader(req); err != nil {
		return false, nextEventID, 0, err
	}

	resp, err := c.sseHTTPClient.Do(req)
	if err != nil {
		return false, nextEventID, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		ra := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, nextEventID, ra, fmt.Errorf("unexpected SSE HTTP status %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxSSEEventBytes)
	var (
		eventType string
		eventID   string
		hasID     bool
		dataLines []string
		dataBytes int
	)

	dispatch := func() {
		if eventType == "" && len(dataLines) == 0 {
			eventID = ""
			hasID = false
			dataBytes = 0
			return
		}
		data := strings.Join(dataLines, "\n")
		ev := eventType
		if ev == "" {
			ev = "message"
		}
		if hasID {
			nextEventID = eventID
		}
		switch ev {
		case "snapshot":
			var snap sseSnapshotPayload
			if err := json.Unmarshal([]byte(data), &snap); err == nil {
				next := make(map[string]SleepSummary, len(snap.Gateways))
				for _, gw := range snap.Gateways {
					if gw.GatewayID != "" {
						next[gw.GatewayID] = gw
					}
				}
				c.replaceStates(next)
				if snap.Cursor != "" {
					nextEventID = snap.Cursor
				}
				receivedEvent = true
			} else {
				c.warn("[gateway-router] malformed sleep snapshot SSE event", map[string]any{"error": err.Error()})
			}
		case "update":
			var summary SleepSummary
			if err := json.Unmarshal([]byte(data), &summary); err == nil && summary.GatewayID != "" {
				c.upsertState(summary)
				receivedEvent = true
			} else if err != nil {
				c.warn("[gateway-router] malformed sleep update SSE event", map[string]any{"error": err.Error()})
			}
		case "remove":
			var rem sseRemovePayload
			if err := json.Unmarshal([]byte(data), &rem); err == nil && rem.GatewayID != "" {
				c.removeState(rem.GatewayID)
				receivedEvent = true
			} else if err != nil {
				c.warn("[gateway-router] malformed sleep remove SSE event", map[string]any{"error": err.Error()})
			}
		case "resync":
			c.clearStates()
			nextEventID = ""
			receivedEvent = true
		}

		eventType = ""
		eventID = ""
		hasID = false
		dataLines = dataLines[:0]
		dataBytes = 0
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			dispatch()
			continue
		}
		if strings.HasPrefix(line, ":") {
			// SSE comment / keepalive (: keepalive)
			continue
		}
		field, val, hasColon := strings.Cut(line, ":")
		if hasColon && strings.HasPrefix(val, " ") {
			val = val[1:]
		}
		switch field {
		case "event":
			eventType = val
		case "data":
			dataBytes += len(val) + 1
			if dataBytes > maxSSEEventBytes {
				return receivedEvent, nextEventID, 0, errors.New("SSE event payload exceeded maximum size")
			}
			dataLines = append(dataLines, val)
		case "id":
			if !strings.ContainsRune(val, '\x00') {
				eventID = val
				hasID = true
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return receivedEvent, nextEventID, 0, scanErr
	}
	if eventType != "" || len(dataLines) > 0 {
		dispatch()
	}
	return receivedEvent, nextEventID, 0, io.EOF
}

// --- Single-Flight Hold-and-Wake & Bounded Concurrency ---

func (c *SleepWakeCoordinator) acquireHoldSlot(gatewayID, clientIP string) bool {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()

	if c.globalHoldWaiters >= c.maxGlobalHoldWaiters {
		return false
	}
	if c.perGatewayWaiters[gatewayID] >= c.maxPerGatewayHoldWaiters {
		return false
	}
	if clientIP != "" && c.perIPWaiters[clientIP] >= c.maxPerIPHoldWaiters {
		return false
	}
	c.globalHoldWaiters++
	c.perGatewayWaiters[gatewayID]++
	if clientIP != "" {
		c.perIPWaiters[clientIP]++
	}
	return true
}

func (c *SleepWakeCoordinator) releaseHoldSlot(gatewayID, clientIP string) {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()

	if c.globalHoldWaiters > 0 {
		c.globalHoldWaiters--
	}
	if n := c.perGatewayWaiters[gatewayID]; n <= 1 {
		delete(c.perGatewayWaiters, gatewayID)
	} else {
		c.perGatewayWaiters[gatewayID] = n - 1
	}
	if clientIP != "" {
		if n := c.perIPWaiters[clientIP]; n <= 1 {
			delete(c.perIPWaiters, clientIP)
		} else {
			c.perIPWaiters[clientIP] = n - 1
		}
	}
}

// WaitAwake single-flights a wake RPC for gatewayID while enforcing global and
// per-gateway concurrency bounds and respecting ctx cancellation.
func (c *SleepWakeCoordinator) WaitAwake(ctx context.Context, gatewayID, reason string) (WakeResult, error) {
	return c.WaitAwakeWithIP(ctx, gatewayID, reason, "")
}

// WaitAwakeWithIP single-flights a wake RPC for gatewayID while enforcing
// global, per-gateway, and per-IP concurrency bounds and respecting ctx
// cancellation cleanly without leaking goroutines.
func (c *SleepWakeCoordinator) WaitAwakeWithIP(ctx context.Context, gatewayID, reason, clientIP string) (WakeResult, error) {
	if err := ctx.Err(); err != nil {
		return WakeResult{}, err
	}
	if !c.acquireHoldSlot(gatewayID, clientIP) {
		return WakeResult{}, ErrHoldQueueFull
	}
	defer c.releaseHoldSlot(gatewayID, clientIP)

	c.flightMu.Lock()
	f := c.inFlight[gatewayID]
	if f == nil {
		// Add small network headroom beyond server wake timeout so fleet-controller
		// can return a structured 504 wake_timeout before the client aborts.
		flightCtx, flightCancel := context.WithTimeout(c.ctx, c.wakeTimeout+2*time.Second)
		f = &wakeFlight{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  flightCancel,
		}
		c.inFlight[gatewayID] = f
		c.flightMu.Unlock()

		go func() {
			defer flightCancel()
			res, err := c.executeWake(flightCtx, gatewayID, reason)
			c.flightMu.Lock()
			f.result = res
			f.err = err
			if c.inFlight[gatewayID] == f {
				delete(c.inFlight, gatewayID)
			}
			close(f.done)
			c.flightMu.Unlock()
		}()
	} else {
		f.waiters++
		c.flightMu.Unlock()
	}

	select {
	case <-f.done:
		c.flightMu.Lock()
		f.waiters--
		c.flightMu.Unlock()
		return f.result, f.err
	case <-ctx.Done():
		c.flightMu.Lock()
		f.waiters--
		if f.waiters == 0 {
			if c.inFlight[gatewayID] == f {
				delete(c.inFlight, gatewayID)
			}
			f.cancel()
		}
		c.flightMu.Unlock()
		return WakeResult{}, ctx.Err()
	}
}

type wakeRequestBody struct {
	Reason    string `json:"reason"`
	TimeoutMs int    `json:"timeoutMs"`
	Async     bool   `json:"async"`
}

type wakeErrorPayload struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func (c *SleepWakeCoordinator) executeWake(ctx context.Context, gatewayID, reason string) (WakeResult, error) {
	if reason == "" {
		reason = "http"
	}
	bodyBytes, err := json.Marshal(wakeRequestBody{
		Reason:    reason,
		TimeoutMs: int(c.wakeTimeout / time.Millisecond),
		Async:     false,
	})
	if err != nil {
		return WakeResult{}, err
	}

	endpoint := c.controllerURL + "/internal/sleep/" + url.PathEscape(gatewayID) + "/wake"

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return WakeResult{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		if err := c.applyAuthHeader(req); err != nil {
			return WakeResult{}, err
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return WakeResult{}, err
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if readErr != nil {
			return WakeResult{}, readErr
		}

		if resp.StatusCode == http.StatusServiceUnavailable &&
			strings.EqualFold(resp.Header.Get("X-Octogee-Leader-Required"), "true") &&
			attempt < 2 {
			delay := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
			if delay <= 0 {
				delay = 250 * time.Millisecond
			}
			if delay > 2*time.Second {
				delay = 2 * time.Second
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return WakeResult{}, ctx.Err()
			case <-timer.C:
				continue
			}
		}

		if resp.StatusCode != http.StatusOK {
			var errPayload wakeErrorPayload
			_ = json.Unmarshal(respBody, &errPayload)
			msg := errPayload.Error
			if msg == "" {
				msg = http.StatusText(resp.StatusCode)
			}
			return WakeResult{}, &WakeHTTPError{
				StatusCode: resp.StatusCode,
				Code:       errPayload.Code,
				Message:    msg,
				RetryAfter: resp.Header.Get("Retry-After"),
			}
		}

		var res WakeResult
		if err := json.Unmarshal(respBody, &res); err != nil {
			return WakeResult{}, fmt.Errorf("decode wake response: %w", err)
		}
		if res.Origin != "" {
			if err := c.ValidateOrigin(res.Origin); err != nil {
				c.warn("[gateway-router] rejected woken gateway origin outside allowed CIDRs", map[string]any{
					"gatewayId": gatewayID,
					"origin":    res.Origin,
				})
				return WakeResult{}, ErrOriginNotAllowed
			}
		}

		if res.GatewayID == "" {
			res.GatewayID = gatewayID
		}
		if res.SleepState == "" {
			res.SleepState = SleepStateAwake
		}
		c.upsertState(SleepSummary{
			GatewayID:         res.GatewayID,
			SleepState:        res.SleepState,
			SleepEpoch:        res.SleepEpoch,
			WakeMode:          res.WakeMode,
			Origin:            res.Origin,
			LastStateChangeAt: c.now().UnixMilli(),
		})
		return res, nil
	}

	return WakeResult{}, &WakeHTTPError{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "leader_unavailable",
		Message:    "sleep controller leader unavailable",
		RetryAfter: "1",
	}
}

// --- Active Connection & Byte-Transfer Activity Tracker ---

func (c *SleepWakeCoordinator) recordActivityLocked(gatewayID string, nowMs int64) *gatewayActivity {
	entry := c.activity[gatewayID]
	if entry == nil {
		entry = &gatewayActivity{}
		c.activity[gatewayID] = entry
	}
	if nowMs > entry.lastActivityMs {
		entry.lastActivityMs = nowMs
	}
	entry.dirty = true
	return entry
}

// RecordActivity records an activity timestamp for gatewayID.
func (c *SleepWakeCoordinator) RecordActivity(gatewayID string) {
	if c == nil || gatewayID == "" {
		return
	}
	c.activityMu.Lock()
	c.recordActivityLocked(gatewayID, c.now().UnixMilli())
	c.activityMu.Unlock()
}

// TrackConnection increments the active connection counter for gatewayID across
// the full lifetime of a WebSocket session and returns an idempotent release fn.
func (c *SleepWakeCoordinator) TrackConnection(gatewayID string) func() {
	if c == nil || gatewayID == "" {
		return func() {}
	}
	c.activityMu.Lock()
	entry := c.recordActivityLocked(gatewayID, c.now().UnixMilli())
	entry.activeConnections++
	c.activityMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.activityMu.Lock()
			relMs := c.now().UnixMilli()
			if relMs > entry.lastActivityMs {
				entry.lastActivityMs = relMs
			}
			entry.dirty = true
			entry.activeConnections--
			c.activityMu.Unlock()
		})
	}
}

// ActiveConnections returns the current active WebSocket connection count for gatewayID.
func (c *SleepWakeCoordinator) ActiveConnections(gatewayID string) int64 {
	if c == nil || gatewayID == "" {
		return 0
	}
	c.activityMu.RLock()
	var count int64
	if entry := c.activity[gatewayID]; entry != nil {
		count = entry.activeConnections
	}
	c.activityMu.RUnlock()
	return count
}

type activityTrackingReader struct {
	r         io.Reader
	gatewayID string
	tracker   *SleepWakeCoordinator
}

func (a *activityTrackingReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 && a.tracker != nil {
		a.tracker.RecordActivity(a.gatewayID)
	}
	return n, err
}

func (c *SleepWakeCoordinator) runActivityFlushLoop() {
	ticker := time.NewTicker(c.activityFlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			flushCtx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
			if err := c.FlushActivity(flushCtx); err != nil && c.ctx.Err() == nil {
				c.warn("[gateway-router] sleep activity heartbeat flush failed", map[string]any{
					"error": err.Error(),
				})
			}
			cancel()
		}
	}
}

type activityBatchRequest struct {
	Gateways map[string]int64 `json:"gateways"`
}

// FlushActivity flushes all dirty or actively-connected gateway timestamps in
// chunks of at most MaxActivityBatchSize (500) to POST /internal/sleep/activity.
func (c *SleepWakeCoordinator) FlushActivity(ctx context.Context) error {
	if c == nil || c.controllerURL == "" {
		return nil
	}
	type pendingEntry struct {
		gatewayID string
		tsMs      int64
		entry     *gatewayActivity
	}

	c.activityMu.Lock()
	nowMs := c.now().UnixMilli()
	pending := make([]pendingEntry, 0, len(c.activity))
	for gwID, entry := range c.activity {
		if entry.activeConnections > 0 {
			if nowMs > entry.lastActivityMs {
				entry.lastActivityMs = nowMs
			}
			entry.dirty = true
		}
		if entry.dirty {
			entry.dirty = false
			if entry.lastActivityMs > 0 {
				entry.inFlightFlushes++
				pending = append(pending, pendingEntry{
					gatewayID: gwID,
					tsMs:      entry.lastActivityMs,
					entry:     entry,
				})
			}
		}
	}
	c.activityMu.Unlock()

	if len(pending) == 0 {
		return nil
	}

	var firstErr error
	for start := 0; start < len(pending); start += c.maxActivityBatchSize {
		end := start + c.maxActivityBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		chunk := pending[start:end]
		payload := activityBatchRequest{
			Gateways: make(map[string]int64, len(chunk)),
		}
		for _, item := range chunk {
			payload.Gateways[item.gatewayID] = item.tsMs
		}
		if err := c.postActivityBatch(ctx, payload); err != nil {
			// Restore dirty flags under activityMu and release the in-flight pin
			// so failed chunks retry on the next tick without being evicted.
			c.activityMu.Lock()
			for _, item := range chunk {
				item.entry.inFlightFlushes--
				item.entry.dirty = true
				if c.activity[item.gatewayID] == nil {
					c.activity[item.gatewayID] = item.entry
				}
			}
			c.activityMu.Unlock()
			if firstErr == nil {
				firstErr = err
			}
		} else {
			c.activityMu.Lock()
			for _, item := range chunk {
				item.entry.inFlightFlushes--
				cur := c.activity[item.gatewayID]
				if cur == item.entry && cur.activeConnections <= 0 && !cur.dirty && cur.inFlightFlushes == 0 {
					delete(c.activity, item.gatewayID)
				}
			}
			c.activityMu.Unlock()
		}
	}
	return firstErr
}

func (c *SleepWakeCoordinator) postActivityBatch(ctx context.Context, payload activityBatchRequest) error {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.controllerURL+"/internal/sleep/activity", bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := c.applyAuthHeader(req); err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("activity flush HTTP %d", resp.StatusCode)
	}
	return nil
}

// --- Router Integration Helpers ---

func clientIPFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	addr := strings.TrimSpace(r.RemoteAddr)
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func isOpenClawLaunchPath(target GatewaySurfaceTarget) bool {
	pathPart := target.Path
	if q := strings.IndexByte(pathPart, '?'); q >= 0 {
		pathPart = pathPart[:q]
	}
	prefix := "/api/g/" + target.GatewayID
	tail, ok := strings.CutPrefix(pathPart, prefix)
	if !ok {
		return false
	}
	if unescaped, err := url.PathUnescape(tail); err == nil {
		tail = unescaped
	}
	return tail == "/openclaw/launch" || strings.HasPrefix(tail, "/openclaw/launch/")
}

// isSafeWakeRetryRequest enforces Section 2.5.4: a single wake-and-retry on
// 502 / connection-refused is allowed ONLY for zero-body idempotent requests
// (GET / HEAD / OPTIONS with Content-Length == 0 and no body, NEVER
// /openclaw/launch/*).
func isSafeWakeRetryRequest(r *http.Request, target GatewaySurfaceTarget) bool {
	if r == nil {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		return false
	}
	if r.ContentLength != 0 {
		return false
	}
	if len(r.TransferEncoding) > 0 || strings.TrimSpace(r.Header.Get("Transfer-Encoding")) != "" {
		return false
	}
	if r.Body != nil && r.Body != http.NoBody {
		return false
	}
	if isOpenClawLaunchPath(target) {
		return false
	}
	return true
}

func (rt *Router) writeSleepWakeError(w http.ResponseWriter, r *http.Request, target GatewaySurfaceTarget, err error, isUpgrade bool) {
	status := http.StatusBadGateway
	code := "gateway_unreachable"
	msg := "gateway upstream unavailable"
	retryAfter := ""

	switch {
	case errors.Is(err, ErrWakeAuthRequired):
		status = http.StatusUnauthorized
		code = "wake_auth_required"
		msg = "authentication required to wake sleeping gateway"
	case errors.Is(err, ErrHoldQueueFull):
		status = http.StatusServiceUnavailable
		code = "wake_hold_queue_full"
		msg = "wake hold queue full"
		retryAfter = strconv.Itoa(rt.sleepWake.holdRetryAfterSeconds)
	case errors.Is(err, ErrOriginNotAllowed):
		status = http.StatusBadGateway
		code = "invalid_wake_origin"
		msg = "gateway wake origin rejected"
	default:
		var httpErr *WakeHTTPError
		if errors.As(err, &httpErr) {
			if httpErr.RetryAfter != "" {
				retryAfter = httpErr.RetryAfter
			}
			switch httpErr.StatusCode {
			case http.StatusNotFound:
				status = http.StatusNotFound
				code = "gateway_not_found"
				msg = httpErr.Message
			case http.StatusConflict:
				status = http.StatusConflict
				code = "gateway_not_wakeable"
				msg = httpErr.Message
			case http.StatusTooManyRequests:
				status = http.StatusTooManyRequests
				code = "wake_rate_limited"
				msg = httpErr.Message
				if retryAfter == "" {
					retryAfter = strconv.Itoa(rt.sleepWake.holdRetryAfterSeconds)
				}
			case http.StatusServiceUnavailable:
				status = http.StatusServiceUnavailable
				code = "wake_unavailable"
				msg = httpErr.Message
				if retryAfter == "" {
					retryAfter = "1"
				}
			case http.StatusGatewayTimeout:
				status = http.StatusGatewayTimeout
				code = "wake_timeout"
				msg = httpErr.Message
			default:
				status = http.StatusBadGateway
				code = "wake_failed"
				msg = httpErr.Message
			}
		}
	}

	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	if isUpgrade {
		// Pre-hijack WebSocket rejection: write a clean HTTP status without hijacking.
		w.Header().Set("Connection", "close")
		writeJSON(w, status, struct {
			Error     string `json:"error"`
			Code      string `json:"code"`
			GatewayID string `json:"gatewayId"`
		}{
			Error:     msg,
			Code:      code,
			GatewayID: target.GatewayID,
		})
		return
	}
	rt.writeCORSHeaders(w, r)
	writeJSON(w, status, struct {
		Error     string `json:"error"`
		Code      string `json:"code"`
		GatewayID string `json:"gatewayId"`
		Surface   string `json:"surface"`
	}{
		Error:     msg,
		Code:      code,
		GatewayID: target.GatewayID,
		Surface:   target.Surface,
	})
}

// prepareGatewayTarget enforces auth-before-wake, single-flight wake holding,
// and CIDR validation for woken/SSE origins BEFORE RoundTrip (HTTP) or
// rc.Hijack (WS). It returns the updated target, whether a wake was performed,
// and whether request processing may proceed.
func (rt *Router) prepareGatewayTarget(w http.ResponseWriter, r *http.Request, target GatewaySurfaceTarget, reason string, isUpgrade bool) (GatewaySurfaceTarget, bool, bool) {
	if rt.sleepWake == nil {
		return target, false, true
	}

	summary, known := rt.sleepWake.Lookup(target.GatewayID)
	if !known {
		return target, false, true
	}

	if isSleepingOrTransitioning(summary.SleepState) {
		if !rt.sleepWake.AuthenticateWake(r, target.GatewayID) {
			rt.writeSleepWakeError(w, r, target, ErrWakeAuthRequired, isUpgrade)
			return target, false, false
		}
		wakeRes, err := rt.sleepWake.WaitAwakeWithIP(r.Context(), target.GatewayID, reason, clientIPFromRequest(r))
		if err != nil {
			if r.Context().Err() != nil {
				return target, false, false
			}
			rt.writeSleepWakeError(w, r, target, err, isUpgrade)
			return target, false, false
		}
		if wakeRes.Origin != "" {
			target.Origin = wakeRes.Origin
		}
		return target, true, true
	}

	if summary.SleepState == SleepStateAwake && summary.Origin != "" {
		if err := rt.sleepWake.ValidateOrigin(summary.Origin); err != nil {
			rt.sleepWake.warn("[gateway-router] rejected SSE gateway origin outside allowed CIDRs", map[string]any{
				"gatewayId": target.GatewayID,
				"origin":    summary.Origin,
			})
			rt.writeSleepWakeError(w, r, target, ErrOriginNotAllowed, isUpgrade)
			return target, false, false
		}
		target.Origin = summary.Origin
	}
	return target, false, true
}
