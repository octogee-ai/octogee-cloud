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
