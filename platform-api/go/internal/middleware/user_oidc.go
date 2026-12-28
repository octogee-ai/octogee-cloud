package middleware

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	defaultGoogleIdentityToolkitRevocationURL = "https://identitytoolkit.googleapis.com/v1/accounts:lookup"
	googleSecureTokenIssuerPrefix             = "https://securetoken.google.com/"
	defaultRevocationCacheTTL                 = 15 * time.Second
	defaultRevocationCacheEntries             = 10000
	defaultRevocationUpstreamTimeout          = 10 * time.Second
	gceMetadataAccessTokenURL                 = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
)

var errUserCredential = errors.New("invalid user identity")
var ErrIdentityService = errors.New("identity verification unavailable")

// RevocationStatus describes whether a subject's previously issued tokens are revoked.
type RevocationStatus struct {
	Disabled   bool  `json:"disabled"`
	ValidSince int64 `json:"validSince"`
}

// RevocationChecker checks whether a verified OIDC token or subject has been revoked.
type RevocationChecker interface {
	Check(ctx context.Context, rawToken string, subject string) (RevocationStatus, error)
}

// RevocationCheckerFunc adapts a function to the RevocationChecker interface.
type RevocationCheckerFunc func(ctx context.Context, rawToken string, subject string) (RevocationStatus, error)

func (f RevocationCheckerFunc) Check(ctx context.Context, rawToken string, subject string) (RevocationStatus, error) {
	return f(ctx, rawToken, subject)
}

// BearerTokenSource produces a bearer token for authenticated revocation lookups.
type BearerTokenSource func(ctx context.Context) (string, error)

// CachedRevocationOptions configures CachedRevocationChecker.
type CachedRevocationOptions struct {
	TTL        time.Duration
	MaxEntries int
	Now        func() time.Time
}

type cachedRevocationEntry struct {
	status    RevocationStatus
	seq       uint64
	expiresAt time.Time
}

type inflightRevocation struct {
	done      chan struct{}
	seq       uint64
	startedAt time.Time
	status    RevocationStatus
	err       error
}

// CachedRevocationChecker caches revocation statuses per subject with bounded
// TTL, FIFO eviction, per-subject in-flight coalescing, and monotonic ordering
// so slower pre-revocation lookups cannot overwrite newer cached state.
type CachedRevocationChecker struct {
	inner      RevocationChecker
	ttl        time.Duration
	maxEntries int
	now        func() time.Time

	mu       sync.Mutex
	seq      uint64
	entries  map[string]cachedRevocationEntry
	order    []string
	inflight map[string]*inflightRevocation
}

func NewCachedRevocationChecker(inner RevocationChecker, opts CachedRevocationOptions) *CachedRevocationChecker {
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultRevocationCacheTTL
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultRevocationCacheEntries
	}
	return &CachedRevocationChecker{
		inner:      inner,
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        opts.Now,
		entries:    make(map[string]cachedRevocationEntry),
		inflight:   make(map[string]*inflightRevocation),
	}
}

func (c *CachedRevocationChecker) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *CachedRevocationChecker) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *CachedRevocationChecker) Check(ctx context.Context, rawToken, subject string) (RevocationStatus, error) {
	if c.inner == nil {
		return RevocationStatus{}, nil
	}
	now := c.clock()
	tokenSum := sha256.Sum256([]byte(rawToken))
	inflightKey := subject + "\x00" + hex.EncodeToString(tokenSum[:])

	c.mu.Lock()
	if cached, ok := c.entries[subject]; ok && cached.expiresAt.After(now) {
		c.mu.Unlock()
		return cached.status, nil
	}
	if active, ok := c.inflight[inflightKey]; ok && active.startedAt.Add(c.ttl).After(now) {
		c.mu.Unlock()
		select {
		case <-active.done:
			return active.status, active.err
		case <-ctx.Done():
			return RevocationStatus{}, fmt.Errorf("%w: %v", ErrIdentityService, ctx.Err())
		}
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return RevocationStatus{}, fmt.Errorf("%w: %v", ErrIdentityService, err)
	}
	if c.inflight == nil {
		c.inflight = make(map[string]*inflightRevocation)
	}
	c.seq++
	call := &inflightRevocation{
		done:      make(chan struct{}),
		seq:       c.seq,
		startedAt: now,
	}
	c.inflight[inflightKey] = call
	c.mu.Unlock()

	go func() {
		upstreamCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRevocationUpstreamTimeout)
		defer cancel()
		status, err := c.inner.Check(upstreamCtx, rawToken, subject)

		c.mu.Lock()
		if c.inflight[inflightKey] == call {
			delete(c.inflight, inflightKey)
		}
		if err == nil {
			if c.entries == nil {
				c.entries = make(map[string]cachedRevocationEntry)
			}
			finishedAt := c.clock()
			prev, exists := c.entries[subject]
			if exists && prev.seq > call.seq {
				if prev.expiresAt.After(finishedAt) {
					status = prev.status
				}
			} else {
				if !exists {
					c.order = append(c.order, subject)
				}
				c.entries[subject] = cachedRevocationEntry{
					status:    status,
					seq:       call.seq,
					expiresAt: finishedAt.Add(c.ttl),
				}
				for len(c.entries) > c.maxEntries && len(c.order) > 0 {
					oldest := c.order[0]
					c.order[0] = ""
					c.order = c.order[1:]
					delete(c.entries, oldest)
				}
				if cap(c.order) > c.maxEntries*2 && len(c.order) <= c.maxEntries {
					compacted := make([]string, len(c.order))
					copy(compacted, c.order)
					c.order = compacted
				}
			}
		}
		call.status = status
		call.err = err
		close(call.done)
		c.mu.Unlock()
	}()

	select {
	case <-call.done:
		return call.status, call.err
	case <-ctx.Done():
		return RevocationStatus{}, fmt.Errorf("%w: %v", ErrIdentityService, ctx.Err())
	}
}

func validateHTTPSURL(raw, fieldName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", errors.New("invalid " + fieldName)
	}
	return trimmed, nil
}

func defaultIdentityHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func parseFlexibleUnixSeconds(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, err
		}
		if strings.TrimSpace(s) == "" {
			return 0, nil
		}
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// HTTPRevocationChecker performs generic JSON revocation checks against an HTTPS endpoint.
// Request JSON: {"token": "<rawToken>", "subject": "<subject>"}.
// Response JSON: {"subject": "<optional>", "disabled": <bool>, "validSince": <unixSeconds|string>}.
type HTTPRevocationChecker struct {
	endpoint    string
	client      *http.Client
	tokenSource BearerTokenSource
}

func NewHTTPRevocationChecker(endpoint string, client *http.Client, tokenSource BearerTokenSource) (*HTTPRevocationChecker, error) {
	validated, err := validateHTTPSURL(endpoint, "revocation URL")
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = defaultIdentityHTTPClient()
	}
	return &HTTPRevocationChecker{
		endpoint:    validated,
		client:      client,
		tokenSource: tokenSource,
	}, nil
}

func (h *HTTPRevocationChecker) Check(ctx context.Context, rawToken, subject string) (RevocationStatus, error) {
	payload, _ := json.Marshal(map[string]string{
		"token":   rawToken,
		"subject": subject,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(payload))
	if err != nil {
		return RevocationStatus{}, ErrIdentityService
	}
	req.Header.Set("Content-Type", "application/json")
	if h.tokenSource != nil {
		tok, tErr := h.tokenSource(ctx)
		if tErr != nil {
			return RevocationStatus{}, ErrIdentityService
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return RevocationStatus{}, ErrIdentityService
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
		return RevocationStatus{}, errUserCredential
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RevocationStatus{}, ErrIdentityService
	}
	var out struct {
		Subject    string          `json:"subject"`
		Disabled   *bool           `json:"disabled"`
		ValidSince json.RawMessage `json:"validSince"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil || out.Disabled == nil {
		return RevocationStatus{}, ErrIdentityService
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return RevocationStatus{}, ErrIdentityService
	}
	if out.Subject != "" && out.Subject != subject {
		return RevocationStatus{}, ErrIdentityService
	}
	validSince, err := parseFlexibleUnixSeconds(out.ValidSince)
	if err != nil {
		return RevocationStatus{}, ErrIdentityService
	}
	return RevocationStatus{
		Disabled:   *out.Disabled,
		ValidSince: validSince,
	}, nil
}

// GoogleIdentityToolkitRevocationChecker is an opt-in adapter for the Google
// Identity Toolkit v1 accounts:lookup API.
type GoogleIdentityToolkitRevocationChecker struct {
	projectID    string
	quotaProject string
	endpoint     string
	client       *http.Client
	tokenSource  BearerTokenSource
}

func googleIdentityToolkitProjectURL(projectID string) string {
	return "https://identitytoolkit.googleapis.com/v1/projects/" + url.PathEscape(strings.TrimSpace(projectID)) + "/accounts:lookup"
}

func resolveGoogleIdentityProjectID(issuer string) string {
	if strings.HasPrefix(issuer, googleSecureTokenIssuerPrefix) {
		if projectID := strings.Trim(strings.TrimPrefix(issuer, googleSecureTokenIssuerPrefix), "/"); projectID != "" {
			return projectID
		}
	}
	for _, key := range []string{"USER_OIDC_PROJECT_ID", "FIREBASE_PROJECT_ID", "GOOGLE_CLOUD_PROJECT", "GCP_PROJECT_ID"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

func NewGoogleIdentityToolkitRevocationChecker(endpoint string, client *http.Client, tokenSource BearerTokenSource) (*GoogleIdentityToolkitRevocationChecker, error) {
	return NewGoogleIdentityToolkitRevocationCheckerWithProject("", endpoint, client, tokenSource)
}

func NewGoogleIdentityToolkitRevocationCheckerWithProject(projectID, endpoint string, client *http.Client, tokenSource BearerTokenSource) (*GoogleIdentityToolkitRevocationChecker, error) {
	projectID = strings.TrimSpace(projectID)
	if strings.TrimSpace(endpoint) == "" {
		if projectID != "" {
			endpoint = googleIdentityToolkitProjectURL(projectID)
		} else {
			endpoint = defaultGoogleIdentityToolkitRevocationURL
		}
	}
	validated, err := validateHTTPSURL(endpoint, "Google Identity Toolkit revocation URL")
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = defaultIdentityHTTPClient()
	}
	return &GoogleIdentityToolkitRevocationChecker{
		projectID:   projectID,
		endpoint:    validated,
		client:      client,
		tokenSource: tokenSource,
	}, nil
}

func (g *GoogleIdentityToolkitRevocationChecker) SetQuotaProject(quotaProject string) {
	if g == nil {
		return
	}
	g.quotaProject = strings.TrimSpace(quotaProject)
}

func (g *GoogleIdentityToolkitRevocationChecker) Check(ctx context.Context, rawToken, subject string) (RevocationStatus, error) {
	payload, _ := json.Marshal(map[string]string{"idToken": rawToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, bytes.NewReader(payload))
	if err != nil {
		return RevocationStatus{}, ErrIdentityService
	}
	req.Header.Set("Content-Type", "application/json")
	if g.quotaProject != "" {
		req.Header.Set("X-Goog-User-Project", g.quotaProject)
	}
	if g.tokenSource != nil {
		tok, tErr := g.tokenSource(ctx)
		if tErr != nil {
			return RevocationStatus{}, ErrIdentityService
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return RevocationStatus{}, ErrIdentityService
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
		return RevocationStatus{}, errUserCredential
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RevocationStatus{}, ErrIdentityService
	}
	var out struct {
		Users []struct {
			LocalID    string `json:"localId"`
			Disabled   bool   `json:"disabled"`
			ValidSince string `json:"validSince"`
		} `json:"users"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return RevocationStatus{}, ErrIdentityService
	}
	if len(out.Users) == 0 {
		return RevocationStatus{}, errUserCredential
	}
	u := out.Users[0]
	if u.LocalID != "" && u.LocalID != subject {
		return RevocationStatus{}, ErrIdentityService
	}
	var validSince int64
	if u.ValidSince != "" {
		parsed, pErr := strconv.ParseInt(u.ValidSince, 10, 64)
		if pErr != nil {
			return RevocationStatus{}, ErrIdentityService
		}
		validSince = parsed
	}
	return RevocationStatus{
		Disabled:   u.Disabled,
		ValidSince: validSince,
	}, nil
}

type gceMetadataTokenSource struct {
	client *http.Client
	mu     sync.Mutex
	token  string
	expiry time.Time
}

func (g *gceMetadataTokenSource) Token(ctx context.Context) (string, error) {
	now := time.Now()
	g.mu.Lock()
	if g.token != "" && now.Add(60*time.Second).Before(g.expiry) {
		tok := g.token
		g.mu.Unlock()
		return tok, nil
	}
	g.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gceMetadataAccessTokenURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ErrIdentityService
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.AccessToken == "" {
		return "", ErrIdentityService
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	g.mu.Lock()
	g.token = out.AccessToken
	g.expiry = time.Now().Add(ttl)
	g.mu.Unlock()
	return out.AccessToken, nil
}

// UserVerifierOptions configures NewUserVerifier.
type UserVerifierOptions struct {
	Issuer   string
	Audience string
	JWKSURI  string
	// ChatBaseURL is the chat host that vouches for a session or personal access
	// token. It is consulted only when no OIDC issuer is configured.
	ChatBaseURL       string
	Store             *platformstate.Store
	LookupUser        func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	LookupChatUser    func(ctx context.Context, chatUserID string) (*platformstate.PlatformUserRecord, error)
	HTTPClient        *http.Client
	Clock             func() time.Time
	RevocationChecker RevocationChecker
	QuotaProject      string
	quotaProjectSet   bool
	OnAccountRevoked  func(ctx context.Context, uid string)
}

type userVerifier struct {
	issuer, audience, jwks string
	chat                   string
	db                     *platformstate.Store
	lookupUser             func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	lookupChatUser         func(ctx context.Context, chatUserID string) (*platformstate.PlatformUserRecord, error)
	client                 *http.Client
	now                    func() time.Time
	mu                     sync.Mutex
	keys                   []identityKey
	fetched, expires       time.Time
	revocationChecker      RevocationChecker
	onAccountRevoked       func(ctx context.Context, uid string)
}

func (v *userVerifier) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

type identityKey struct {
	Kid, Alg string
	rsa      *rsa.PublicKey
	ec       *ecdsa.PublicKey
}

type jwk struct{ Kid, Alg, Kty, Use, N, E, Crv, X, Y string }

func jwkNumber(s string) *big.Int {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return new(big.Int)
	}
	return new(big.Int).SetBytes(b)
}

func (k jwk) identityKey() (identityKey, bool) {
	if k.Use != "" && k.Use != "sig" {
		return identityKey{}, false
	}
	switch k.Kty {
	case "RSA":
		n, e := jwkNumber(k.N), jwkNumber(k.E)
		if (k.Alg == "" || k.Alg == "RS256") && n.BitLen() >= 2048 && n.BitLen() <= 8192 && e.BitLen() <= 31 && e.Int64() >= 3 && e.Bit(0) == 1 {
			return identityKey{Kid: k.Kid, Alg: "RS256", rsa: &rsa.PublicKey{N: n, E: int(e.Int64())}}, true
		}
	case "EC":
		x, y := jwkNumber(k.X), jwkNumber(k.Y)
		if (k.Alg == "" || k.Alg == "ES256") && k.Crv == "P-256" && elliptic.P256().IsOnCurve(x, y) {
			return identityKey{Kid: k.Kid, Alg: "ES256", ec: &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}}, true
		}
	}
	return identityKey{}, false
}

func cacheDuration(header string) time.Duration {
	for _, part := range strings.Split(header, ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(part), "max-age="); ok {
			if seconds, err := strconv.Atoi(v); err == nil && seconds >= 0 {
				return time.Duration(min(seconds, 86400)) * time.Second
			}
		}
	}
	return time.Hour
}

func (v *userVerifier) signingKeys(ctx context.Context, alg, kid string) ([]identityKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	selectKeys := func() []identityKey {
		var keys []identityKey
		for _, k := range v.keys {
			if (kid == "" || kid == k.Kid) && k.Alg == alg {
				keys = append(keys, k)
			}
		}
		return keys
	}
	now := v.clock()
	if now.Before(v.expires) {
		cached := selectKeys()
		if len(cached) > 0 || now.Sub(v.fetched) < 30*time.Second {
			return cached, nil
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwks, nil)
	if err != nil {
		return nil, ErrIdentityService
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, ErrIdentityService
	}
	defer resp.Body.Close()
	var body struct{ Keys []jwk }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) != nil {
		return nil, ErrIdentityService
	}
	var keys []identityKey
	for _, candidate := range body.Keys {
		if key, ok := candidate.identityKey(); ok {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, ErrIdentityService
	}
	v.keys = keys
	v.fetched = v.clock()
	v.expires = v.fetched.Add(cacheDuration(resp.Header.Get("Cache-Control")))
	return selectKeys(), nil
}

func matchesAudience(aud any, expected string) bool {
	if s, ok := aud.(string); ok {
		return s == expected
	}
	all, _ := aud.([]any)
	found := false
	for _, a := range all {
		s, ok := a.(string)
		if !ok {
			return false
		}
		found = found || s == expected
	}
	return found
}

func (v *userVerifier) verifyOIDC(ctx context.Context, parts []string) (AuthUser, error) {
	var h struct{ Alg, Kid string }
	header, e1 := base64.RawURLEncoding.DecodeString(parts[0])
	body, e2 := base64.RawURLEncoding.DecodeString(parts[1])
	signature, e3 := base64.RawURLEncoding.DecodeString(parts[2])
	if e1 != nil || e2 != nil || e3 != nil || json.Unmarshal(header, &h) != nil || h.Alg != "RS256" && h.Alg != "ES256" {
		return AuthUser{}, errUserCredential
	}
	keys, err := v.signingKeys(ctx, h.Alg, h.Kid)
	if err != nil {
		return AuthUser{}, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, key := range keys {
		if key.rsa != nil && rsa.VerifyPKCS1v15(key.rsa, crypto.SHA256, sum[:], signature) == nil ||
			key.ec != nil && len(signature) == 64 && ecdsa.Verify(key.ec, sum[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
			verified = true
			break
		}
	}
	var c struct {
		Iss, Sub, Email, Name string
		Exp                   int64
		Iat                   int64
		Nbf                   *int64
		Aud                   any
		EmailVerified         bool   `json:"email_verified"`
		AuthTime              *int64 `json:"auth_time"`
	}
	now := v.clock().Unix()
	if !verified || json.Unmarshal(body, &c) != nil || c.Iss != v.issuer || !matchesAudience(c.Aud, v.audience) || c.Exp <= now || c.Iat > now+300 || c.Nbf != nil && *c.Nbf > now || strings.TrimSpace(c.Sub) == "" || len(c.Sub) > 128 || strings.Contains(c.Sub, "/") {
		return AuthUser{}, errUserCredential
	}
	if v.revocationChecker != nil {
		status, rErr := v.revocationChecker.Check(ctx, strings.Join(parts, "."), c.Sub)
		if rErr != nil {
			return AuthUser{}, rErr
		}
		if status.Disabled {
			if v.onAccountRevoked != nil {
				v.onAccountRevoked(ctx, c.Sub)
			}
			return AuthUser{}, errUserCredential
		}
		if status.ValidSince > 0 {
			if (c.Iat > 0 && c.Iat < status.ValidSince) || (c.AuthTime != nil && *c.AuthTime < status.ValidSince) {
				if v.onAccountRevoked != nil {
					v.onAccountRevoked(ctx, c.Sub)
				}
				return AuthUser{}, errUserCredential
			}
		}
	}
	if !c.EmailVerified {
		c.Email = ""
	}
	return AuthUser{UID: c.Sub, Email: strings.ToLower(strings.TrimSpace(c.Email)), Name: c.Name, AuthTime: c.AuthTime}, nil
}

func (v *userVerifier) verify(ctx context.Context, token string) (AuthUser, error) {
	if token == "" || len(token) > 32768 {
		return AuthUser{}, errUserCredential
	}
	var user AuthUser
	var record *platformstate.PlatformUserRecord
	var err error
	switch {
	case v.jwks != "":
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			return AuthUser{}, errUserCredential
		}
		if user, err = v.verifyOIDC(ctx, parts); err != nil {
			return AuthUser{}, err
		}
		switch {
		case v.lookupUser != nil:
			record, err = v.lookupUser(ctx, user.UID)
		case v.db != nil:
			record, err = v.db.Users.Get(ctx, user.UID)
		default:
			return AuthUser{}, ErrIdentityService
		}
	case v.chat != "":
		var chatUserID string
		if chatUserID, err = v.chatAccount(ctx, token); err != nil {
			return AuthUser{}, err
		}
		switch {
		case v.lookupChatUser != nil:
			record, err = v.lookupChatUser(ctx, chatUserID)
		case v.db != nil:
			record, err = v.db.Users.FindByMattermostUserID(ctx, chatUserID)
		default:
			return AuthUser{}, ErrIdentityService
		}
	default:
		return AuthUser{}, errUserCredential
	}
	if err != nil {
		return AuthUser{}, ErrIdentityService
	}
	if record == nil || record.AccountLifecycle != nil && record.AccountLifecycle.Status != "" && record.AccountLifecycle.Status != "active" {
		if record != nil {
			user.UID = record.UID
		}
		if v.onAccountRevoked != nil && user.UID != "" {
			v.onAccountRevoked(ctx, user.UID)
		}
		return AuthUser{}, errUserCredential
	}
	user.UID = record.UID
	if record.Slug != nil {
		user.WorkspaceSlug = *record.Slug
	}
	user.IsAdmin = record.Role != nil && *record.Role == "admin"
	return user, nil
}

func (v *userVerifier) chatAccount(ctx context.Context, token string) (string, error) {
	if strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", errUserCredential
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.chat+"/api/v4/users/me", nil)
	if err != nil {
		return "", ErrIdentityService
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// Only the configured chat host may vouch for a session, whatever redirect
	// policy the supplied client has.
	client := *v.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", ErrIdentityService
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", errUserCredential
	default:
		return "", ErrIdentityService
	}
	var me struct {
		ID      string
		Deleted int64 `json:"delete_at"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&me) != nil {
		return "", ErrIdentityService
	}
	if me.ID == "" || me.Deleted != 0 {
		return "", errUserCredential
	}
	return me.ID, nil
}

func newUserVerifier(opts UserVerifierOptions) (*userVerifier, error) {
	client := opts.HTTPClient
	if client == nil {
		client = defaultIdentityHTTPClient()
	}
	v := &userVerifier{
		issuer:            strings.TrimSpace(opts.Issuer),
		audience:          strings.TrimSpace(opts.Audience),
		jwks:              strings.TrimSpace(opts.JWKSURI),
		db:                opts.Store,
		lookupUser:        opts.LookupUser,
		lookupChatUser:    opts.LookupChatUser,
		client:            client,
		now:               opts.Clock,
		revocationChecker: opts.RevocationChecker,
		onAccountRevoked:  opts.OnAccountRevoked,
	}
	if v.issuer != "" || v.audience != "" || v.jwks != "" {
		if _, err := validateHTTPSURL(v.jwks, "USER_OIDC_JWKS_URI"); err != nil || v.issuer == "" || v.audience == "" {
			return nil, errors.New("incomplete user OIDC configuration")
		}
	} else {
		v.chat = strings.TrimRight(strings.TrimSpace(opts.ChatBaseURL), "/")
	}
	return v, nil
}

// NewUserVerifier constructs a generic OIDC user TokenVerifier with optional pluggable revocation checking.
func NewUserVerifier(opts UserVerifierOptions) (TokenVerifier, error) {
	v, err := newUserVerifier(opts)
	if err != nil {
		return nil, err
	}
	return v.verify, nil
}

// UserVerifierOption configures optional behavior on UserVerifierFromEnv.
type UserVerifierOption func(*UserVerifierOptions)

// WithOnAccountRevoked registers a callback invoked during in-process OIDC and
// platform-store user verification when a presented token belongs to a disabled,
// revoked, or inactive user account.
func WithOnAccountRevoked(fn func(ctx context.Context, uid string)) UserVerifierOption {
	return func(o *UserVerifierOptions) {
		o.OnAccountRevoked = fn
	}
}

// WithQuotaProject configures an explicit X-Goog-User-Project quota project header
// for Google Identity Toolkit revocation lookups. When empty, the header is omitted
// even if FIREBASE_QUOTA_PROJECT is set in the environment.
func WithQuotaProject(project string) UserVerifierOption {
	return func(o *UserVerifierOptions) {
		o.QuotaProject = strings.TrimSpace(project)
		o.quotaProjectSet = true
	}
}

func newUserVerifierFromEnv(db *platformstate.Store, opts ...UserVerifierOption) (*userVerifier, error) {
	verifierOpts := UserVerifierOptions{
		Store:      db,
		HTTPClient: defaultIdentityHTTPClient(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&verifierOpts)
		}
	}
	if verifierOpts.HTTPClient == nil {
		verifierOpts.HTTPClient = defaultIdentityHTTPClient()
	}
	client := verifierOpts.HTTPClient
	issuer := strings.TrimSpace(os.Getenv("USER_OIDC_ISSUER"))
	var checker RevocationChecker
	if strings.TrimSpace(os.Getenv("USER_OIDC_CHECK_REVOKED")) != "false" {
		provider := strings.ToLower(strings.TrimSpace(os.Getenv("USER_OIDC_REVOCATION_PROVIDER")))
		explicitURL := strings.TrimSpace(os.Getenv("USER_OIDC_REVOCATION_URL"))

		if provider == "" && (explicitURL != "" || strings.HasPrefix(issuer, googleSecureTokenIssuerPrefix)) {
			provider = "google-identity-toolkit"
		}

		var rawChecker RevocationChecker
		var err error
		switch provider {
		case "":
		case "http":
			if explicitURL == "" {
				return nil, errors.New("USER_OIDC_REVOCATION_URL is required when USER_OIDC_REVOCATION_PROVIDER=http")
			}
			rawChecker, err = NewHTTPRevocationChecker(explicitURL, client, nil)
			if err != nil {
				return nil, errors.New("invalid USER_OIDC_REVOCATION_URL")
			}
		case "google-identity-toolkit":
			if strings.TrimSpace(os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")) != "" && explicitURL == "" {
				return nil, errors.New("FIREBASE_AUTH_EMULATOR_HOST is not supported for Google Identity Toolkit revocation checks (set USER_OIDC_CHECK_REVOKED=false or an explicit HTTPS USER_OIDC_REVOCATION_URL)")
			}
			projectID := resolveGoogleIdentityProjectID(issuer)
			var tokenSrc BearerTokenSource
			if explicitURL == "" || explicitURL == defaultGoogleIdentityToolkitRevocationURL || (projectID != "" && explicitURL == googleIdentityToolkitProjectURL(projectID)) {
				tokenSrc = (&gceMetadataTokenSource{client: client}).Token
			}
			gitChecker, gitErr := NewGoogleIdentityToolkitRevocationCheckerWithProject(projectID, explicitURL, client, tokenSrc)
			if gitErr != nil {
				return nil, errors.New("invalid USER_OIDC_REVOCATION_URL")
			}
			quotaProject := strings.TrimSpace(verifierOpts.QuotaProject)
			if !verifierOpts.quotaProjectSet && quotaProject == "" {
				quotaProject = strings.TrimSpace(os.Getenv("FIREBASE_QUOTA_PROJECT"))
			}
			if quotaProject != "" {
				gitChecker.SetQuotaProject(quotaProject)
			}
			rawChecker = gitChecker
		default:
			return nil, errors.New("unsupported USER_OIDC_REVOCATION_PROVIDER")
		}

		if rawChecker != nil {
			cacheOpts := CachedRevocationOptions{
				TTL:        defaultRevocationCacheTTL,
				MaxEntries: defaultRevocationCacheEntries,
			}
			if rawTTL := strings.TrimSpace(os.Getenv("USER_OIDC_REVOCATION_CACHE_TTL_MS")); rawTTL != "" {
				if ms, err := strconv.Atoi(rawTTL); err == nil && ms > 0 {
					cacheOpts.TTL = time.Duration(ms) * time.Millisecond
				}
			}
			if rawMax := strings.TrimSpace(os.Getenv("USER_OIDC_REVOCATION_CACHE_MAX_ENTRIES")); rawMax != "" {
				if n, err := strconv.Atoi(rawMax); err == nil && n > 0 {
					cacheOpts.MaxEntries = n
				}
			}
			checker = NewCachedRevocationChecker(rawChecker, cacheOpts)
		}
	}

	verifierOpts.Issuer = issuer
	verifierOpts.Audience = os.Getenv("USER_OIDC_AUDIENCE")
	verifierOpts.JWKSURI = os.Getenv("USER_OIDC_JWKS_URI")
	verifierOpts.ChatBaseURL = os.Getenv("MM_INTERNAL_URL")
	verifierOpts.RevocationChecker = checker
	return newUserVerifier(verifierOpts)
}

func UserVerifierFromEnv(db *platformstate.Store, opts ...UserVerifierOption) (TokenVerifier, error) {
	if remote := DefaultTokenVerifierFromEnv(nil); remote != nil {
		return remote, nil
	}
	v, err := newUserVerifierFromEnv(db, opts...)
	if err != nil {
		return nil, err
	}
	return v.verify, nil
}

func UserIdentityDocument(db *platformstate.Store) UserDocumentLoader {
	return func(ctx context.Context, uid string) (map[string]any, error) {
		rec, err := db.Users.Get(ctx, uid)
		if err != nil || rec == nil {
			return nil, err
		}
		account, err := db.UserAccounts.Get(ctx, uid)
		if err != nil {
			return nil, err
		}
		agents := rec.Agents.AgentIDs
		if agents == nil {
			agents = []string{}
		}
		runtimeProvisioning := map[string]any{"agentIds": agents, "slug": rec.Slug}
		if rec.Gateway != nil {
			runtimeProvisioning["gatewayId"] = rec.Gateway.GatewayID
		}
		out := map[string]any{
			"workspaceId":      rec.WorkspaceID,
			"accountLifecycle": rec.AccountLifecycle,
			"mattermost":       map[string]any{"userId": rec.MattermostUserID},
			"provisioning":     map[string]any{"openclaw": runtimeProvisioning},
		}
		if account != nil {
			out["username"] = account.Name
			out["email"] = account.Email
		}
		return out, nil
	}
}
