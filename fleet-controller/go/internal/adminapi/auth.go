package adminapi

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	DefaultAdminRateLimitMax             = 600
	DefaultAdminRateLimitWindow          = 60 * time.Second
	DefaultJWKSURI                       = "https://www.googleapis.com/oauth2/v3/certs"
	defaultJWKSCacheTTL                  = 300 * time.Second
	defaultJWKSRefreshCooldown           = 30 * time.Second
	builderOwnerRebuildAudience          = "octogee-builder-owner-rebuild"
	DefaultBuilderOwnerOpenShellAudience = "octogee-builder-owner-openshell"
	corsPreflightMaxAgeSeconds           = "3600"
)

var (
	localhostOriginRe = regexp.MustCompile(`^http://localhost:\d+$`)
	cacheControlAgeRe = regexp.MustCompile(`(?i)\bmax-age\s*=\s*(\d+)\b`)
)

type VerifiedIdentity struct {
	OwnerID      string
	Email        string
	Operator     bool
	OperatorOnly bool
}

type IdentityProvider interface {
	Issuers() []string
	VerifyBearer(ctx context.Context, token string) (VerifiedIdentity, error)
}

type IdentityProviderFunc struct {
	IssuerList []string
	Fn         func(ctx context.Context, token string) (VerifiedIdentity, error)
}

func (f IdentityProviderFunc) Issuers() []string { return f.IssuerList }
func (f IdentityProviderFunc) VerifyBearer(ctx context.Context, token string) (VerifiedIdentity, error) {
	return f.Fn(ctx, token)
}

func CombineIdentityProviders(providers ...IdentityProvider) (IdentityProvider, error) {
	if len(providers) == 0 {
		return nil, errors.New("no identity provider is configured")
	}
	byIssuer := map[string]IdentityProvider{}
	var issuers []string
	for _, p := range providers {
		if p == nil {
			continue
		}
		for _, iss := range p.Issuers() {
			if _, exists := byIssuer[iss]; !exists {
				issuers = append(issuers, iss)
			}
			byIssuer[iss] = p
		}
	}
	if len(issuers) == 0 {
		return nil, errors.New("no identity provider is configured")
	}
	return IdentityProviderFunc{
		IssuerList: issuers,
		Fn: func(ctx context.Context, token string) (VerifiedIdentity, error) {
			iss, err := unverifiedJWTIssuer(token)
			if err != nil {
				return VerifiedIdentity{}, err
			}
			p, ok := byIssuer[iss]
			if !ok {
				return VerifiedIdentity{}, errors.New("the bearer's issuer is not trusted")
			}
			return p.VerifyBearer(ctx, token)
		},
	}, nil
}

func IdentityFromEnvironment(env map[string]string, httpClient *http.Client, now func() time.Time) (IdentityProvider, error) {
	var providers []IdentityProvider
	if rawKey := strings.TrimSpace(env["FLEET_OPERATOR_PUBLIC_KEY"]); rawKey != "" {
		pubKey, err := k8sauth.ParseOperatorPublicKey(rawKey)
		if err != nil {
			return nil, err
		}
		aud := k8sauth.OperatorTokenAudienceFromEnvironment(env)
		providers = append(providers, NewOperatorKeyIdentityProvider(pubKey, aud, env, now))
	}

	gClientID := strings.TrimSpace(env["FLEET_GOOGLE_CLIENT_ID"])
	gEmailsRaw := strings.Split(env["FLEET_OPERATOR_EMAILS"], ",")
	var gEmails []string
	for _, email := range gEmailsRaw {
		if trimmed := strings.TrimSpace(email); trimmed != "" {
			gEmails = append(gEmails, strings.ToLower(trimmed))
		}
	}
	if (gClientID == "") != (len(gEmails) == 0) {
		if gClientID == "" {
			return nil, errors.New("FLEET_OPERATOR_EMAILS is set without FLEET_GOOGLE_CLIENT_ID")
		}
		return nil, errors.New("FLEET_GOOGLE_CLIENT_ID is set without FLEET_OPERATOR_EMAILS")
	}
	if gClientID != "" {
		jwksURI := strings.TrimSpace(env["FLEET_GOOGLE_JWKS_URI"])
		if jwksURI == "" {
			jwksURI = DefaultJWKSURI
		}
		p, err := NewGoogleIdentityProvider(gClientID, gEmails, jwksURI, httpClient, now)
		if err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}

	oidcIssuer := strings.TrimSpace(env["FLEET_OIDC_ISSUER"])
	oidcAudience := strings.TrimSpace(env["FLEET_OIDC_AUDIENCE"])
	oidcJWKS := strings.TrimSpace(env["FLEET_OIDC_JWKS_URI"])
	if oidcIssuer != "" || oidcAudience != "" || oidcJWKS != "" {
		if oidcIssuer == "" || oidcAudience == "" || oidcJWKS == "" {
			return nil, errors.New("FLEET_OIDC_ISSUER, FLEET_OIDC_AUDIENCE, and FLEET_OIDC_JWKS_URI must all be set together")
		}
		p, err := NewJWKSOIDCIdentityProvider(JWKSOIDCOptions{
			Issuer:     oidcIssuer,
			Audience:   oidcAudience,
			JWKSURI:    oidcJWKS,
			HTTPClient: httpClient,
			Now:        now,
		})
		if err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	return CombineIdentityProviders(providers...)
}

func NewOperatorKeyIdentityProvider(key ed25519.PublicKey, audience string, env map[string]string, now func() time.Time) IdentityProvider {
	if now == nil {
		now = time.Now
	}
	return IdentityProviderFunc{
		IssuerList: []string{k8sauth.OperatorKeyIssuer},
		Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
			sub, err := k8sauth.VerifyOperatorToken(token, key, now(), k8sauth.VerifyOperatorTokenOptions{
				Audience: audience,
				Env:      env,
			})
			if err != nil {
				return VerifiedIdentity{}, err
			}
			return VerifiedIdentity{
				OwnerID:      "operator:" + sub,
				Email:        "",
				Operator:     true,
				OperatorOnly: true,
			}, nil
		},
	}
}

type JWKSOIDCOptions struct {
	Issuer                string
	Audience              string
	JWKSURI               string
	AcceptedIssuers       []string
	HTTPClient            *http.Client
	Now                   func() time.Time
	ClockSkew             time.Duration
	DefaultCacheTTL       time.Duration
	ForcedRefreshCooldown time.Duration
	MapClaims             func(claims map[string]any) (VerifiedIdentity, error)
}

type cachedJWK struct {
	kid string
	alg string
	key any
}

type cachedJWKS struct {
	byKid     map[string][]cachedJWK
	all       []cachedJWK
	expiresAt time.Time
}

type jwksProvider struct {
	opts      JWKSOIDCOptions
	accepted  map[string]bool
	client    *http.Client
	now       func() time.Time
	ttl       time.Duration
	cooldown  time.Duration
	mu        sync.Mutex
	cache     *cachedJWKS
	lastFetch time.Time
}

func validateJWKSURI(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("invalid JWKS URI: %q", raw)
	}
	if parsed.Scheme == "https" {
		return nil
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return nil
	}
	return fmt.Errorf("JWKS URI must use https (or http for loopback hosts): %q", raw)
}

func NewGoogleIdentityProvider(audience string, operatorEmails []string, jwksURI string, client *http.Client, now func() time.Time) (IdentityProvider, error) {
	operators := map[string]bool{}
	for _, email := range operatorEmails {
		operators[strings.ToLower(strings.TrimSpace(email))] = true
	}
	if jwksURI == "" {
		jwksURI = DefaultJWKSURI
	}
	return NewJWKSOIDCIdentityProvider(JWKSOIDCOptions{
		Issuer:          "https://accounts.google.com",
		AcceptedIssuers: []string{"https://accounts.google.com", "accounts.google.com"},
		Audience:        audience,
		JWKSURI:         jwksURI,
		HTTPClient:      client,
		Now:             now,
		MapClaims: func(claims map[string]any) (VerifiedIdentity, error) {
			email, _ := claims["email"].(string)
			verified, _ := claims["email_verified"].(bool)
			if strings.TrimSpace(email) == "" || !verified {
				return VerifiedIdentity{}, errors.New("the Google token has no verified email")
			}
			lower := strings.ToLower(strings.TrimSpace(email))
			return VerifiedIdentity{
				OwnerID:      lower,
				Email:        lower,
				Operator:     operators[lower],
				OperatorOnly: true,
			}, nil
		},
	})
}

func NewJWKSOIDCIdentityProvider(opts JWKSOIDCOptions) (IdentityProvider, error) {
	opts.Issuer = strings.TrimSpace(opts.Issuer)
	opts.Audience = strings.TrimSpace(opts.Audience)
	opts.JWKSURI = strings.TrimSpace(opts.JWKSURI)
	if opts.Issuer == "" {
		return nil, errors.New("OIDC issuer must be non-empty")
	}
	if opts.Audience == "" {
		return nil, errors.New("OIDC audience must be non-empty")
	}
	if err := validateJWKSURI(opts.JWKSURI); err != nil {
		return nil, err
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DefaultCacheTTL <= 0 {
		opts.DefaultCacheTTL = defaultJWKSCacheTTL
	}
	if opts.ForcedRefreshCooldown <= 0 {
		opts.ForcedRefreshCooldown = defaultJWKSRefreshCooldown
	}
	accepted := map[string]bool{opts.Issuer: true}
	for _, iss := range opts.AcceptedIssuers {
		accepted[iss] = true
	}
	return &jwksProvider{
		opts:     opts,
		accepted: accepted,
		client:   opts.HTTPClient,
		now:      opts.Now,
		ttl:      opts.DefaultCacheTTL,
		cooldown: opts.ForcedRefreshCooldown,
	}, nil
}

func (p *jwksProvider) Issuers() []string {
	out := make([]string, 0, len(p.accepted))
	for iss := range p.accepted {
		out = append(out, iss)
	}
	return out
}

func (p *jwksProvider) VerifyBearer(ctx context.Context, token string) (VerifiedIdentity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return VerifiedIdentity{}, errors.New("the bearer is not a JWT")
	}
	header, err := decodeJWTSegmentMap(parts[0], "header")
	if err != nil {
		return VerifiedIdentity{}, err
	}
	alg, _ := header["alg"].(string)
	if alg != "RS256" && alg != "ES256" {
		return VerifiedIdentity{}, fmt.Errorf("unsupported OIDC signing algorithm: %v", header["alg"])
	}
	kid := ""
	if rawKid, exists := header["kid"]; exists {
		s, ok := rawKid.(string)
		if !ok || s == "" {
			return VerifiedIdentity{}, errors.New("the OIDC token has an invalid kid")
		}
		kid = s
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return VerifiedIdentity{}, errors.New("the OIDC token signature is invalid base64url")
	}
	signingInput := []byte(parts[0] + "." + parts[1])

	jwks, fromCache, err := p.loadJWKS(ctx, false)
	if err != nil {
		return VerifiedIdentity{}, err
	}
	candidates := selectJWKSCandidates(jwks, alg, kid)
	verified := verifySignatureCandidates(alg, signingInput, sig, candidates)
	if !verified && fromCache && (len(candidates) == 0 || kid == "") && p.canForceRefresh() {
		refreshed, _, refreshErr := p.loadJWKS(ctx, true)
		if refreshErr != nil {
			return VerifiedIdentity{}, refreshErr
		}
		candidates = selectJWKSCandidates(refreshed, alg, kid)
		verified = verifySignatureCandidates(alg, signingInput, sig, candidates)
	}
	if len(candidates) == 0 {
		return VerifiedIdentity{}, errors.New("no matching signing key found in JWKS")
	}
	if !verified {
		return VerifiedIdentity{}, errors.New("the OIDC token signature is invalid")
	}

	claims, err := decodeJWTSegmentMap(parts[1], "payload")
	if err != nil {
		return VerifiedIdentity{}, err
	}
	iss, _ := claims["iss"].(string)
	if !p.accepted[iss] {
		return VerifiedIdentity{}, errors.New("the OIDC token has the wrong issuer")
	}
	if !audienceMatchesClaim(claims["aud"], p.opts.Audience) {
		return VerifiedIdentity{}, errors.New("the OIDC token has the wrong audience")
	}
	if err := validateOIDCTimeClaims(claims, p.now(), p.opts.ClockSkew); err != nil {
		return VerifiedIdentity{}, err
	}
	if p.opts.MapClaims != nil {
		return p.opts.MapClaims(claims)
	}
	sub, _ := claims["sub"].(string)
	if strings.TrimSpace(sub) == "" {
		return VerifiedIdentity{}, errors.New("the OIDC token has no subject")
	}
	email := ""
	if rawEmail, ok := claims["email"]; ok {
		emailStr, isStr := rawEmail.(string)
		if !isStr {
			return VerifiedIdentity{}, errors.New("the OIDC token has an invalid email claim")
		}
		if rawVerified, hasVer := claims["email_verified"]; hasVer {
			verBool, isBool := rawVerified.(bool)
			if !isBool {
				return VerifiedIdentity{}, errors.New("the OIDC token has an invalid email_verified claim")
			}
			if verBool && strings.TrimSpace(emailStr) != "" {
				email = strings.ToLower(strings.TrimSpace(emailStr))
			}
		}
	}
	return VerifiedIdentity{OwnerID: sub, Email: email, Operator: false}, nil
}

func (p *jwksProvider) canForceRefresh() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastFetch.IsZero() || p.now().Sub(p.lastFetch) >= p.cooldown
}

func (p *jwksProvider) loadJWKS(ctx context.Context, force bool) (*cachedJWKS, bool, error) {
	p.mu.Lock()
	if !force && p.cache != nil && p.now().Before(p.cache.expiresAt) {
		c := p.cache
		p.mu.Unlock()
		return c, true, nil
	}
	p.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.opts.JWKSURI, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("failed to fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("failed to fetch JWKS (%d)", resp.StatusCode)
	}
	var payload struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("JWKS response is not valid JSON: %w", err)
	}
	if payload.Keys == nil {
		return nil, false, errors.New("JWKS response contains no keys array")
	}

	c := &cachedJWKS{
		byKid: map[string][]cachedJWK{},
	}
	for _, raw := range payload.Keys {
		entry, ok := parseJWKEntry(raw)
		if !ok {
			continue
		}
		c.all = append(c.all, entry)
		if entry.kid != "" {
			c.byKid[entry.kid] = append(c.byKid[entry.kid], entry)
		}
	}
	ttl := parseCacheControlTTL(resp.Header.Get("Cache-Control"), p.ttl)
	fetchedAt := p.now()
	c.expiresAt = fetchedAt.Add(ttl)

	p.mu.Lock()
	p.cache = c
	p.lastFetch = fetchedAt
	p.mu.Unlock()
	return c, false, nil
}

func parseCacheControlTTL(header string, fallback time.Duration) time.Duration {
	if header == "" {
		return fallback
	}
	lower := strings.ToLower(header)
	if strings.Contains(lower, "no-store") || strings.Contains(lower, "no-cache") {
		return 0
	}
	match := cacheControlAgeRe.FindStringSubmatch(header)
	if len(match) != 2 {
		return fallback
	}
	sec, err := strconv.Atoi(match[1])
	if err != nil || sec < 0 {
		return fallback
	}
	return time.Duration(sec) * time.Second
}

func parseJWKEntry(raw map[string]any) (cachedJWK, bool) {
	if use, ok := raw["use"].(string); ok && use != "sig" {
		return cachedJWK{}, false
	}
	kty, _ := raw["kty"].(string)
	kid, _ := raw["kid"].(string)
	alg, _ := raw["alg"].(string)
	switch kty {
	case "RSA":
		nStr, _ := raw["n"].(string)
		eStr, _ := raw["e"].(string)
		nBytes, errN := base64.RawURLEncoding.DecodeString(nStr)
		eBytes, errE := base64.RawURLEncoding.DecodeString(eStr)
		if errN != nil || errE != nil || len(nBytes) == 0 || len(eBytes) == 0 {
			return cachedJWK{}, false
		}
		n := new(big.Int).SetBytes(nBytes)
		e := int(new(big.Int).SetBytes(eBytes).Int64())
		if e <= 1 {
			return cachedJWK{}, false
		}
		return cachedJWK{kid: kid, alg: alg, key: &rsa.PublicKey{N: n, E: e}}, true
	case "EC":
		crv, _ := raw["crv"].(string)
		if crv != "P-256" {
			return cachedJWK{}, false
		}
		xStr, _ := raw["x"].(string)
		yStr, _ := raw["y"].(string)
		xBytes, errX := base64.RawURLEncoding.DecodeString(xStr)
		yBytes, errY := base64.RawURLEncoding.DecodeString(yStr)
		if errX != nil || errY != nil || len(xBytes) == 0 || len(yBytes) == 0 {
			return cachedJWK{}, false
		}
		return cachedJWK{
			kid: kid,
			alg: alg,
			key: &ecdsa.PublicKey{
				Curve: elliptic.P256(),
				X:     new(big.Int).SetBytes(xBytes),
				Y:     new(big.Int).SetBytes(yBytes),
			},
		}, true
	default:
		return cachedJWK{}, false
	}
}

func selectJWKSCandidates(jwks *cachedJWKS, alg, kid string) []cachedJWK {
	pool := jwks.all
	if kid != "" {
		pool = jwks.byKid[kid]
	}
	var out []cachedJWK
	for _, entry := range pool {
		if entry.alg != "" && entry.alg != alg {
			continue
		}
		switch alg {
		case "RS256":
			if _, ok := entry.key.(*rsa.PublicKey); ok {
				out = append(out, entry)
			}
		case "ES256":
			if _, ok := entry.key.(*ecdsa.PublicKey); ok {
				out = append(out, entry)
			}
		}
	}
	return out
}

func verifySignatureCandidates(alg string, signingInput, sig []byte, candidates []cachedJWK) bool {
	digest := sha256.Sum256(signingInput)
	for _, entry := range candidates {
		switch alg {
		case "RS256":
			if pub, ok := entry.key.(*rsa.PublicKey); ok {
				if rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig) == nil {
					return true
				}
			}
		case "ES256":
			if pub, ok := entry.key.(*ecdsa.PublicKey); ok && len(sig) == 64 {
				r := new(big.Int).SetBytes(sig[:32])
				s := new(big.Int).SetBytes(sig[32:])
				if ecdsa.Verify(pub, digest[:], r, s) {
					return true
				}
			}
		}
	}
	return false
}

func unverifiedJWTIssuer(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 || parts[1] == "" {
		return "", errors.New("the bearer is not a JWT")
	}
	claims, err := decodeJWTSegmentMap(parts[1], "payload")
	if err != nil {
		return "", err
	}
	iss, _ := claims["iss"].(string)
	if iss == "" {
		return "", errors.New("the bearer names no issuer")
	}
	return iss, nil
}

func decodeJWTSegmentMap(segment, label string) (map[string]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return nil, fmt.Errorf("the OIDC token %s is not valid base64url", label)
	}
	var obj map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, fmt.Errorf("the OIDC token %s is not valid JSON", label)
	}
	return obj, nil
}

func audienceMatchesClaim(claim any, expected string) bool {
	switch v := claim.(type) {
	case string:
		return v == expected
	case []any:
		found := false
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return false
			}
			if s == expected {
				found = true
			}
		}
		return found
	default:
		return false
	}
}

func claimUnixSeconds(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func validateOIDCTimeClaims(claims map[string]any, now time.Time, skew time.Duration) error {
	expSec, ok := claimUnixSeconds(claims["exp"])
	if !ok {
		return errors.New("the OIDC token has no expiration")
	}
	nowMs := float64(now.UnixMilli())
	skewMs := float64(skew.Milliseconds())
	if expSec*1000 <= nowMs-skewMs {
		return errors.New("the OIDC token has expired")
	}
	if rawNbf, exists := claims["nbf"]; exists {
		nbfSec, ok := claimUnixSeconds(rawNbf)
		if !ok {
			return errors.New("the OIDC token has an invalid nbf claim")
		}
		if nbfSec*1000 > nowMs+skewMs {
			return errors.New("the OIDC token is not yet valid")
		}
	}
	return nil
}

func ParsePublicAppOrigins(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(fields) == 0 {
		return nil, errors.New("PUBLIC_APP_ORIGINS must list at least one https origin or http://localhost origin")
	}
	seen := map[string]bool{}
	var origins []string
	for _, entry := range fields {
		parsed, err := url.Parse(entry)
		if err != nil {
			return nil, fmt.Errorf("PUBLIC_APP_ORIGINS entry is not a URL: %q", entry)
		}
		allowedProto := parsed.Scheme == "https" || (parsed.Scheme == "http" && parsed.Hostname() == "localhost")
		origin := parsed.Scheme + "://" + parsed.Host
		if !allowedProto || origin != entry {
			return nil, fmt.Errorf("PUBLIC_APP_ORIGINS entry must be a bare https origin or http://localhost origin: %q", entry)
		}
		if !seen[origin] {
			seen[origin] = true
			origins = append(origins, origin)
		}
	}
	return origins, nil
}

func CORSMiddleware(allowedOrigins []string, allowLocal bool, next http.Handler) http.Handler {
	originSet := map[string]bool{}
	for _, o := range allowedOrigins {
		originSet[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && (originSet[origin] || (allowLocal && localhostOriginRe.MatchString(origin))) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Internal-Service-Key, Idempotency-Key, X-Firebase-AppCheck")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Max-Age", corsPreflightMaxAgeSeconds)
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type rateWindowEntry struct {
	count   int
	resetAt time.Time
}

type RateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	limit   int
	now     func() time.Time
	buckets map[string]*rateWindowEntry
}

func NewRateLimiter(limit int, window time.Duration, now func() time.Time) *RateLimiter {
	if limit <= 0 {
		limit = DefaultAdminRateLimitMax
	}
	if window <= 0 {
		window = DefaultAdminRateLimitWindow
	}
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{
		window:  window,
		limit:   limit,
		now:     now,
		buckets: map[string]*rateWindowEntry{},
	}
}

func (rl *RateLimiter) Take(key string) (allowed bool, remaining int, resetAt time.Time) {
	now := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if len(rl.buckets) > 4096 {
		for k, entry := range rl.buckets {
			if !now.Before(entry.resetAt) {
				delete(rl.buckets, k)
			}
		}
	}
	entry, ok := rl.buckets[key]
	if !ok || !now.Before(entry.resetAt) {
		entry = &rateWindowEntry{count: 0, resetAt: now.Add(rl.window)}
		rl.buckets[key] = entry
	}
	entry.count++
	rem := rl.limit - entry.count
	if rem < 0 {
		rem = 0
	}
	return entry.count <= rl.limit, rem, entry.resetAt
}

func (rl *RateLimiter) Refund(key string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if entry, ok := rl.buckets[key]; ok && entry.count > 0 {
		entry.count--
	}
}

const trustedProxyHops = 2

func RequestClientIP(r *http.Request) string {
	if fwd := strings.Join(r.Header.Values("X-Forwarded-For"), ","); strings.TrimSpace(fwd) != "" {
		parts := strings.Split(fwd, ",")
		if ip := strings.TrimSpace(parts[max(len(parts)-trustedProxyHops, 0)]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

type actorContextKey struct{}

type ActorInfo struct {
	verifiedBearer bool
	UID            string
	Email          string
	IsAdmin        bool
}

func ActorFromRequest(r *http.Request) (ActorInfo, bool) {
	v, ok := r.Context().Value(actorContextKey{}).(ActorInfo)
	return v, ok
}

func WithActor(ctx context.Context, actor ActorInfo) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

type AuthMiddlewareDeps struct {
	Identity           IdentityProvider
	InternalServiceKey string
	Store              *platformstate.Store
	UserLookup         UserAuthReader
	Log                func(string)
}

type UserAuthReader interface {
	GetUserRecord(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
}

type StoreUserAuthReader struct {
	Store *platformstate.Store
}

func (s StoreUserAuthReader) GetUserRecord(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return s.Store.Users.Get(ctx, uid)
}

func AccountAllowsInteractiveAccess(rec *platformstate.PlatformUserRecord) bool {
	if rec == nil || rec.AccountLifecycle == nil {
		return true
	}
	return rec.AccountLifecycle.Status == "" || rec.AccountLifecycle.Status == "active"
}

func NewRequireAdminMiddleware(deps AuthMiddlewareDeps, preAuthLimiter, actorLimiter *RateLimiter) func(http.Handler) http.Handler {
	logFn := deps.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	lookup := deps.UserLookup
	if lookup == nil && deps.Store != nil {
		lookup = StoreUserAuthReader{Store: deps.Store}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := RequestClientIP(r)
			if preAuthLimiter != nil {
				allowed, _, _ := preAuthLimiter.Take(ip)
				if !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{
						"error":   "rate_limit_exceeded",
						"message": "Too many admin requests; retry later",
					})
					return
				}
			}

			if deps.InternalServiceKey != "" {
				if provided := r.Header.Get("X-Internal-Service-Key"); provided != "" &&
					subtle.ConstantTimeCompare([]byte(provided), []byte(deps.InternalServiceKey)) == 1 {
					if preAuthLimiter != nil {
						preAuthLimiter.Refund(ip)
					}
					actor := ActorInfo{UID: "internal-service", IsAdmin: true}
					if actorLimiter != nil {
						if allowed, _, _ := actorLimiter.Take(actor.UID); !allowed {
							writeJSON(w, http.StatusTooManyRequests, map[string]any{
								"error":   "rate_limit_exceeded",
								"message": "Too many admin requests; retry later",
							})
							return
						}
					}
					next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
					return
				}
			}

			authHeader := r.Header.Get("Authorization")
			if !strings.HasPrefix(authHeader, "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthenticated"})
				return
			}
			if deps.Identity == nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid token"})
				return
			}
			ident, err := deps.Identity.VerifyBearer(r.Context(), strings.TrimSpace(authHeader[7:]))
			if err != nil {
				logFn(fmt.Sprintf("[admin-auth] verify failed: %s", err.Error()))
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid token"})
				return
			}

			actor := ActorInfo{UID: ident.OwnerID, Email: ident.Email, IsAdmin: ident.Operator, verifiedBearer: true}
			if !ident.Operator {
				if ident.OperatorOnly || lookup == nil {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required"})
					return
				}
				rec, err := lookup.GetUserRecord(r.Context(), ident.OwnerID)
				if err != nil {
					logFn(fmt.Sprintf("[admin-auth] role lookup failed uid=%s: %s", ident.OwnerID, err.Error()))
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal_error", "message": err.Error()})
					return
				}
				if rec == nil || !AccountAllowsInteractiveAccess(rec) {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "Account suspended"})
					return
				}
				if rec.Role == nil || *rec.Role != "admin" {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required"})
					return
				}
				actor.IsAdmin = true
			}

			if preAuthLimiter != nil {
				preAuthLimiter.Refund(ip)
			}
			if actorLimiter != nil {
				if allowed, _, _ := actorLimiter.Take(actor.UID); !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{
						"error":   "rate_limit_exceeded",
						"message": "Too many admin requests; retry later",
					})
					return
				}
			}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
}

func NewBuilderOwnerProductReview(namespace string, reviewer *k8sauth.KubernetesTokenReviewer) func(ctx context.Context, token string) (bool, error) {
	return func(ctx context.Context, token string) (bool, error) {
		if reviewer == nil {
			return false, errors.New("builder owner product reviewer unavailable")
		}
		res, err := reviewer.Review(ctx, token, k8sauth.ReviewOptions{})
		if err != nil {
			return false, err
		}
		hasAud := false
		for _, aud := range res.Audiences {
			if aud == builderOwnerRebuildAudience {
				hasAud = true
				break
			}
		}
		return res.Authenticated && hasAud && res.Namespace == namespace && res.SAName == "octogee-product-api", nil
	}
}

func NewRequireBuilderOwnerRebuild(identity IdentityProvider, review func(ctx context.Context, token string) (bool, error), ipLimiter, uidLimiter *RateLimiter, logFn func(string)) func(http.Handler) http.Handler {
	if logFn == nil {
		logFn = func(string) {}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ipLimiter != nil {
				if allowed, _, _ := ipLimiter.Take(RequestClientIP(r)); !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limit_exceeded"})
					return
				}
			}
			product := r.Header.Get("X-Octogee-Owner-Rebuild-Service")
			owner := r.Header.Get("Authorization")
			if product == "" || len(product) > 8192 || !strings.HasPrefix(owner, "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Owner and Product credentials are required"})
				return
			}
			trusted, err := review(r.Context(), product)
			if err != nil {
				logFn("[builder-owner-rebuild] Product identity review unavailable")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Owner rebuild authorization unavailable"})
				return
			}
			if !trusted {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Product authority is required"})
				return
			}
			if identity == nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid owner credential"})
				return
			}
			ident, err := identity.VerifyBearer(r.Context(), strings.TrimSpace(owner[7:]))
			if err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid owner credential"})
				return
			}
			if ident.OperatorOnly || ident.Operator || ident.OwnerID == "" || strings.Contains(ident.OwnerID, "/") {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "A customer owner identity is required"})
				return
			}
			if uidLimiter != nil {
				if allowed, _, _ := uidLimiter.Take(ident.OwnerID); !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limit_exceeded"})
					return
				}
			}
			actor := ActorInfo{UID: ident.OwnerID, Email: ident.Email, IsAdmin: false}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
}

func NewBuilderOwnerOpenShellReview(namespace, audience string, reviewer *k8sauth.KubernetesTokenReviewer) func(ctx context.Context, token string) (bool, error) {
	if strings.TrimSpace(audience) == "" {
		audience = DefaultBuilderOwnerOpenShellAudience
	}
	return func(ctx context.Context, token string) (bool, error) {
		if reviewer == nil {
			return false, errors.New("builder owner openshell product reviewer unavailable")
		}
		res, err := reviewer.Review(ctx, token, k8sauth.ReviewOptions{})
		if err != nil {
			return false, err
		}
		hasAud := false
		for _, aud := range res.Audiences {
			if aud == audience {
				hasAud = true
				break
			}
		}
		return res.Authenticated && hasAud && res.Namespace == namespace && res.SAName == "octogee-product-api", nil
	}
}

func NewRequireBuilderOwnerOpenShellService(review func(ctx context.Context, token string) (bool, error), ipLimiter *RateLimiter, logFn func(string)) func(http.Handler) http.Handler {
	if logFn == nil {
		logFn = func(string) {}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ipLimiter != nil {
				if allowed, _, _ := ipLimiter.Take(RequestClientIP(r)); !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limit_exceeded"})
					return
				}
			}
			product := r.Header.Get("X-Octogee-Owner-OpenShell-Service")
			if product == "" || len(product) > 8192 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Product service credential is required"})
				return
			}
			trusted, err := review(r.Context(), product)
			if err != nil {
				logFn("[builder-owner-openshell] Product identity review unavailable")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Owner openshell authorization unavailable"})
				return
			}
			if !trusted {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Product authority is required"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func NewRequireBuilderOwnerOpenShell(identity IdentityProvider, review func(ctx context.Context, token string) (bool, error), ipLimiter, uidLimiter *RateLimiter, logFn func(string)) func(http.Handler) http.Handler {
	if logFn == nil {
		logFn = func(string) {}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ipLimiter != nil {
				if allowed, _, _ := ipLimiter.Take(RequestClientIP(r)); !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limit_exceeded"})
					return
				}
			}
			product := r.Header.Get("X-Octogee-Owner-OpenShell-Service")
			owner := r.Header.Get("Authorization")
			if product == "" || len(product) > 8192 || !strings.HasPrefix(owner, "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Owner and Product credentials are required"})
				return
			}
			trusted, err := review(r.Context(), product)
			if err != nil {
				logFn("[builder-owner-openshell] Product identity review unavailable")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Owner openshell authorization unavailable"})
				return
			}
			if !trusted {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Product authority is required"})
				return
			}
			if identity == nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid owner credential"})
				return
			}
			ident, err := identity.VerifyBearer(r.Context(), strings.TrimSpace(owner[7:]))
			if err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid owner credential"})
				return
			}
			if ident.OperatorOnly || ident.Operator || ident.OwnerID == "" || strings.Contains(ident.OwnerID, "/") {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "A customer owner identity is required"})
				return
			}
			if uidLimiter != nil {
				if allowed, _, _ := uidLimiter.Take(ident.OwnerID); !allowed {
					writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limit_exceeded"})
					return
				}
			}
			actor := ActorInfo{UID: ident.OwnerID, Email: ident.Email, IsAdmin: false}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
}

func envMapFromOS() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			out[entry[:idx]] = entry[idx+1:]
		}
	}
	return out
}
