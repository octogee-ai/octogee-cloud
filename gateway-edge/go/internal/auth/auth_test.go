package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

func TestUserVerificationUsesCurrentRuntimeProjection(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"GATEWAY_RUNTIME_KIND": "gce-vm", "OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(dir, "tenant"), "OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH": filepath.Join(dir, "verify"), "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": filepath.Join(dir, "sidecar")}
	write := func(key, value string) {
		t.Helper()
		if err := os.WriteFile(env[key], []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("OCTOGEE_SIDECAR_BROKER_TOKEN_PATH", "pod")
	const header = "x-octogee-vm-user-identity-token"
	var sent []string
	provider, err := NewBrokeredUserIdentityProvider(BrokeredUserIdentityOptions{
		BrokerURL: "http://localhost:3001", GatewayID: "gw-1", Getenv: func(k string) string { return env[k] },
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent = append(sent, r.Header.Get(GatewayK8sSATokenHeader)+"/"+r.Header.Get(header)+"/"+r.Header.Get(SidecarBrokerTokenHeader))
			rec := httptest.NewRecorder()
			if r.Header.Get("Authorization") == "Bearer redirect" {
				rec.Header().Set("Location", "/elsewhere")
				rec.WriteHeader(http.StatusTemporaryRedirect)
			} else {
				_ = json.NewEncoder(rec).Encode(map[string]string{"uid": "owner"})
			}
			return rec.Result(), nil
		})}})
	if err != nil {
		t.Fatal(err)
	}
	verify := func(id string, ok bool) {
		t.Helper()
		if _, err := provider.VerifyBearer(t.Context(), id); (err == nil) != ok {
			t.Fatalf("%s: %v", id, err)
		}
	}
	// Retry the same user as each projection becomes available.
	verify("user1", false)
	write("OCTOGEE_API_SA_TOKEN_PATH", "tenant")
	verify("user1", false)
	write("OCTOGEE_API_SA_TOKEN_PATH", "")
	write("OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH", "first")
	verify("user1", false)
	if len(sent) != 0 {
		t.Fatal("incomplete projections reached the broker")
	}
	write("OCTOGEE_API_SA_TOKEN_PATH", "tenant")
	verify("user1", true)
	write("OCTOGEE_API_SA_TOKEN_PATH", "rotated")
	write("OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH", "second")
	verify("user2", true)
	verify("redirect", false)
	env["GATEWAY_RUNTIME_KIND"] = "cluster"
	verify("pod-user", true)
	if strings.Join(sent, ",") != "tenant/first/,rotated/second/,rotated/second/,rotated//pod" {
		t.Fatalf("unexpected identity selection %v", sent)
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

func TestTokenReviewerInFlightDeduplicationAndDefaultReviewerCache(t *testing.T) {
	FlushGlobalCaches()
	t.Cleanup(FlushGlobalCaches)

	dir := t.TempDir()
	reviewerTokPath := filepath.Join(dir, "reviewer-sa-token")
	projectedTokPath := filepath.Join(dir, "projected-api-token")
	caCertPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(reviewerTokPath, []byte("reviewer-bearer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectedTokPath, []byte("projected-api"), 0o600); err != nil {
		t.Fatal(err)
	}

	var rpcCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	apiServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer reviewer-bearer" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rpcCalls.Add(1)
		startOnce.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": map[string]any{
				"authenticated": true,
				"audiences":     []any{TokenReviewAudience},
				"user": map[string]any{
					"username": "system:serviceaccount:octogee:octogee-api",
				},
			},
		})
	}))
	t.Cleanup(apiServer.Close)

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: apiServer.Certificate().Raw})
	if err := os.WriteFile(caCertPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	parsedURL, err := url.Parse(apiServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(parsedURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"GATEWAY_CLASS":                         "isolated",
		"GATEWAY_PROFILE":                       "isolated",
		"GATEWAY_ID":                            "gw-cache-1",
		"K8S_NAMESPACE":                         "octogee",
		"OCTOGEE_API_SA_TOKEN_PATH":             projectedTokPath,
		"KUBERNETES_SERVICE_HOST":               host,
		"KUBERNETES_SERVICE_PORT_HTTPS":         port,
		"KUBERNETES_CA_CERT_PATH":               caCertPath,
		"KUBERNETES_SERVICE_ACCOUNT_TOKEN_PATH": reviewerTokPath,
	}
	getenv := func(k string) string { return env[k] }

	const callers = 24
	var wg sync.WaitGroup
	allDone := make(chan struct{})
	errs := make(chan error, callers)
	oks := make(chan bool, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := IsValidGatewayInternalAuth(t.Context(), "header.eyJpc3MiOiJrdWJlcm5ldGVzIn0.sig", InternalAuthOptions{
				Getenv: getenv,
			})
			errs <- err
			oks <- ok
		}()
	}
	go func() {
		wg.Wait()
		close(allDone)
	}()

	select {
	case <-started:
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancelDone := make(chan error, 1)
		go func() {
			_, cErr := IsValidGatewayInternalAuth(cancelCtx, "header.eyJpc3MiOiJrdWJlcm5ldGVzIn0.sig", InternalAuthOptions{
				Getenv: getenv,
			})
			cancelDone <- cErr
		}()
		cancel()
		if cErr := <-cancelDone; !errors.Is(cErr, context.Canceled) {
			close(release)
			t.Fatalf("expected cancelled caller to receive context.Canceled, got %v", cErr)
		}
		close(release)
	case <-allDone:
		close(release)
	}
	<-allDone
	close(errs)
	close(oks)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent IsValidGatewayInternalAuth error: %v", err)
		}
	}
	for ok := range oks {
		if !ok {
			t.Fatal("expected concurrent IsValidGatewayInternalAuth to succeed")
		}
	}
	if got := rpcCalls.Load(); got != 1 {
		t.Fatalf("expected 24 concurrent opts.Reviewer==nil calls to coalesce into 1 TokenReview RPC, got %d", got)
	}

	for range 10 {
		ok, err := IsValidGatewayInternalAuth(t.Context(), "header.eyJpc3MiOiJrdWJlcm5ldGVzIn0.sig", InternalAuthOptions{
			Getenv: getenv,
		})
		if err != nil || !ok {
			t.Fatalf("sequential cached IsValidGatewayInternalAuth failed: ok=%v err=%v", ok, err)
		}
	}
	if got := rpcCalls.Load(); got != 1 {
		t.Fatalf("expected sequential opts.Reviewer==nil calls to hit default reviewer cache (1 total RPC), got %d", got)
	}
}

func TestTokenReviewerFlushIsolatesInFlightAndTTLRefreshBoundsOrder(t *testing.T) {
	dir := t.TempDir()
	reviewerTokPath := filepath.Join(dir, "reviewer-sa-token")
	caCertPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(reviewerTokPath, []byte("reviewer-bearer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caCertPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	var clockMu sync.Mutex
	now := time.Unix(1_800_000_000, 0).UTC()
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	readNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	// Part 1: Flush() must clear in-flight entries so post-Flush callers start a fresh TokenReview,
	// and completing pre-Flush flights must not delete replacement post-Flush flights.
	var flushCalls atomic.Int32
	call1Started := make(chan struct{})
	releaseCall1 := make(chan struct{})
	call2Started := make(chan struct{})
	releaseCall2 := make(chan struct{})

	flushReviewer := NewTokenReviewer(K8sReviewerOptions{
		ReviewerTokenPath: reviewerTokPath,
		CAPath:            caCertPath,
		Now:               readNow,
		CacheTTL:          30 * time.Second,
		CacheMaxEntries:   2,
		Transport: func(_ context.Context, _ TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
			n := flushCalls.Add(1)
			sa := "octogee-gw-post-flush"
			switch n {
			case 1:
				sa = "octogee-gw-pre-flush"
				close(call1Started)
				<-releaseCall1
			case 2:
				close(call2Started)
				<-releaseCall2
			}
			return TokenReviewHTTPResponse{
				Status: http.StatusOK,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{TokenReviewAudience},
						"user": map[string]any{
							"username": "system:serviceaccount:octogee:" + sa,
						},
					},
				},
			}, nil
		},
	})

	type outcome struct {
		res ReviewResult
		err error
	}
	preCh := make(chan outcome, 1)
	go func() {
		res, err := flushReviewer.Review(t.Context(), "jwt-flush-token")
		preCh <- outcome{res: res, err: err}
	}()
	<-call1Started

	flushReviewer.Flush()

	postCh1 := make(chan outcome, 1)
	go func() {
		res, err := flushReviewer.Review(t.Context(), "jwt-flush-token")
		postCh1 <- outcome{res: res, err: err}
	}()

	// If Flush() did not clear flights, postCh1 would block waiting on Call 1 instead of starting Call 2!
	select {
	case <-call2Started:
	case <-time.After(2 * time.Second):
		close(releaseCall1)
		close(releaseCall2)
		t.Fatal("post-Flush Review joined stale pre-Flush flight instead of starting a fresh TokenReview")
	}

	// Complete pre-Flush Call 1 while post-Flush Call 2 is still in flight.
	close(releaseCall1)
	preOut := <-preCh
	if preOut.err != nil || preOut.res.SAName != "octogee-gw-pre-flush" {
		close(releaseCall2)
		t.Fatalf("unexpected pre-Flush outcome: %+v", preOut)
	}

	// A second post-Flush caller arriving after Call 1 finished must coalesce onto still-running Call 2
	// (proving Call 1 did not delete Call 2 from flights).
	postCh2 := make(chan outcome, 1)
	go func() {
		res, err := flushReviewer.Review(t.Context(), "jwt-flush-token")
		postCh2 <- outcome{res: res, err: err}
	}()
	// Wait until postCh2 is waiting on Call 2 before releasing Call 2.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flushReviewer.mu.Lock()
		inFlight := flushReviewer.flights != nil && len(flushReviewer.flights) == 1
		flushReviewer.mu.Unlock()
		if inFlight {
			break
		}
	}
	close(releaseCall2)

	for i, ch := range []chan outcome{postCh1, postCh2} {
		out := <-ch
		if out.err != nil || out.res.SAName != "octogee-gw-post-flush" {
			t.Fatalf("post-Flush caller %d expected post-flush result, got %+v", i+1, out)
		}
	}
	if got := flushCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 TokenReview RPCs (1 pre-Flush + 1 post-Flush), got %d", got)
	}

	// Part 2: Repeated TTL expirations of the same token must deduplicate r.order and preserve LRU eviction order.
	var ttlCalls atomic.Int32
	ttlReviewer := NewTokenReviewer(K8sReviewerOptions{
		ReviewerTokenPath: reviewerTokPath,
		CAPath:            caCertPath,
		Now:               readNow,
		CacheTTL:          30 * time.Second,
		CacheMaxEntries:   2,
		Transport: func(_ context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
			ttlCalls.Add(1)
			tok := req.Body["spec"].(map[string]any)["token"].(string)
			return TokenReviewHTTPResponse{
				Status: http.StatusOK,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{TokenReviewAudience},
						"user": map[string]any{
							"username": "system:serviceaccount:octogee:sa-" + tok,
						},
					},
				},
			}, nil
		},
	})

	// Refresh tok-A across 25 consecutive TTL expirations, with tok-B inserted earlier than the final tok-A refresh.
	for i := range 25 {
		if _, err := ttlReviewer.Review(t.Context(), "tok-A"); err != nil {
			t.Fatalf("tok-A review %d: %v", i, err)
		}
		if i == 23 {
			advance(10 * time.Second)
			if _, err := ttlReviewer.Review(t.Context(), "tok-B"); err != nil {
				t.Fatalf("tok-B review: %v", err)
			}
			advance(25 * time.Second) // tok-A expired (35s old), tok-B still valid (25s old)
		} else if i < 23 {
			advance(31 * time.Second)
		}
	}
	// Now cache holds {tok-B (25s old), tok-A (0s old)} with maxEntries=2.
	ttlReviewer.mu.Lock()
	orderLen := len(ttlReviewer.order)
	ttlReviewer.mu.Unlock()
	if orderLen > 2 {
		t.Fatalf("expected order slice length <= maxEntries (2) after 25 TTL expirations, got %d", orderLen)
	}

	// Inserting tok-C must evict older tok-B, NOT freshly refreshed tok-A!
	callsBeforeC := ttlCalls.Load()
	if _, err := ttlReviewer.Review(t.Context(), "tok-C"); err != nil {
		t.Fatalf("tok-C review: %v", err)
	}
	if _, err := ttlReviewer.Review(t.Context(), "tok-A"); err != nil {
		t.Fatalf("tok-A post-eviction review: %v", err)
	}
	if got := ttlCalls.Load() - callsBeforeC; got != 1 {
		t.Fatalf("expected tok-C to evict older tok-B while keeping freshly refreshed tok-A cached (1 RPC for tok-C, 0 for tok-A), got %d RPCs", got)
	}
}
