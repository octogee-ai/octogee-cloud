package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayInternalAuthProjectedVM(t *testing.T) {
	// Use the normal middleware with a synthetic local key set, no injected reviewer.
	fixture, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	encode := base64.RawURLEncoding.EncodeToString
	jwks := func(kid string) []byte {
		v, err := json.Marshal(map[string]any{"keys": []map[string]string{{
			"kid": kid, "use": "sig", "kty": "RSA", "alg": "RS256",
			"n": encode(fixture.N.Bytes()), "e": encode(big.NewInt(int64(fixture.E)).Bytes()),
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	response := jwks("first")
	var requests int
	old := googleSigningKeys
	t.Cleanup(func() { googleSigningKeys = old })
	googleSigningKeys = &signingKeys{now: func() time.Time { return now }, client: &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.Method != "GET" || r.URL.String() != googlePublicKeysURL || r.Body != nil || len(r.Header) != 0 {
				t.Fatal("expected public Google signing keys request without credentials")
			}
			status := http.StatusOK
			if response == nil {
				status = http.StatusServiceUnavailable
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(response))}, nil
		}),
	}}
	const email = "vm@example.iam.gserviceaccount.com"
	env := map[string]string{
		"GATEWAY_CLASS": "isolated", "GATEWAY_PROFILE": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm",
		"GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL": email, "GATEWAY_COMPUTER_PROJECT_ID": "example",
		"GATEWAY_COMPUTER_INSTANCE_ID": "789", "K8S_NAMESPACE": "synthetic",
		"OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(t.TempDir(), "projected"),
	}
	if err := os.WriteFile(env["OCTOGEE_API_SA_TOKEN_PATH"], []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(k string) string { return env[k] }
	handler := RequireGatewayInternalAuth(InternalAuthOptions{AllowSharedGateway: true, Getenv: get}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	check := func(t *testing.T, jwt string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/internal/projects/flush", nil)
		req.Header.Set(GatewayK8sSATokenHeader, jwt)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("flush returned %d, want %d", w.Code, want)
		}
	}
	segment := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return encode(b)
	}
	sign := func(field string, value any) string {
		header := map[string]any{"alg": "RS256", "kid": "first"}
		engine := map[string]any{"instance_id": "789", "instance_name": "test-gateway", "project_id": "example", "zone": "zone-a"}
		claims := map[string]any{"iss": "https://accounts.google.com", "aud": TokenReviewAudience, "iat": now.Unix(), "exp": now.Unix() + 3600, "email": email, "email_verified": true, "google": map[string]any{"compute_engine": engine}}
		if _, ok := header[field]; ok {
			header[field] = value
		} else if _, ok := engine[field]; ok {
			engine[field] = value
		} else if field != "" {
			claims[field] = value
		}
		payload := segment(header) + "." + segment(claims)
		digest := sha256.Sum256([]byte(payload))
		sig, err := rsa.SignPKCS1v15(rand.Reader, fixture, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		if field == "signature" {
			sig[0] ^= 1
		}
		return payload + "." + encode(sig)
	}
	valid := sign("", nil)
	check(t, valid, 204)
	check(t, sign("iss", "accounts.google.com"), 204)
	for _, tc := range []struct {
		field string
		value any
	}{
		{"aud", "octogee-api-gateway-credentials"}, {"exp", now.Unix()}, {"iat", now.Unix() + 600}, {"nbf", now.Unix() + 60},
		{"email", "other@example.iam.gserviceaccount.com"}, {"email_verified", "true"},
		{"instance_id", "788"}, {"project_id", "other"}, {"instance_name", ""}, {"zone", ""}, {"google", nil},
		{"signature", nil}, {"kid", "unknown"}, {"alg", "none"},
	} {
		token := sign(tc.field, tc.value)
		t.Run(tc.field, func(t *testing.T) { check(t, token, 401) })
	}
	vm, err := ParseGatewayVMIdentity(get)
	if err != nil || vm == nil {
		t.Fatal("invalid fixture scope")
	}
	reviewer := NewGceIdentityReviewer(GceIdentityReviewerOptions{
		Config: *vm, Namespace: expectedNamespace(get), Audience: TokenReviewAudience, Verify: googleSigningKeys.verify,
	})
	if result, err := reviewer(t.Context(), sign("iss", "https://example.org")); err != nil || result.Authenticated {
		t.Fatal("wrong issuer accepted")
	}
	if requests != 1 {
		t.Fatalf("expected one key lookup, got %d", requests)
	}
	env["GATEWAY_COMPUTER_INSTANCE_ID"] = "790"
	check(t, valid, 401)
	env["GATEWAY_COMPUTER_INSTANCE_ID"] = ""
	check(t, valid, 503)
	env["GATEWAY_COMPUTER_INSTANCE_ID"] = "789"
	now = now.Add(time.Minute)
	response = jwks("next")
	rotated := sign("kid", "next")
	check(t, rotated, 204)
	check(t, valid, 401)
	now = now.Add(6 * time.Minute)
	response = nil
	check(t, rotated, 503)
	response = jwks("next")
	check(t, rotated, 503)
	now = now.Add(5 * time.Second)
	check(t, rotated, 204)
	now = now.Add(time.Hour)
	check(t, rotated, 401)
	if requests != 5 {
		t.Fatalf("expected initial, rotated, unavailable, retry and expiration lookups, got %d", requests)
	}
}

func TestGatewayInternalKubernetesReviewerScope(t *testing.T) {
	env := map[string]string{"GATEWAY_CLASS": "shared", "K8S_NAMESPACE": "test", "K8S_SERVICE_ACCOUNT_NAME": "self", "OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(t.TempDir(), "projected")}
	if err := os.WriteFile(env["OCTOGEE_API_SA_TOKEN_PATH"], []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(k string) string { return env[k] }
	res := ReviewResult{Authenticated: true, SAName: "self", Namespace: "test", Audiences: []string{TokenReviewAudience}}
	calls := 0
	kube := func(context.Context, string) (ReviewResult, error) { calls++; return res, nil }
	check := func(want bool) {
		t.Helper()
		reviewer, err := gatewayInternalReviewer(get, kube)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := IsValidGatewayInternalAuth(t.Context(), "synthetic-pod", InternalAuthOptions{Getenv: get, AllowSharedGateway: true, Reviewer: reviewer})
		if ok != want || err != nil {
			t.Fatalf("review got %v %v, want %v", ok, err, want)
		}
	}
	check(true)
	res.SAName = "octogee-api"
	check(false)
	res.SAName = "self"
	res.Namespace = "other"
	check(false)
	res.Namespace = "test"
	res.Audiences = []string{"other"}
	check(false)
	res.Audiences = []string{TokenReviewAudience}
	env["GATEWAY_CLASS"] = "isolated"
	env["GATEWAY_PROFILE"] = "isolated"
	env["GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL"] = "vm@example.iam.gserviceaccount.com"
	env["GATEWAY_COMPUTER_PROJECT_ID"] = "example"
	env["GATEWAY_COMPUTER_INSTANCE_ID"] = "789"
	check(true)
	if calls != 5 {
		t.Fatalf("expected all pod identities to use Kubernetes TokenReview, got %d", calls)
	}
}

func TestSigningKeyOutage(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	now := time.Now()
	keys := &signingKeys{now: func() time.Time { return now }, client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	})}}
	results := make(chan error, 12)
	for range cap(results) {
		go func() { _, err := keys.publicKey(t.Context(), "new"); results <- err }()
	}
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { _, err := keys.publicKey(ctx, "other"); result <- err }()
	cancel()
	select {
	case err := <-result:
		if err != errSigningKeysUnavailable {
			t.Errorf("cancelled lookup: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("cancelled caller blocked on refresh")
	}
	close(release)
	for range cap(results) {
		if err := <-results; err != errSigningKeysUnavailable {
			t.Errorf("lookup: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("one unavailable lookup expected, got %d", got)
	}
}
