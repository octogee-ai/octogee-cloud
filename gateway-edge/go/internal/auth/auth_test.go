package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestIsValidGatewayIDAndTrustedBrokerURL(t *testing.T) {
	if !IsValidGatewayID("gw-alpha-1") || IsValidGatewayID("-bad") || IsValidGatewayID("bad-") || IsValidGatewayID("") {
		t.Fatalf("unexpected gateway ID validation")
	}
	getenv := func(k string) string {
		if k == "K8S_NAMESPACE" {
			return "octogee"
		}
		return ""
	}
	u, err := TrustedBrokerBaseURL("http://octogee-api.octogee.svc.cluster.local:3001/", getenv)
	if err != nil || u != "http://octogee-api.octogee.svc.cluster.local:3001" {
		t.Fatalf("expected trusted cluster URL, got u=%q err=%v", u, err)
	}
	if _, err := TrustedBrokerBaseURL("https://evil.example.com", getenv); err == nil {
		t.Fatalf("expected untrusted URL to be rejected")
	}
}

func TestBrokeredUserIdentityProviderAndMiddleware(t *testing.T) {
	dir := t.TempDir()
	sidecarTokPath := filepath.Join(dir, "sidecar")
	saTokPath := filepath.Join(dir, "sa")
	if err := os.WriteFile(sidecarTokPath, []byte("sidecar-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saTokPath, []byte("sa-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	calls := 0
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Header.Get(SidecarBrokerTokenHeader) != "sidecar-secret" {
				t.Fatalf("missing sidecar token header")
			}
			if r.Header.Get(GatewayK8sSATokenHeader) != "sa-secret" {
				t.Fatalf("missing sa token header")
			}
			rec := httptest.NewRecorder()
			if r.Header.Get("Authorization") != "Bearer good-token" {
				rec.WriteHeader(http.StatusUnauthorized)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"uid":      "user-123",
				"authTime": 1700000000,
				"user":     map[string]any{"username": "alice"},
			})
			return rec.Result(), nil
		}),
	}

	provider, err := NewBrokeredUserIdentityProvider(BrokeredUserIdentityOptions{
		BrokerURL: "http://localhost:3001",
		GatewayID: "gw-1",
		Client:    client,
		TokenPath: saTokPath,
		CredentialHeaders: func() (http.Header, error) {
			return SidecarBrokerHeaders(sidecarTokPath, nil)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	handler := RequireAuthenticatedUID(provider, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, ok := UIDFromContext(r.Context())
		if !ok || uid != "user-123" {
			t.Fatalf("expected user-123 in context, got %q", uid)
		}
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/test", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without header, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer bad-token")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer good-token")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || calls != 2 {
		t.Fatalf("expected cached hit without extra broker call, calls=%d", calls)
	}
}

func TestBrokeredUserIdentityRevocationAndCacheBound(t *testing.T) {
	dir := t.TempDir()
	sidecarTokPath := filepath.Join(dir, "sidecar")
	saTokPath := filepath.Join(dir, "sa")
	if err := os.WriteFile(sidecarTokPath, []byte("sidecar-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saTokPath, []byte("sa-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_700_000_000, 0)
	revoked := false
	inactive := false
	calls := 0
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			rec := httptest.NewRecorder()
			if revoked {
				rec.WriteHeader(http.StatusUnauthorized)
				return rec.Result(), nil
			}
			userDoc := map[string]any{"username": "alice"}
			if inactive {
				userDoc["accountLifecycle"] = map[string]any{"status": "suspended"}
			}
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"uid":      "user-rev",
				"authTime": 1700000000,
				"user":     userDoc,
			})
			return rec.Result(), nil
		}),
	}

	provider, err := NewBrokeredUserIdentityProvider(BrokeredUserIdentityOptions{
		BrokerURL: "http://localhost:3001",
		GatewayID: "gw-1",
		Client:    client,
		TokenPath: saTokPath,
		Now:       func() time.Time { return now },
		CredentialHeaders: func() (http.Header, error) {
			return SidecarBrokerHeaders(sidecarTokPath, nil)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// First verification succeeds and caches user.
	if _, err := provider.VerifyBearer(t.Context(), "tok-1"); err != nil {
		t.Fatalf("initial verify failed: %v", err)
	}
	if _, err := provider.LoadUser(t.Context(), "user-rev"); err != nil {
		t.Fatalf("initial LoadUser failed: %v", err)
	}

	// Default TTL is bounded to 15s: after 16s, revocation from platform-api takes effect and LoadUser expires.
	now = now.Add(16 * time.Second)
	if _, err := provider.LoadUser(t.Context(), "user-rev"); err == nil {
		t.Fatal("expected expired LoadUser cache entry to fail")
	}
	revoked = true
	if _, err := provider.VerifyBearer(t.Context(), "tok-1"); !errors.Is(err, ErrUserCredentialRejected) {
		t.Fatalf("expected ErrUserCredentialRejected after TTL + revocation, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 broker calls across TTL boundary, got %d", calls)
	}

	// Inactive accountLifecycle in user doc is rejected immediately even if broker returned 200.
	revoked = false
	inactive = true
	if _, err := provider.VerifyBearer(t.Context(), "tok-2"); !errors.Is(err, ErrUserCredentialRejected) {
		t.Fatalf("expected ErrUserCredentialRejected for suspended accountLifecycle, got %v", err)
	}

	// Active verification followed by explicit InvalidateUser forces immediate re-check.
	inactive = false
	if _, err := provider.VerifyBearer(t.Context(), "tok-3"); err != nil {
		t.Fatalf("active verify failed: %v", err)
	}
	provider.InvalidateUser("user-rev")
	revoked = true
	if _, err := provider.VerifyBearer(t.Context(), "tok-3"); !errors.Is(err, ErrUserCredentialRejected) {
		t.Fatalf("expected immediate rejection after InvalidateUser, got %v", err)
	}
}

func TestBrokeredUserIdentityInvalidateUserPreventsInFlightRepopulation(t *testing.T) {
	dir := t.TempDir()
	sidecarTokPath := filepath.Join(dir, "sidecar")
	saTokPath := filepath.Join(dir, "sa")
	if err := os.WriteFile(sidecarTokPath, []byte("sidecar-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saTokPath, []byte("sa-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	inFlight := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				close(inFlight)
				<-release
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"uid":      "user-race",
					"authTime": 1700000000,
					"user":     map[string]any{"username": "alice"},
				})
				return rec.Result(), nil
			}
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusUnauthorized)
			return rec.Result(), nil
		}),
	}

	provider, err := NewBrokeredUserIdentityProvider(BrokeredUserIdentityOptions{
		BrokerURL: "http://localhost:3001",
		GatewayID: "gw-1",
		Client:    client,
		TokenPath: saTokPath,
		CredentialHeaders: func() (http.Header, error) {
			return SidecarBrokerHeaders(sidecarTokPath, nil)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, vErr := provider.VerifyBearer(t.Context(), "tok-inflight")
		done <- vErr
	}()

	<-inFlight
	provider.InvalidateUser("user-race")
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("in-flight verify returned unexpected error: %v", err)
	}
	if _, err := provider.LoadUser(t.Context(), "user-race"); err == nil {
		t.Fatal("in-flight verify must not repopulate byUID after concurrent InvalidateUser")
	}
	if _, err := provider.VerifyBearer(t.Context(), "tok-inflight"); !errors.Is(err, ErrUserCredentialRejected) {
		t.Fatalf("expected subsequent VerifyBearer to hit broker (not stale cache) and reject, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 broker calls, got %d", calls)
	}

	// Verify Flush() also increments generation so an in-flight VerifyBearer cannot repopulate caches after post-wake flush.
	flushInFlight := make(chan struct{})
	flushRelease := make(chan struct{})
	flushCalls := 0
	flushClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			flushCalls++
			if flushCalls == 1 {
				close(flushInFlight)
				<-flushRelease
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"uid":      "user-flush-race",
					"authTime": 1700000000,
					"user":     map[string]any{"username": "alice"},
				})
				return rec.Result(), nil
			}
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusUnauthorized)
			return rec.Result(), nil
		}),
	}
	flushProvider, err := NewBrokeredUserIdentityProvider(BrokeredUserIdentityOptions{
		BrokerURL: "http://localhost:3001",
		GatewayID: "gw-1",
		Client:    flushClient,
		TokenPath: saTokPath,
		CredentialHeaders: func() (http.Header, error) {
			return SidecarBrokerHeaders(sidecarTokPath, nil)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	flushDone := make(chan error, 1)
	go func() {
		_, vErr := flushProvider.VerifyBearer(t.Context(), "tok-flush-race")
		flushDone <- vErr
	}()
	<-flushInFlight
	flushProvider.Flush()
	close(flushRelease)
	if err := <-flushDone; err != nil {
		t.Fatalf("in-flight verify across Flush returned error: %v", err)
	}
	if _, err := flushProvider.LoadUser(t.Context(), "user-flush-race"); err == nil {
		t.Fatal("in-flight verify must not repopulate byUID after concurrent Flush")
	}
	if _, err := flushProvider.VerifyBearer(t.Context(), "tok-flush-race"); !errors.Is(err, ErrUserCredentialRejected) {
		t.Fatalf("expected post-Flush VerifyBearer to hit broker, got %v", err)
	}
	if flushCalls != 2 {
		t.Fatalf("expected 2 broker calls after Flush, got %d", flushCalls)
	}
}

func TestGatewayInternalAuthK8sAndGCE(t *testing.T) {
	env := map[string]string{
		"GATEWAY_CLASS":                          "isolated",
		"GATEWAY_PROFILE":                        "isolated",
		"GATEWAY_ID":                             "gw-1",
		"K8S_NAMESPACE":                          "octogee",
		"GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL": "vm-sa@example.iam.gserviceaccount.com",
		"GATEWAY_COMPUTER_PROJECT_ID":            "example-proj",
		"GATEWAY_COMPUTER_INSTANCE_ID":           "123456789",
	}
	dir := t.TempDir()
	saTokPath := filepath.Join(dir, "token")
	if err := os.WriteFile(saTokPath, []byte("projected"), 0o600); err != nil {
		t.Fatal(err)
	}
	env["OCTOGEE_API_SA_TOKEN_PATH"] = saTokPath
	getenv := func(k string) string { return env[k] }

	k8sReviewer := NewKubernetesTokenReviewer(K8sReviewerOptions{
		Getenv:            getenv,
		ReviewerTokenPath: saTokPath,
		Transport: func(ctx context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
			return TokenReviewHTTPResponse{
				Status: 200,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{TokenReviewAudience},
						"user":          map[string]any{"username": "system:serviceaccount:octogee:octogee-api"},
					},
				},
			}, nil
		},
	})

	vmCfg, err := ParseGatewayVMIdentity(getenv)
	if err != nil || vmCfg == nil {
		t.Fatalf("parse vm identity: %v", err)
	}
	gceReviewer := NewGceIdentityReviewer(GceIdentityReviewerOptions{
		Config:    *vmCfg,
		Audience:  TokenReviewAudience,
		Namespace: "octogee",
		Verify: func(ctx context.Context, idToken, audience string) (map[string]any, error) {
			return map[string]any{
				"iss":            "https://accounts.google.com",
				"email":          "vm-sa@example.iam.gserviceaccount.com",
				"email_verified": true,
				"google": map[string]any{
					"compute_engine": map[string]any{
						"project_id":    "example-proj",
						"zone":          "us-central1-a",
						"instance_id":   "123456789",
						"instance_name": "vm-1",
					},
				},
			}, nil
		},
	})
	dispatch := NewIssuerDispatchingReviewer(k8sReviewer, gceReviewer)

	ok, err := IsValidGatewayInternalAuth(context.Background(), "header.eyJpc3MiOiJrdWJlcm5ldGVzIn0.sig", InternalAuthOptions{
		Getenv:   getenv,
		Reviewer: dispatch,
	})
	if err != nil || !ok {
		t.Fatalf("expected k8s token valid, ok=%v err=%v", ok, err)
	}

	ok, err = IsValidGatewayInternalAuth(context.Background(), "header.eyJpc3MiOiJodHRwczovL2FjY291bnRzLmdvb2dsZS5jb20ifQ.sig", InternalAuthOptions{
		Getenv:   getenv,
		Reviewer: dispatch,
	})
	if err != nil || !ok {
		t.Fatalf("expected gce token valid, ok=%v err=%v", ok, err)
	}
}

func TestEd25519AgentControlSignatures(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))

	nowMs := time.Now().UnixMilli()
	ts := strconv.FormatInt(nowMs, 10)
	body := []byte(`{"action":"approve"}`)
	sig, err := SignAgentControlRouterRequest(body, "gw-alpha", ts, privPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyAgentControlRouterRequest(body, AgentControlRouterProof{
		GatewayID: "gw-alpha",
		Timestamp: ts,
		Signature: sig,
	}, pubPEM, nowMs) {
		t.Fatalf("expected valid signature")
	}
	if VerifyAgentControlRouterRequest(body, AgentControlRouterProof{
		GatewayID: "gw-beta",
		Timestamp: ts,
		Signature: sig,
	}, pubPEM, nowMs) {
		t.Fatalf("expected wrong gatewayId to fail verification")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestTrustProxyHopsFromEnv(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", 2},
		{"   ", 2},
		{" 3 ", 3},
		{"0", 0},
	} {
		got, err := TrustProxyHopsFromEnv(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("TrustProxyHopsFromEnv(%q) = (%d, %v), want (%d, nil)", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{"-1", "1.5", "two", "2abc", "1e3", "99999999999999999999"} {
		if _, err := TrustProxyHopsFromEnv(bad); err == nil || !strings.Contains(err.Error(), "OCTOGEE_TRUST_PROXY_HOPS must be a non-negative integer") {
			t.Fatalf("TrustProxyHopsFromEnv(%q) err = %v, want non-negative integer error", bad, err)
		}
	}
}

func TestIsAllowedWSOrigin(t *testing.T) {
	unset := func(string) string { return "" }
	if IsAllowedWSOrigin("", false, unset) || IsAllowedWSOrigin("", true, unset) {
		t.Fatal("empty or missing origin must be rejected")
	}
	for _, okOrigin := range []string{"http://localhost", "http://localhost:4322", "http://localhost:5173", "https://localhost:8443"} {
		if !IsAllowedWSOrigin(okOrigin, true, unset) {
			t.Fatalf("expected localhost origin %q allowed when env unset", okOrigin)
		}
	}
	for _, badOrigin := range []string{"http://evil.com", "https://localhost.evil.com"} {
		if IsAllowedWSOrigin(badOrigin, true, unset) {
			t.Fatalf("expected %q rejected when env unset", badOrigin)
		}
	}

	configured := func(k string) string {
		if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
			return " https://app.example.com , https://alt.example.com "
		}
		return ""
	}
	if !IsAllowedWSOrigin("https://app.example.com", true, configured) || !IsAllowedWSOrigin("https://alt.example.com", true, configured) {
		t.Fatal("expected configured origins allowed")
	}
	if IsAllowedWSOrigin("http://localhost:4322", true, configured) || IsAllowedWSOrigin("https://other.example.com", true, configured) || IsAllowedWSOrigin("", false, configured) {
		t.Fatal("expected unlisted/localhost/missing origins rejected when OCTOGEE_ALLOWED_WS_ORIGINS is set")
	}
}

func TestControlPlaneNamespaceBrokerURLAndInternalAuth(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokPath, []byte("projected-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"K8S_NAMESPACE":             "control-plane-gateways",
		"CONTROL_PLANE_NAMESPACE":   "control-plane",
		"GATEWAY_CLASS":             "isolated",
		"GATEWAY_PROFILE":           "isolated",
		"GATEWAY_ID":                "gw-alice",
		"K8S_SERVICE_ACCOUNT_NAME":  "octogee-gw-gw-alice",
		"OCTOGEE_API_SA_TOKEN_PATH": tokPath,
	}
	getenv := func(k string) string { return env[k] }

	u, err := TrustedBrokerBaseURL("http://octogee-api.control-plane.svc.cluster.local:3001/", getenv)
	if err != nil || u != "http://octogee-api.control-plane.svc.cluster.local:3001" {
		t.Fatalf("expected control-plane broker URL to be trusted, got u=%q err=%v", u, err)
	}
	if _, err := TrustedBrokerBaseURL("http://octogee-api.control-plane-gateways.svc.cluster.local:3001", getenv); err == nil {
		t.Fatal("expected gateway-namespace broker URL to be rejected when CONTROL_PLANE_NAMESPACE is set")
	}
	if _, err := TrustedBrokerBaseURL("http://octogee-api.unrelated-ns.svc.cluster.local:3001", getenv); err == nil {
		t.Fatal("expected unrelated namespace broker URL to be rejected")
	}
	// Falls back to K8S_NAMESPACE only when CONTROL_PLANE_NAMESPACE is unset/blank.
	fallbackGetenv := func(k string) string {
		if k == "CONTROL_PLANE_NAMESPACE" {
			return "   "
		}
		return env[k]
	}
	if u, err := TrustedBrokerBaseURL("http://octogee-api.control-plane-gateways.svc.cluster.local:3001", fallbackGetenv); err != nil || u != "http://octogee-api.control-plane-gateways.svc.cluster.local:3001" {
		t.Fatalf("expected K8S_NAMESPACE fallback when CONTROL_PLANE_NAMESPACE is blank, got u=%q err=%v", u, err)
	}

	for _, tc := range []struct {
		name      string
		namespace string
		saName    string
		want      bool
	}{
		{"control-plane octogee-api allowed", "control-plane", "octogee-api", true},
		{"gateway-ns spoofing octogee-api denied", "control-plane-gateways", "octogee-api", false},
		{"own gateway SA in gateway-ns allowed", "control-plane-gateways", "octogee-gw-gw-alice", true},
		{"own gateway SA in control-plane denied", "control-plane", "octogee-gw-gw-alice", false},
		{"other gateway SA in gateway-ns denied", "control-plane-gateways", "octogee-gw-gw-bob", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := IsValidGatewayInternalAuth(t.Context(), "caller-token", InternalAuthOptions{
				Getenv: getenv,
				Reviewer: func(_ context.Context, _ string) (ReviewResult, error) {
					return ReviewResult{
						Authenticated: true,
						Namespace:     tc.namespace,
						SAName:        tc.saName,
						Audiences:     []string{TokenReviewAudience},
					}, nil
				},
			})
			if err != nil || ok != tc.want {
				t.Fatalf("got ok=%v err=%v, want ok=%v", ok, err, tc.want)
			}
		})
	}
}

func TestCorsMiddlewareAllowsFirebaseAppCheckHeader(t *testing.T) {
	h := CorsMiddleware([]string{"https://app.octogee.com"}, func(string) string { return "" }, http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodOptions, "/api/health", nil)
	req.Header.Set("Origin", "https://app.octogee.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type,x-firebase-appcheck")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	allowHeaders := rec.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(allowHeaders, "X-Firebase-AppCheck") {
		t.Fatalf("Access-Control-Allow-Headers missing X-Firebase-AppCheck: %q", allowHeaders)
	}
}
