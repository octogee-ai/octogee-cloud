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
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	firebaseIssuerPrefix          = "https://securetoken.google.com/"
	defaultFirebaseRevocationURL  = "https://identitytoolkit.googleapis.com/v1/accounts:lookup"
	defaultRevocationCacheTTL     = 15 * time.Second
	defaultRevocationCacheEntries = 10000
	gceMetadataAccessTokenURL     = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
)

var errUserCredential = errors.New("invalid user identity")
var ErrIdentityService = errors.New("identity verification unavailable")

type revocationState struct {
	disabled   bool
	validSince int64
	expiresAt  time.Time
}

type userVerifier struct {
	issuer, audience, jwks, mm string
	db                         *platformstate.Store
	client                     *http.Client
	now                        func() time.Time
	mu                         sync.Mutex
	keys                       []identityKey
	fetched, expires           time.Time

	revocationURL        string
	revocationTTL        time.Duration
	revocationMaxEntries int
	tokenSource          func(ctx context.Context) (string, error)
	revMu                sync.Mutex
	revCache             map[string]revocationState
	revOrder             []string
}

func (v *userVerifier) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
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
	if time.Now().Before(v.expires) {
		cached := selectKeys()
		if len(cached) > 0 || time.Since(v.fetched) < 30*time.Second {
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
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) != nil {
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
	v.fetched = time.Now()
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
	if v.revocationURL != "" {
		if err := v.checkRevocation(ctx, strings.Join(parts, "."), c.Sub, c.Iat, c.AuthTime); err != nil {
			return AuthUser{}, err
		}
	}
	if !c.EmailVerified {
		c.Email = ""
	}
	return AuthUser{UID: c.Sub, Email: strings.ToLower(strings.TrimSpace(c.Email)), Name: c.Name, AuthTime: c.AuthTime}, nil
}

func (v *userVerifier) checkRevocation(ctx context.Context, rawToken, uid string, iat int64, authTime *int64) error {
	eval := func(state revocationState) error {
		if state.disabled {
			return errUserCredential
		}
		if state.validSince > 0 {
			if (iat > 0 && iat < state.validSince) || (authTime != nil && *authTime < state.validSince) {
				return errUserCredential
			}
		}
		return nil
	}

	now := v.clock()
	ttl := v.revocationTTL
	if ttl <= 0 {
		ttl = defaultRevocationCacheTTL
	}
	v.revMu.Lock()
	if v.revCache != nil {
		if cached, ok := v.revCache[uid]; ok && cached.expiresAt.After(now) {
			v.revMu.Unlock()
			return eval(cached)
		}
	}
	v.revMu.Unlock()

	payload, _ := json.Marshal(map[string]string{"idToken": rawToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.revocationURL, bytes.NewReader(payload))
	if err != nil {
		return ErrIdentityService
	}
	req.Header.Set("Content-Type", "application/json")
	if v.tokenSource != nil {
		tok, tErr := v.tokenSource(ctx)
		if tErr != nil {
			return ErrIdentityService
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return ErrIdentityService
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
		return errUserCredential
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ErrIdentityService
	}
	var out struct {
		Users []struct {
			LocalID    string `json:"localId"`
			Disabled   bool   `json:"disabled"`
			ValidSince string `json:"validSince"`
		} `json:"users"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return ErrIdentityService
	}
	if len(out.Users) == 0 {
		return errUserCredential
	}
	u := out.Users[0]
	if u.LocalID != "" && u.LocalID != uid {
		return ErrIdentityService
	}
	var validSince int64
	if u.ValidSince != "" {
		parsed, pErr := strconv.ParseInt(u.ValidSince, 10, 64)
		if pErr != nil {
			return ErrIdentityService
		}
		validSince = parsed
	}
	state := revocationState{
		disabled:   u.Disabled,
		validSince: validSince,
		expiresAt:  v.clock().Add(ttl),
	}
	maxEntries := v.revocationMaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultRevocationCacheEntries
	}
	v.revMu.Lock()
	if v.revCache == nil {
		v.revCache = make(map[string]revocationState)
	}
	if _, exists := v.revCache[uid]; !exists {
		v.revOrder = append(v.revOrder, uid)
	}
	v.revCache[uid] = state
	for len(v.revCache) > maxEntries && len(v.revOrder) > 0 {
		oldest := v.revOrder[0]
		v.revOrder[0] = ""
		v.revOrder = v.revOrder[1:]
		delete(v.revCache, oldest)
	}
	if cap(v.revOrder) > maxEntries*2 && len(v.revOrder) <= maxEntries {
		compacted := make([]string, len(v.revOrder))
		copy(compacted, v.revOrder)
		v.revOrder = compacted
	}
	v.revMu.Unlock()
	return eval(state)
}

func (v *userVerifier) verify(ctx context.Context, token string) (AuthUser, error) {
	if token == "" || len(token) > 32768 {
		return AuthUser{}, errUserCredential
	}
	var user AuthUser
	var record *platformstate.PlatformUserRecord
	var err error
	parts := strings.Split(token, ".")
	if len(parts) == 3 && v.jwks != "" {
		user, err = v.verifyOIDC(ctx, parts)
		if err != nil {
			return AuthUser{}, err
		}
		record, err = v.db.Users.Get(ctx, user.UID)
	} else if v.mm != "" {
		req, e := http.NewRequestWithContext(ctx, "GET", v.mm+"/api/v4/users/me", nil)
		if e != nil {
			return user, ErrIdentityService
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, e := v.client.Do(req)
		if e != nil {
			return user, ErrIdentityService
		}
		defer resp.Body.Close()
		var me struct {
			ID      string
			Deleted int64 `json:"delete_at"`
		}
		if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&me) != nil || me.ID == "" || me.Deleted != 0 {
			return user, errUserCredential
		}
		record, err = v.db.Users.FindByMattermostUserID(ctx, me.ID)
	} else {
		return user, errUserCredential
	}
	if err != nil {
		return AuthUser{}, ErrIdentityService
	}
	if record == nil || record.AccountLifecycle != nil && record.AccountLifecycle.Status != "" && record.AccountLifecycle.Status != "active" {
		return AuthUser{}, errUserCredential
	}
	user.UID = record.UID
	if record.Slug != nil {
		user.WorkspaceSlug = *record.Slug
	}
	user.IsAdmin = record.Role != nil && *record.Role == "admin"
	return user, nil
}

func UserVerifierFromEnv(db *platformstate.Store) (TokenVerifier, error) {
	if remote := DefaultTokenVerifierFromEnv(nil); remote != nil {
		return remote, nil
	}
	v := &userVerifier{
		issuer: strings.TrimSpace(os.Getenv("USER_OIDC_ISSUER")), audience: strings.TrimSpace(os.Getenv("USER_OIDC_AUDIENCE")), jwks: strings.TrimSpace(os.Getenv("USER_OIDC_JWKS_URI")), mm: strings.TrimRight(strings.TrimSpace(os.Getenv("MM_INTERNAL_URL")), "/"),
		db: db, client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if v.issuer != "" || v.audience != "" || v.jwks != "" {
		u, err := url.Parse(v.jwks)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || v.issuer == "" || v.audience == "" {
			return nil, errors.New("incomplete user OIDC configuration")
		}
	}
	if strings.TrimSpace(os.Getenv("USER_OIDC_CHECK_REVOKED")) != "false" {
		if explicitURL := strings.TrimSpace(os.Getenv("USER_OIDC_REVOCATION_URL")); explicitURL != "" {
			u, err := url.Parse(explicitURL)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
				return nil, errors.New("invalid USER_OIDC_REVOCATION_URL")
			}
			v.revocationURL = explicitURL
		} else if strings.HasPrefix(v.issuer, firebaseIssuerPrefix) {
			if emu := strings.TrimSpace(os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")); emu != "" {
				v.revocationURL = "http://" + strings.TrimRight(emu, "/") + "/identitytoolkit.googleapis.com/v1/accounts:lookup"
			} else {
				v.revocationURL = defaultFirebaseRevocationURL
				v.tokenSource = (&gceMetadataTokenSource{client: v.client}).Token
			}
		}
	}
	if rawTTL := strings.TrimSpace(os.Getenv("USER_OIDC_REVOCATION_CACHE_TTL_MS")); rawTTL != "" {
		if ms, err := strconv.Atoi(rawTTL); err == nil && ms > 0 {
			v.revocationTTL = time.Duration(ms) * time.Millisecond
		}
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
		openclaw := map[string]any{"agentIds": agents, "slug": rec.Slug}
		if rec.Gateway != nil {
			openclaw["gatewayId"] = rec.Gateway.GatewayID
		}
		out := map[string]any{"workspaceId": rec.WorkspaceID, "accountLifecycle": rec.AccountLifecycle, "mattermost": map[string]any{"userId": rec.MattermostUserID}, "provisioning": map[string]any{"openclaw": openclaw}}
		if account != nil {
			out["username"] = account.Name
			out["email"] = account.Email
		}
		return out, nil
	}
}
