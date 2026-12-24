package middleware

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func signingFixture(t *testing.T) (*httptest.Server, *atomic.Int32, func(map[string]any) []string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	var fetches atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected bearer on key lookup")
		}
		fetches.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=60")
		json.NewEncoder(w).Encode(map[string]any{"keys": []jwk{{Kid: "k", Kty: "RSA", Alg: "RS256", Use: "sig", N: enc(key.N.Bytes()), E: "AQAB"}}})
	}))
	t.Cleanup(srv.Close)
	return srv, &fetches, func(claims map[string]any) []string {
		t.Helper()
		header := enc([]byte(`{"alg":"RS256","kid":"k"}`))
		body, _ := json.Marshal(claims)
		parts := []string{header, enc(body), ""}
		digest := sha256.Sum256([]byte(header + "." + parts[1]))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		parts[2] = enc(sig)

		return parts
	}
}

func TestConfiguredUserIdentity(t *testing.T) {
	srv, fetches, sign := signingFixture(t)
	v := userVerifier{client: srv.Client(), jwks: srv.URL, issuer: "issuer", audience: "audience"}
	now := time.Now().Unix()
	for _, tc := range []struct {
		name    string
		changes map[string]any
		valid   bool
	}{
		{"matching", nil, true},
		{"audiences", map[string]any{"aud": []string{"another", "audience"}}, true},
		{"wrong issuer", map[string]any{"iss": "other"}, false},
		{"wrong audience", map[string]any{"aud": "other"}, false},
		{"expired", map[string]any{"exp": now - 10}, false},
		{"not yet valid", map[string]any{"nbf": now + 60}, false},
		{"missing identity", map[string]any{"sub": ""}, false},
	} {
		claims := map[string]any{"iss": v.issuer, "aud": v.audience, "sub": "fixture", "exp": now + 900, "auth_time": now, "email": "fixture@example.test", "admin": true}
		for k, value := range tc.changes {
			claims[k] = value
		}
		parts := sign(claims)
		user, err := v.verifyOIDC(t.Context(), parts)
		if tc.valid != (err == nil) || tc.valid && (user.UID != "fixture" || user.Email != "" || user.IsAdmin || user.AuthTime == nil || *user.AuthTime != now) {
			t.Fatalf("%s verification failure %v", tc.name, err)
		}
	}
	if fetches.Load() != 1 {
		t.Fatalf("JWKS calls: %d", fetches.Load())
	}
	t.Setenv("USER_IDENTITY_VERIFY_URL", "")
	t.Setenv("USER_OIDC_ISSUER", "https://issuer.example.test")
	t.Setenv("USER_OIDC_AUDIENCE", "")
	if _, err := UserVerifierFromEnv(nil); err == nil {
		t.Error("partial OIDC configuration accepted")
	}
}

func TestFirebaseRevocationCheckCachesAndFailsClosed(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	sign := func(claims map[string]any) []string {
		t.Helper()
		header := enc([]byte(`{"alg":"RS256","kid":"k"}`))
		body, _ := json.Marshal(claims)
		parts := []string{header, enc(body), ""}
		digest := sha256.Sum256([]byte(header + "." + parts[1]))
		sig, sErr := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if sErr != nil {
			t.Fatal(sErr)
		}
		parts[2] = enc(sig)
		return parts
	}

	now := time.Unix(1_700_000_100, 0)
	var lookupCalls atomic.Int32
	var validSince string
	var disabled bool
	lookupStatus := http.StatusOK

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.String() {
			case "https://jwks.example.test/keys":
				rec.Header().Set("Cache-Control", "public, max-age=60")
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"keys": []jwk{{Kid: "k", Kty: "RSA", Alg: "RS256", Use: "sig", N: enc(key.N.Bytes()), E: "AQAB"}},
				})
				return rec.Result(), nil
			case "https://identity.example.test/v1/accounts:lookup":
				if r.Method != http.MethodPost {
					rec.WriteHeader(http.StatusMethodNotAllowed)
					return rec.Result(), nil
				}
				if r.Header.Get("Authorization") != "Bearer gcp-access-tok" {
					t.Errorf("missing GCP bearer token on accounts:lookup: %q", r.Header.Get("Authorization"))
				}
				lookupCalls.Add(1)
				if lookupStatus != http.StatusOK {
					rec.WriteHeader(lookupStatus)
					return rec.Result(), nil
				}
				rec.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"users": []map[string]any{
						{"localId": "uid-123", "validSince": validSince, "disabled": disabled},
					},
				})
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
		}),
	}

	v := &userVerifier{
		issuer:        "https://securetoken.google.com/example-firebase-project",
		audience:      "example-firebase-project",
		jwks:          "https://jwks.example.test/keys",
		client:        client,
		now:           func() time.Time { return now },
		revocationURL: "https://identity.example.test/v1/accounts:lookup",
		revocationTTL: 15 * time.Second,
		tokenSource:   func(context.Context) (string, error) { return "gcp-access-tok", nil },
	}

	makeToken := func(iat, authTime int64) []string {
		return sign(map[string]any{
			"iss":       v.issuer,
			"aud":       v.audience,
			"sub":       "uid-123",
			"iat":       iat,
			"auth_time": authTime,
			"exp":       now.Unix() + 900,
		})
	}

	// 1. Valid user: first call queries accounts:lookup, second within TTL hits cache.
	validSince = "1700000050"
	freshParts := makeToken(now.Unix()-10, now.Unix()-10)
	if u, err := v.verifyOIDC(t.Context(), freshParts); err != nil || u.UID != "uid-123" {
		t.Fatalf("expected valid token to pass, got user=%+v err=%v", u, err)
	}
	if _, err := v.verifyOIDC(t.Context(), freshParts); err != nil || lookupCalls.Load() != 1 {
		t.Fatalf("expected cached revocation hit (calls=%d), err=%v", lookupCalls.Load(), err)
	}

	// 2. Older token minted before validSince is rejected immediately (even using cached validSince).
	oldParts := makeToken(1_700_000_040, 1_700_000_040)
	if _, err := v.verifyOIDC(t.Context(), oldParts); err == nil || err == ErrIdentityService {
		t.Fatalf("expected revoked token to be rejected as credential error, got %v", err)
	}

	// 3. Advance past TTL and revoke all sessions (password reset / revokeRefreshTokens).
	now = now.Add(20 * time.Second)
	validSince = "1700000110"
	if _, err := v.verifyOIDC(t.Context(), freshParts); err == nil || err == ErrIdentityService {
		t.Fatalf("expected post-revocation token to fail with credential error, got %v", err)
	}
	if lookupCalls.Load() != 2 {
		t.Fatalf("expected revocation re-check after TTL, calls=%d", lookupCalls.Load())
	}

	// 4. Disabled user is rejected even for a brand-new token.
	now = now.Add(20 * time.Second)
	validSince = ""
	disabled = true
	newerParts := makeToken(now.Unix()-1, now.Unix()-1)
	if _, err := v.verifyOIDC(t.Context(), newerParts); err == nil || err == ErrIdentityService {
		t.Fatalf("expected disabled user to fail with credential error, got %v", err)
	}

	// 5. Transient Identity Toolkit 503 fails closed with ErrIdentityService (HTTP 503).
	now = now.Add(20 * time.Second)
	disabled = false
	lookupStatus = http.StatusServiceUnavailable
	if _, err := v.verifyOIDC(t.Context(), newerParts); err != ErrIdentityService {
		t.Fatalf("expected fail-closed ErrIdentityService on Identity Toolkit 503, got %v", err)
	}
}

func TestFirebaseRevocationRejectsMismatchedLocalIDAndBoundsCache(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	sign := func(claims map[string]any) []string {
		t.Helper()
		header := enc([]byte(`{"alg":"RS256","kid":"k"}`))
		body, _ := json.Marshal(claims)
		parts := []string{header, enc(body), ""}
		digest := sha256.Sum256([]byte(header + "." + parts[1]))
		sig, sErr := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if sErr != nil {
			t.Fatal(sErr)
		}
		parts[2] = enc(sig)
		return parts
	}

	now := time.Unix(1_700_000_100, 0)
	var responseLocalID string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.String() {
			case "https://jwks.example.test/keys":
				rec.Header().Set("Cache-Control", "public, max-age=60")
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"keys": []jwk{{Kid: "k", Kty: "RSA", Alg: "RS256", Use: "sig", N: enc(key.N.Bytes()), E: "AQAB"}},
				})
				return rec.Result(), nil
			case "https://identity.example.test/v1/accounts:lookup":
				rec.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"users": []map[string]any{
						{"localId": responseLocalID, "disabled": false},
					},
				})
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
		}),
	}

	v := &userVerifier{
		issuer:               "https://securetoken.google.com/example-firebase-project",
		audience:             "example-firebase-project",
		jwks:                 "https://jwks.example.test/keys",
		client:               client,
		now:                  func() time.Time { return now },
		revocationURL:        "https://identity.example.test/v1/accounts:lookup",
		revocationTTL:        15 * time.Second,
		revocationMaxEntries: 4,
	}

	makeToken := func(sub string) []string {
		return sign(map[string]any{
			"iss": v.issuer,
			"aud": v.audience,
			"sub": sub,
			"iat": now.Unix() - 5,
			"exp": now.Unix() + 900,
		})
	}

	// Mismatched localId must fail closed with ErrIdentityService and must not be cached.
	responseLocalID = "other-user"
	if _, err := v.verifyOIDC(t.Context(), makeToken("expected-user")); err != ErrIdentityService {
		t.Fatalf("expected ErrIdentityService on mismatched localId, got %v", err)
	}
	v.revMu.Lock()
	_, cachedMismatch := v.revCache["expected-user"]
	v.revMu.Unlock()
	if cachedMismatch {
		t.Fatal("mismatched localId response must not be cached")
	}

	// Evict past maxEntries and confirm both map length and revOrder backing capacity remain bounded.
	for i := range 25 {
		uid := "uid-" + string(rune('a'+i))
		responseLocalID = uid
		if _, err := v.verifyOIDC(t.Context(), makeToken(uid)); err != nil {
			t.Fatalf("verify %s failed: %v", uid, err)
		}
	}
	v.revMu.Lock()
	cacheLen := len(v.revCache)
	orderLen := len(v.revOrder)
	orderCap := cap(v.revOrder)
	v.revMu.Unlock()
	if cacheLen > 4 || orderLen > 4 || orderCap > 16 {
		t.Fatalf("revocation cache unbounded: cacheLen=%d orderLen=%d orderCap=%d", cacheLen, orderLen, orderCap)
	}
}

func TestUserVerifierFromEnvValidatesRevocationURL(t *testing.T) {
	t.Setenv("USER_IDENTITY_VERIFY_URL", "")
	t.Setenv("USER_OIDC_ISSUER", "https://issuer.example.test")
	t.Setenv("USER_OIDC_AUDIENCE", "aud-1")
	t.Setenv("USER_OIDC_JWKS_URI", "https://jwks.example.test/keys")

	for _, bad := range []string{
		"http://insecure.example.test/accounts:lookup",
		"https://user:pass@example.test/accounts:lookup",
		"https:///missing-host",
		"://not-a-url",
	} {
		t.Setenv("USER_OIDC_REVOCATION_URL", bad)
		if _, err := UserVerifierFromEnv(nil); err == nil {
			t.Errorf("expected invalid USER_OIDC_REVOCATION_URL %q to be rejected", bad)
		}
	}

	t.Setenv("USER_OIDC_REVOCATION_URL", "https://identity.example.test/v1/accounts:lookup")
	if _, err := UserVerifierFromEnv(nil); err != nil {
		t.Fatalf("expected valid https USER_OIDC_REVOCATION_URL to pass, got %v", err)
	}
}

func TestSubscriptionRoutesRequireBoundGateway(t *testing.T) {
	h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{ProductRoutes: ProductTenantRoutes{TenantBoundAPIRoutes: SubscriptionRoutes()}, ReadFlowGateway: func(context.Context, string) (string, error) { return "gw", nil }}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, path := range SubscriptionRoutes() {
		body := `{"gatewayId":"gw"}`
		if strings.HasSuffix(path, "capture") {
			body = `{"flowId":"flow"}`
		}
		for _, tc := range []struct {
			bound string
			want  int
		}{{"", 403}, {"other", 403}, {"gw", 204}} {
			req := httptest.NewRequest("POST", path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if tc.bound != "" {
				req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: tc.bound}))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s %s got %d %s", path, tc.bound, rec.Code, rec.Body)
			}
		}
	}
}
