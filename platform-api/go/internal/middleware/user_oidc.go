package middleware

import (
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

var errUserCredential = errors.New("invalid user identity")
var ErrIdentityService = errors.New("identity verification unavailable")

type userVerifier struct {
	issuer, audience, jwks, mm string
	db                         *platformstate.Store
	client                     *http.Client
	mu                         sync.Mutex
	keys                       []identityKey
	fetched, expires           time.Time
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
		Nbf                   *int64
		Aud                   any
		EmailVerified         bool   `json:"email_verified"`
		AuthTime              *int64 `json:"auth_time"`
	}
	now := time.Now().Unix()
	if !verified || json.Unmarshal(body, &c) != nil || c.Iss != v.issuer || !matchesAudience(c.Aud, v.audience) || c.Exp <= now || c.Nbf != nil && *c.Nbf > now || strings.TrimSpace(c.Sub) == "" || len(c.Sub) > 128 || strings.Contains(c.Sub, "/") {
		return AuthUser{}, errUserCredential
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
