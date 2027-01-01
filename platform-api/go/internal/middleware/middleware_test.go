package middleware

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type mockTenantStore struct {
	roots       map[string]*platformstate.GatewayRoot
	saToRoot    map[string]*platformstate.GatewayRoot
	users       map[string]*platformstate.PlatformUserRecord
	slugUsers   map[string]*platformstate.PlatformUserRecord
	gwUsers     map[string][]platformstate.PlatformUserRecord
	fleet       map[string]*platformstate.FleetRegistryRecord
	vmLookup    map[string]string
	inboundMig  map[string]bool
	assignments map[string]*platformstate.GatewayAssignment
	denials     []string
	heldAccess  string
	saErr       error
	slugErr     error
}

func (m *mockTenantStore) GetGatewayRoot(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return m.roots[gwID], nil
}

func (m *mockTenantStore) FindGatewayRootByServiceAccountName(_ context.Context, sa string) (*platformstate.GatewayRoot, error) {
	return m.saToRoot[sa], m.saErr
}

func (m *mockTenantStore) GetFleetRegistry(_ context.Context, gwID string) (*platformstate.FleetRegistryRecord, error) {
	return m.fleet[gwID], nil
}

func (m *mockTenantStore) FindVMRuntimeByInstanceID(_ context.Context, instID string) (string, map[string]any, error) {
	gwID := m.vmLookup[instID]
	if gwID == "" {
		return "", nil, nil
	}
	var home map[string]any
	if f := m.fleet[gwID]; f != nil {
		home = f.VMHome
	}
	return gwID, home, nil
}

func (m *mockTenantStore) GetUser(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return m.users[uid], nil
}

func (m *mockTenantStore) FindUserBySlug(_ context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return m.slugUsers[slug], m.slugErr
}

func (m *mockTenantStore) ListUsersByGateway(_ context.Context, gwID string) ([]platformstate.PlatformUserRecord, error) {
	return m.gwUsers[gwID], nil
}

func (m *mockTenantStore) HasRunningInboundMigration(_ context.Context, uid, gwID string) (bool, error) {
	return m.inboundMig[uid+":"+gwID], nil
}

func (m *mockTenantStore) GetAssignment(_ context.Context, gwID, uid string) (*platformstate.GatewayAssignment, error) {
	if m.assignments == nil {
		return nil, nil
	}
	return m.assignments[gwID+":"+uid], nil
}

func (m *mockTenantStore) ReadHeldBuilderGitAccess(_ context.Context, _ BoundTenant, _, _ string) (string, error) {
	if m.heldAccess != "" {
		return m.heldAccess, nil
	}
	return "ordinary", nil
}

func (m *mockTenantStore) RecordAccessDenial(_ context.Context, _ int64, _ string, _ *string, reason string, _ map[string]any) error {
	m.denials = append(m.denials, reason)
	return nil
}

func makeWellFormedJWT(issuer string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + issuer + `","sub":"system:serviceaccount:octogee:octogee-gw-gw1"}`))
	sig := base64.RawURLEncoding.EncodeToString([]byte("signature-bytes-1234567890"))
	return hdr + "." + pay + "." + sig
}

// Enforcement must decide on the tenant that binding derived from the caller's token and on the request it passed along.
func TestTenantBindingFeedsEnforcement(t *testing.T) {
	u1 := platformstate.PlatformUserRecord{UID: "u1", Slug: new("alice"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}
	store := &mockTenantStore{
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: &u1.UID, BuilderSlug: u1.Slug},
			"gw2": {GatewayID: "gw2", DesiredStatus: "running", GatewayClass: "shared"},
		},
		users:     map[string]*platformstate.PlatformUserRecord{"u1": &u1, "u2": {UID: "u2", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw2"}}},
		slugUsers: map[string]*platformstate.PlatformUserRecord{"alice": &u1},
		gwUsers:   map[string][]platformstate.PlatformUserRecord{"gw1": {u1}},
	}
	h := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
		Store: store, Namespace: "octogee", Metrics: server.NewMetrics(),
		Reviewer: func(context.Context, string, ...ReviewOptions) (ExtendedReviewResult, error) {
			return ExtendedReviewResult{ReviewResult: k8sauth.ReviewResult{
				Authenticated: true, SAName: "octogee-gw-gw1", Namespace: "octogee", Audiences: []string{k8sauth.TenantBindingAudience},
				PodName: "octogee-gateway-gw1-0", PodUID: "pod-uid-1",
			}}, nil
		},
	}, NewTenantEnforcementMiddleware(TenantEnforcementOptions{Store: store}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	})))
	for _, tc := range []struct {
		name, method, path, body string
		anonymous                bool
		want                     int
	}{
		{"no caller token", http.MethodPost, "/internal/fleet/user-snapshot", `{"gatewayId":"gw1"}`, true, http.StatusForbidden},
		{"own gateway and user", http.MethodPost, "/internal/fleet/user-snapshot", `{"gatewayId":"gw1","uid":"u1"}`, false, http.StatusOK},
		{"another gateway", http.MethodPost, "/internal/fleet/user-snapshot", `{"gatewayId":"gw2","uid":"u1"}`, false, http.StatusForbidden},
		{"no gateway named", http.MethodPost, "/internal/fleet/workspace-access", `{}`, false, http.StatusOK},
		{"another gateway's workspaces", http.MethodPost, "/internal/fleet/workspace-access", `{"gatewayId":"gw2"}`, false, http.StatusForbidden},
		{"another gateway's user without a slug", http.MethodPost, "/internal/fleet/set-provisioning-status", `{"uid":"u2"}`, false, http.StatusForbidden},
		{"platform route", http.MethodGet, "/internal/platform/users/u1", "", false, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if !tc.anonymous {
				req.Header.Set(k8sauth.K8sSATokenHeader, makeWellFormedJWT("kubernetes/serviceaccount"))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want || tc.want == http.StatusOK && rec.Body.String() != tc.body {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

func TestInternalUpstreamProxyStripsAndSignsVerifiedTenant(t *testing.T) {
	routes, err := ParseInternalUpstreamRoutes(`[{"prefix":"/internal/product-hooks","upstream":"http://product-api.octogee.svc:3002/base","policy":"self-scoped-gateway"}]`)
	if err != nil {
		t.Fatalf("parse routes failed: %v", err)
	}
	var capturedHeader, capturedSig, capturedPath string
	var strippedExtra bool
	proxyMW, err := NewInternalUpstreamProxyMiddleware(InternalUpstreamProxyOptions{
		Routes:     routes,
		SigningKey: "super-secret-signing-key",
		Now:        func() time.Time { return time.Unix(1700000123, 0) },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedHeader = r.Header.Get(VerifiedTenantHeader)
			capturedSig = r.Header.Get(VerifiedTenantSigHeader)
			capturedPath = r.URL.Path
			strippedExtra = r.Header.Get("x-octogee-verified-tenant-spoof") == "" &&
				r.Header.Get(k8sauth.K8sSATokenHeader) == "" &&
				r.Header.Get(k8sauth.GatewayCredentialTokenHeader) == "" &&
				r.Header.Get(k8sauth.SidecarBrokerTokenHeader) == "" &&
				r.Header.Get("x-octogee-vm-home-token") == "" &&
				r.Header.Get("x-octogee-vm-user-identity-token") == ""
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header: http.Header{
					"Content-Type":                {"application/json"},
					"Access-Control-Allow-Origin": {"https://client.example"},
					"Set-Cookie":                  {"first=1", "second=2"},
					"Connection":                  {"close"},
				},
				Body: io.NopCloser(strings.NewReader(`{"proxied":true}`)),
			}, nil
		}),
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	if err != nil {
		t.Fatalf("proxy init failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/internal/product-hooks/run?x=1", strings.NewReader(`{"hello":"world"}`))
	req.Header.Set(VerifiedTenantHeader, "spoofed")
	req.Header.Set("x-octogee-verified-tenant-spoof", "bad")
	req.Header.Set(k8sauth.K8sSATokenHeader, "secret-jwt")
	req.Header.Set(k8sauth.GatewayCredentialTokenHeader, "secret-gw-cred-jwt")
	req.Header.Set(k8sauth.SidecarBrokerTokenHeader, "secret-sidecar-jwt")
	req.Header.Set("x-octogee-vm-home-token", "fixture")
	req.Header.Set("x-octogee-vm-user-identity-token", "fixture")
	ctx := WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"})
	rec := httptest.NewRecorder()
	rec.Header().Set("Access-Control-Allow-Origin", "https://client.example")
	rec.Header().Set("Set-Cookie", "previous=1")
	rec.Header().Set("X-Content-Type-Options", "nosniff")
	proxyMW.ServeHTTP(rec, req.WithContext(ctx))
	if !slices.Equal(rec.Header().Values("Access-Control-Allow-Origin"), []string{"https://client.example"}) ||
		!slices.Equal(rec.Header().Values("Set-Cookie"), []string{"first=1", "second=2"}) ||
		rec.Header().Get("Connection") != "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("upstream response did not replace only its own end-to-end headers")
	}

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 from upstream, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strippedExtra {
		t.Fatalf("expected spoofed verified-tenant and k8s token headers to be stripped")
	}
	if capturedPath != "/base/internal/product-hooks/run" {
		t.Fatalf("unexpected upstream path: %s", capturedPath)
	}
	mac := hmac.New(sha256.New, []byte("super-secret-signing-key"))
	_, _ = mac.Write([]byte(capturedHeader))
	expectedSig := hex.EncodeToString(mac.Sum(nil))
	if capturedSig != expectedSig {
		t.Fatalf("HMAC signature mismatch: got %s want %s", capturedSig, expectedSig)
	}
}

func TestGatewayCredentialAuthAndGCEIssuerDispatch(t *testing.T) {
	store := &mockTenantStore{
		roots:    map[string]*platformstate.GatewayRoot{"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "shared"}},
		vmLookup: map[string]string{"1234567890123456789": "gw1"},
	}
	srv, _, sign := signingFixture(t)
	file := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	const clusterIssuer = "https://container.googleapis.com/v1/projects/example/locations/region/clusters/fixture"
	for _, issuer := range []string{"https://accounts.google.com", clusterIssuer} {
		t.Run(issuer, func(t *testing.T) {
			const email = "gw-vm@example.iam.gserviceaccount.com"
			tokens := map[string]string{}
			audiences := map[string]string{}
			for credential, audience := range map[string]string{"tenant": k8sauth.TenantBindingAudience, "gateway": k8sauth.GatewayCredentialTokenAudience, "elsewhere": k8sauth.GatewayCredentialTokenAudience, "sidecar": k8sauth.SidecarBrokerTokenAudience} {
				id := "1234567890123456789"
				if credential == "elsewhere" {
					id = "1234567890123456790"
				}
				claims := map[string]any{
					"iss": issuer, "aud": audience, "exp": time.Now().Add(time.Hour).Unix(), "email": email, "email_verified": true,
					"google": map[string]any{"compute_engine": map[string]any{"project_id": "example", "zone": "us-central1-a", "instance_id": id, "instance_name": "vm-" + id}},
				}
				if issuer == clusterIssuer {
					tokens[credential] = makeWellFormedJWT(issuer) + credential
				} else {
					tokens[credential] = strings.Join(sign(claims), ".")
				}
				audiences[tokens[credential]] = audience
			}
			kube := k8sauth.KubernetesTokenReviewerOptions{
				ReviewerTokenPath: file, CAPath: file, Transport: func(_ context.Context, req k8sauth.TokenReviewHTTPRequest) (k8sauth.TokenReviewHTTPResponse, error) {
					if issuer != clusterIssuer {
						t.Fatal("wrong issuer dispatched to Kubernetes")
					}
					spec := req.Body["spec"].(map[string]any)
					token := spec["token"].(string)
					pod, uid := "octogee-gateway-gw1-0", "pod-1"
					if token == tokens["elsewhere"] {
						pod, uid = "octogee-gateway-gw1-1", "pod-2"
					}
					user := map[string]any{"username": "system:serviceaccount:gateway-fixture:octogee-gw-gw1", "extra": map[string]any{"authentication.kubernetes.io/pod-name": []any{pod}, "authentication.kubernetes.io/pod-uid": []any{uid}}}
					status := map[string]any{"authenticated": true, "audiences": []any{audiences[token]}, "user": user}
					return k8sauth.TokenReviewHTTPResponse{Status: 200, Body: map[string]any{"status": status}}, nil
				}}
			vm := &GCEIdentityReviewerOptions{Namespace: "gateway-fixture", ProjectID: "example", ServiceAccountEmail: email, HTTPClient: srv.Client(), JWKSURL: srv.URL}
			reviewers := NewGatewayIdentityReviewers(kube, vm)
			for _, test := range []struct {
				path, header, audience string
				reviewer               Reviewer
				credential             string
				want                   int
			}{
				{"/internal/fleet/assigned-users", k8sauth.GatewayCredentialTokenHeader, k8sauth.GatewayCredentialTokenAudience, reviewers.Gateway, "gateway", 200},
				{"/internal/fleet/assigned-users", k8sauth.GatewayCredentialTokenHeader, k8sauth.GatewayCredentialTokenAudience, reviewers.Gateway, "bad-tenant", 403},
				{"/internal/fleet/assigned-users", k8sauth.GatewayCredentialTokenHeader, k8sauth.GatewayCredentialTokenAudience, reviewers.Gateway, "sidecar", 403},
				{"/internal/fleet/assigned-users", k8sauth.GatewayCredentialTokenHeader, k8sauth.GatewayCredentialTokenAudience, reviewers.Gateway, "elsewhere", 403},
				{"/internal/fleet/computer-home/commit", k8sauth.SidecarBrokerTokenHeader, k8sauth.SidecarBrokerTokenAudience, reviewers.Sidecar, "sidecar", 200},
				{"/internal/fleet/computer-home/commit", k8sauth.SidecarBrokerTokenHeader, k8sauth.SidecarBrokerTokenAudience, reviewers.Sidecar, "gateway", 403},
			} {
				next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					bound, ok := BoundTenantFromContext(r.Context())
					if !ok || bound.GatewayID != "gw1" || issuer == "https://accounts.google.com" && bound.PodName != GatewayVmPodName("gw1", "1234567890123456789") {
						t.Fatal("lost gateway identity")
					}
					w.WriteHeader(200)
				})
				protected := NewGatewayCredentialAuthMiddleware(GatewayCredentialAuthOptions{Reviewer: test.reviewer, TokenHeader: test.header, Audience: test.audience, Store: store, Namespace: "gateway-fixture"}, next)
				var diagnostic bytes.Buffer
				bound := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{Logger: servicelogger.New("fixture", servicelogger.WithWriter(&diagnostic)), Reviewer: reviewers.Tenant, Store: store, Namespace: "gateway-fixture", Metrics: server.NewMetrics()}, protected)
				req := httptest.NewRequest(http.MethodPost, test.path, nil)
				if test.credential == "bad-tenant" {
					req.Header.Set(k8sauth.K8sSATokenHeader, tokens["gateway"])
				} else {
					req.Header.Set(k8sauth.K8sSATokenHeader, tokens["tenant"])
				}
				req.Header.Set(test.header, tokens[test.credential])
				rec := httptest.NewRecorder()
				bound.ServeHTTP(rec, req)
				if test.credential == "bad-tenant" {
					reason := "kubernetes-unverified"
					if issuer == "https://accounts.google.com" {
						reason = "gce-audience"
					}
					msg := diagnostic.String()
					if !strings.Contains(msg, reason) || strings.Contains(msg, req.URL.Path) || strings.Contains(msg, tokens["gateway"]) || strings.Contains(msg, email) {
						t.Fatal("missing or unbounded identity diagnostic")
					}
				}
				if rec.Code != test.want {
					t.Fatalf("%s %s returned %d want %d", test.path, test.credential, rec.Code, test.want)
				}
			}
		})
	}
}

func TestVMTenantRuntimeUsesCurrentFleetInstance(t *testing.T) {
	for _, test := range []struct{ runtime, instance, want string }{
		{"gce-vm", "123", "gw1"}, {"gce-vm", "former", ""}, {"cluster", "123", ""}, {"", "123", ""},
	} {
		row := &platformstate.FleetRegistryRecord{GatewayID: "gw1", Runtime: &test.runtime, VM: map[string]any{"instanceId": test.instance}, VMHome: map[string]any{"checkpointRequestedAt": 1}}
		id, home := vmTenantRuntime(row, "123")
		if id != test.want || id != "" && !HomeCheckpointOutstanding(home) || id == "" && home != nil {
			t.Fatalf("unexpected mapping for %q %q", test.runtime, test.instance)
		}
	}
}

func TestUserIdentityBrokerHandler(t *testing.T) {
	h := NewUserIdentityBrokerHandler(UserIdentityBrokerOptions{
		VerifyToken: func(_ context.Context, tok string) (AuthUser, error) {
			if tok == "good-bearer" {
				return AuthUser{UID: "u1"}, nil
			}
			return AuthUser{}, context.Canceled
		},
		LoadUser: func(_ context.Context, uid string) (map[string]any, error) {
			return map[string]any{"uid": uid, "name": "Alice"}, nil
		},
		GatewayLimiter: NewRateLimiter(10, time.Minute, nil, nil),
		UserLimiter:    NewRateLimiter(10, time.Minute, nil, nil),
	})

	req := httptest.NewRequest(http.MethodPost, "/verify", strings.NewReader(`{"gatewayId":"gw1"}`))
	req.Header.Set("Authorization", "Bearer good-bearer")
	req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "gw1"}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on user-identity verify, got %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["uid"] != "u1" {
		t.Fatalf("unexpected verify response: %+v", out)
	}
}

func TestInternalUpstreamRouteTimeoutValidationAndOverride(t *testing.T) {
	for _, invalid := range []string{
		`[{"prefix":"/internal/slow","upstream":"http://product-api.octogee.svc:3002","policy":"self-scoped-gateway","timeoutMs":-1}]`,
		`[{"prefix":"/internal/slow","upstream":"http://product-api.octogee.svc:3002","policy":"self-scoped-gateway","timeoutMs":999}]`,
		`[{"prefix":"/internal/slow","upstream":"http://product-api.octogee.svc:3002","policy":"self-scoped-gateway","timeoutMs":300001}]`,
	} {
		if _, err := ParseInternalUpstreamRoutes(invalid); err == nil {
			t.Fatalf("expected error for invalid timeoutMs route %s", invalid)
		}
	}

	routes, err := ParseInternalUpstreamRoutes(`[
		{"prefix":"/internal/slow","upstream":"http://product-api.octogee.svc:3002","policy":"self-scoped-gateway","timeoutMs":1000},
		{"prefix":"/internal/fast","upstream":"http://product-api.octogee.svc:3002","policy":"self-scoped-gateway"}
	]`)
	if err != nil {
		t.Fatalf("expected valid routes, got %v", err)
	}

	proxyMW, err := NewInternalUpstreamProxyMiddleware(InternalUpstreamProxyOptions{
		Routes:     routes,
		SigningKey: "super-secret-signing-key",
		Timeout:    40 * time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-time.After(100 * time.Millisecond):
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				}, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}),
	}, nil)
	if err != nil {
		t.Fatalf("proxy init failed: %v", err)
	}

	gwCtx := WithBoundTenant(context.Background(), BoundTenant{Kind: "gateway", GatewayID: "gw1"})

	// Route with timeoutMs=1000 exceeds the 40ms default timeout without being truncated by http.Client.Timeout.
	recSlow := httptest.NewRecorder()
	proxyMW.ServeHTTP(recSlow, httptest.NewRequest(http.MethodPost, "/internal/slow/ask", strings.NewReader(`{}`)).WithContext(gwCtx))
	if recSlow.Code != http.StatusOK {
		t.Fatalf("expected 200 for route with timeoutMs override, got %d: %s", recSlow.Code, recSlow.Body.String())
	}

	// Route without timeoutMs uses the 40ms default and returns 504 upstream_timeout.
	recFast := httptest.NewRecorder()
	proxyMW.ServeHTTP(recFast, httptest.NewRequest(http.MethodPost, "/internal/fast/ask", strings.NewReader(`{}`)).WithContext(gwCtx))
	if recFast.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 for route using default timeout, got %d: %s", recFast.Code, recFast.Body.String())
	}
}

func TestGCEIdentityJWKSSingleflightAndNegativeLookupCooldown(t *testing.T) {
	for name, clock := range map[string]func() time.Time{
		"system clock": nil, "its own clock": func() time.Time { return time.Now().Add(-48 * time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const email = "gw-vm@example.iam.gserviceaccount.com"
				keys := []jwk{publicJWK("valid-k", signingKey())}
				var fetches atomic.Int32
				release := make(chan struct{})
				now := clock
				if now == nil {
					now = time.Now
				}
				reviewer := NewGCEIdentityReviewer(GCEIdentityReviewerOptions{
					Audience: k8sauth.TenantBindingAudience, ProjectID: "example", ServiceAccountEmail: email, Namespace: "octogee", JWKSURL: "https://jwks.example/certs", Now: clock,
					HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						fetches.Add(1)
						<-release
						raw, err := json.Marshal(map[string]any{"keys": keys})
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, err
					})},
				})
				review := func(kid string, key *rsa.PrivateKey, want bool) {
					t.Helper()
					res, err := reviewer(t.Context(), signJWT(t, kid, key, map[string]any{
						"iss": "https://accounts.google.com", "aud": k8sauth.TenantBindingAudience, "exp": now().Add(time.Hour).Unix(), "email": email, "email_verified": true,
						"google": map[string]any{"compute_engine": map[string]any{"project_id": "example", "zone": "us-central1-a", "instance_id": "12345", "instance_name": "vm-12345"}},
					}))
					if err != nil || res.Authenticated != want {
						t.Errorf("%s: authenticated %v, %v, want %v", kid, res.Authenticated, err, want)
					}
				}
				wantFetches := func(want int32) {
					t.Helper()
					if got := fetches.Load(); got != want {
						t.Fatalf("key set fetched %d times, want %d", got, want)
					}
				}

				// Concurrent lookups of unknown keys share one fetch.
				var lookups sync.WaitGroup
				for i := range 16 {
					lookups.Go(func() { review(fmt.Sprintf("unknown-%d", i), otherSigningKey(), false) })
				}
				synctest.Wait()
				close(release)
				lookups.Wait()
				wantFetches(1)

				// For 15 seconds another unknown key fetches nothing, and a known one still works.
				time.Sleep(15*time.Second - time.Nanosecond)
				keys = append(keys, publicJWK("rotated-k", otherSigningKey()))
				review("rotated-k", otherSigningKey(), false)
				review("valid-k", signingKey(), true)
				wantFetches(1)
				time.Sleep(time.Nanosecond)
				review("rotated-k", otherSigningKey(), true)
				wantFetches(2)
			})
		})
	}
}

func TestSharedGatewayTenantEnforcementRequiresServingAssignment(t *testing.T) {
	slug := "alice"
	user := platformstate.PlatformUserRecord{
		UID:     "u1",
		Slug:    &slug,
		Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "shared-a"},
	}
	store := &mockTenantStore{
		roots: map[string]*platformstate.GatewayRoot{
			"shared-a": {GatewayID: "shared-a", DesiredStatus: "running", GatewayClass: "shared"},
		},
		users:       map[string]*platformstate.PlatformUserRecord{"u1": &user},
		slugUsers:   map[string]*platformstate.PlatformUserRecord{"alice": &user},
		gwUsers:     map[string][]platformstate.PlatformUserRecord{"shared-a": {user}},
		assignments: map[string]*platformstate.GatewayAssignment{},
	}
	h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{Store: store}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	sharedCtx := WithBoundTenant(context.Background(), BoundTenant{Kind: "gateway", GatewayID: "shared-a", OwnerUID: ""})

	check := func(state string, seeded bool, want int) {
		t.Helper()
		if seeded {
			store.assignments["shared-a:u1"] = &platformstate.GatewayAssignment{GatewayID: "shared-a", UID: "u1", Slug: "alice", State: state}
		} else {
			delete(store.assignments, "shared-a:u1")
		}
		for _, body := range []string{`{"uid":"u1"}`, `{"slug":"alice"}`} {
			req := httptest.NewRequest(http.MethodPost, "/internal/probe", strings.NewReader(body)).WithContext(sharedCtx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("state=%q seeded=%v body=%s: got %d, want %d: %s", state, seeded, body, rec.Code, want, rec.Body.String())
			}
		}
	}

	check("", false, http.StatusForbidden)
	check("serving", true, http.StatusOK)
	check("quiescing", true, http.StatusForbidden)
	check("migrating", true, http.StatusForbidden)

	// Flush-source and migration-handoff routes must remain reachable while a
	// source shared assignment is quiescing, while still denying migrating targets.
	for _, route := range []string{
		"/internal/gitea/http-token",
		"/internal/gitea/ensure-project-coach-repo",
		"/internal/fleet/blob/upload-url",
		"/internal/fleet/blob/manifest/write-url",
		"/internal/fleet/prestop-flush",
	} {
		for _, tc := range []struct {
			state string
			want  int
		}{
			{"serving", http.StatusOK},
			{"quiescing", http.StatusOK},
			{"migrating", http.StatusForbidden},
		} {
			store.assignments["shared-a:u1"] = &platformstate.GatewayAssignment{GatewayID: "shared-a", UID: "u1", Slug: "alice", State: tc.state}
			for _, body := range []string{`{"uid":"u1"}`, `{"slug":"alice"}`} {
				req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body)).WithContext(sharedCtx)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.want {
					t.Fatalf("route=%s state=%q body=%s: got %d, want %d: %s", route, tc.state, body, rec.Code, tc.want, rec.Body.String())
				}
			}
		}
	}
}

func TestTenantEnforcementNormalizesSelfScopedAndFinalCheckpointRoutes(t *testing.T) {
	h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{Store: &mockTenantStore{}}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		name   string
		tenant BoundTenant
		path   string
		want   int
	}{
		{"self-scoped uppercase and trailing slash", BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u1"}, "/internal/BYOK/agent-usage-status/", http.StatusOK},
		{"agent-imports uppercase prefix", BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u1"}, "/internal/Agent-Imports/records/abc", http.StatusOK},
		{"final-checkpoint uppercase and trailing slash", BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u1", FinalHomeCheckpoint: true}, "/internal/fleet/computer-home/COMMIT/", http.StatusOK},
		{"retired binding still denies non-final route", BoundTenant{Kind: "gateway", GatewayID: "gw-1", OwnerUID: "u1", FinalHomeCheckpoint: true}, "/internal/fleet/computer-home/DOWNLOAD-URL/", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{}`)).WithContext(WithBoundTenant(context.Background(), tc.tenant))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s = %d, want %d: %s", tc.path, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestTenantBindingAndCredentialAuthAcrossIsolatedGatewayNamespace(t *testing.T) {
	owner := "u1"
	store := &mockTenantStore{
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", OwnerUID: &owner},
		},
	}

	// Gateway SA from isolated gateway namespace is accepted; platform actors from
	// the gateway namespace are strictly rejected; unknown namespaces are rejected.
	gwInIsolated, err := MapSAToTenantWithGatewayNamespace(t.Context(), store, ServiceAccountIdentity{
		Namespace: "octogee-gateways",
		SAName:    "octogee-gw-gw1",
		PodUID:    "pod-1",
	}, "octogee", "octogee-gateways")
	if err != nil || !gwInIsolated.Attached || gwInIsolated.Tenant.Kind != "gateway" || gwInIsolated.Tenant.GatewayID != "gw1" {
		t.Fatalf("expected isolated-ns gateway SA to bind, got %+v err=%v", gwInIsolated, err)
	}

	platformInIsolated, err := MapSAToTenantWithGatewayNamespace(t.Context(), store, ServiceAccountIdentity{
		Namespace: "octogee-gateways",
		SAName:    "octogee-api",
	}, "octogee", "octogee-gateways")
	if err != nil || platformInIsolated.Attached || platformInIsolated.Result != BindingNSMismatch {
		t.Fatalf("expected platform SA in gateway namespace to be rejected with ns_mismatch, got %+v err=%v", platformInIsolated, err)
	}

	platformInControl, err := MapSAToTenantWithGatewayNamespace(t.Context(), store, ServiceAccountIdentity{
		Namespace: "octogee",
		SAName:    "octogee-api",
	}, "octogee", "octogee-gateways")
	if err != nil || !platformInControl.Attached || platformInControl.Tenant.Kind != "platform" || platformInControl.Tenant.Actor != "octogee-api" {
		t.Fatalf("expected platform SA in control-plane namespace to bind, got %+v err=%v", platformInControl, err)
	}

	gwInRogue, err := MapSAToTenantWithGatewayNamespace(t.Context(), store, ServiceAccountIdentity{
		Namespace: "other-ns",
		SAName:    "octogee-gw-gw1",
		PodUID:    "pod-1",
	}, "octogee", "octogee-gateways")
	if err != nil || gwInRogue.Attached || gwInRogue.Result != BindingNSMismatch {
		t.Fatalf("expected rogue namespace to be rejected with ns_mismatch, got %+v err=%v", gwInRogue, err)
	}

	// End-to-end primary + secondary gateway-credential middleware check.
	tokenA := makeWellFormedJWT("isolated-primary")
	tokenB := makeWellFormedJWT("isolated-cred")
	tokenCross := makeWellFormedJWT("isolated-cross")
	reviewer := func(_ context.Context, tok string, _ ...ReviewOptions) (ExtendedReviewResult, error) {
		switch tok {
		case tokenA:
			return ExtendedReviewResult{Authenticated: true, Namespace: "octogee-gateways", SAName: "octogee-gw-gw1", PodName: "octogee-gateway-gw1-0", PodUID: "pod-1", Audiences: []string{k8sauth.TenantBindingAudience}}, nil
		case tokenB:
			return ExtendedReviewResult{Authenticated: true, Namespace: "octogee-gateways", SAName: "octogee-gw-gw1", PodName: "octogee-gateway-gw1-0", PodUID: "pod-1", Audiences: []string{k8sauth.GatewayCredentialTokenAudience}}, nil
		case tokenCross:
			return ExtendedReviewResult{Authenticated: true, Namespace: "octogee", SAName: "octogee-gw-gw1", PodName: "octogee-gateway-gw1-0", PodUID: "pod-1", Audiences: []string{k8sauth.GatewayCredentialTokenAudience}}, nil
		default:
			return ExtendedReviewResult{Authenticated: false}, nil
		}
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cred := NewGatewayCredentialAuthMiddleware(GatewayCredentialAuthOptions{
		Reviewer:         reviewer,
		Store:            store,
		Namespace:        "octogee",
		GatewayNamespace: "octogee-gateways",
	}, next)
	chain := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
		Reviewer:         reviewer,
		Store:            store,
		Namespace:        "octogee",
		GatewayNamespace: "octogee-gateways",
		Metrics:          server.NewMetrics(),
	}, cred)

	reqOK := httptest.NewRequest(http.MethodPost, "/internal/fleet/assigned-users", nil)
	reqOK.Header.Set(k8sauth.K8sSATokenHeader, tokenA)
	reqOK.Header.Set(k8sauth.GatewayCredentialTokenHeader, tokenB)
	recOK := httptest.NewRecorder()
	chain.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("isolated gateway primary+cred tokens: got %d, want 200", recOK.Code)
	}

	// Mixing a primary token from octogee-gateways with a credential token from octogee must fail closed.
	reqMix := httptest.NewRequest(http.MethodPost, "/internal/fleet/assigned-users", nil)
	reqMix.Header.Set(k8sauth.K8sSATokenHeader, tokenA)
	reqMix.Header.Set(k8sauth.GatewayCredentialTokenHeader, tokenCross)
	recMix := httptest.NewRecorder()
	chain.ServeHTTP(recMix, reqMix)
	if recMix.Code != http.StatusForbidden {
		t.Fatalf("cross-namespace token pair: got %d, want 403", recMix.Code)
	}
}

func TestMiddlewaresReadGatewayNamespaceEnvWithExplicitNamespace(t *testing.T) {
	t.Setenv("GATEWAY_NAMESPACE", "control-plane-gateways")
	owner := "u1"
	store := &mockTenantStore{
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", OwnerUID: &owner},
		},
	}
	tokenPrimary := makeWellFormedJWT("env-primary")
	tokenCred := makeWellFormedJWT("env-cred")
	reviewer := func(_ context.Context, tok string, _ ...ReviewOptions) (ExtendedReviewResult, error) {
		switch tok {
		case tokenPrimary:
			return ExtendedReviewResult{Authenticated: true, Namespace: "control-plane-gateways", SAName: "octogee-gw-gw1", PodName: "octogee-gateway-gw1-0", PodUID: "pod-1", Audiences: []string{k8sauth.TenantBindingAudience}}, nil
		case tokenCred:
			return ExtendedReviewResult{Authenticated: true, Namespace: "control-plane-gateways", SAName: "octogee-gw-gw1", PodName: "octogee-gateway-gw1-0", PodUID: "pod-1", Audiences: []string{k8sauth.GatewayCredentialTokenAudience}}, nil
		default:
			return ExtendedReviewResult{Authenticated: false}, nil
		}
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, ok := BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "gateway" || bound.GatewayID != "gw1" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	// Both middlewares receive an explicit opts.Namespace and omit opts.GatewayNamespace;
	// both must still pick up GATEWAY_NAMESPACE from the environment.
	cred := NewGatewayCredentialAuthMiddleware(GatewayCredentialAuthOptions{
		Reviewer:  reviewer,
		Store:     store,
		Namespace: "control-plane",
	}, next)
	chain := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
		Reviewer:  reviewer,
		Store:     store,
		Namespace: "control-plane",
		Metrics:   server.NewMetrics(),
	}, cred)

	req := httptest.NewRequest(http.MethodPost, "/internal/fleet/assigned-users", nil)
	req.Header.Set(k8sauth.K8sSATokenHeader, tokenPrimary)
	req.Header.Set(k8sauth.GatewayCredentialTokenHeader, tokenCred)
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected GATEWAY_NAMESPACE env to apply with explicit opts.Namespace, got %d", rec.Code)
	}
}

func TestRejectGCESidecarBrokerBlocksMetadataTokensOnSidecarWhileAdmittingK8sAndTenant(t *testing.T) {
	t.Setenv("OCTOGEE_REJECT_GCE_SIDECAR_BROKER", "true")
	store := &mockTenantStore{
		roots:    map[string]*platformstate.GatewayRoot{"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "shared"}},
		vmLookup: map[string]string{"1234567890123456789": "gw1"},
	}
	jwksBody, err := json.Marshal(map[string]any{"keys": []jwk{publicJWK("k", signingKey())}})
	if err != nil {
		t.Fatal(err)
	}
	jwksClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(jwksBody)),
			}, nil
		}),
	}
	sign := func(claims map[string]any) string { return signJWT(t, "k", signingKey(), claims) }
	file := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(file, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	const email = "gw-vm@example.iam.gserviceaccount.com"
	const clusterIssuer = "https://container.googleapis.com/v1/projects/example/locations/region/clusters/fixture"

	gceClaims := func(aud string) map[string]any {
		return map[string]any{
			"iss": "https://accounts.google.com", "aud": aud, "exp": time.Now().Add(time.Hour).Unix(),
			"email": email, "email_verified": true,
			"google": map[string]any{"compute_engine": map[string]any{
				"project_id": "example", "zone": "us-central1-a", "instance_id": "1234567890123456789", "instance_name": "vm-1234567890123456789",
			}},
		}
	}
	gceTenantTok := sign(gceClaims(k8sauth.TenantBindingAudience))
	gceGatewayTok := sign(gceClaims(k8sauth.GatewayCredentialTokenAudience))
	gceSidecarTok := sign(gceClaims(k8sauth.SidecarBrokerTokenAudience))
	k8sTenantTok := makeWellFormedJWT(clusterIssuer) + "tenant"
	k8sSidecarTok := makeWellFormedJWT(clusterIssuer) + "sidecar"

	k8sCalls := 0
	kube := k8sauth.KubernetesTokenReviewerOptions{
		ReviewerTokenPath: file,
		CAPath:            file,
		Transport: func(_ context.Context, req k8sauth.TokenReviewHTTPRequest) (k8sauth.TokenReviewHTTPResponse, error) {
			k8sCalls++
			spec := req.Body["spec"].(map[string]any)
			tok := spec["token"].(string)
			aud := k8sauth.TenantBindingAudience
			if tok == k8sSidecarTok {
				aud = k8sauth.SidecarBrokerTokenAudience
			}
			return k8sauth.TokenReviewHTTPResponse{
				Status: 200,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{aud},
						"user": map[string]any{
							"username": "system:serviceaccount:gateway-fixture:octogee-gw-gw1",
							"extra": map[string]any{
								"authentication.kubernetes.io/pod-name": []any{"octogee-gateway-gw1-0"},
								"authentication.kubernetes.io/pod-uid":  []any{"pod-1"},
							},
						},
					},
				},
			}, nil
		},
	}
	vm := &GCEIdentityReviewerOptions{
		Namespace:           "gateway-fixture",
		ProjectID:           "example",
		ServiceAccountEmail: email,
		HTTPClient:          jwksClient,
		JWKSURL:             "https://jwks.example.internal/certs",
	}
	newChain := func() http.Handler {
		reviewers := NewGatewayIdentityReviewers(kube, vm)
		return NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
			Reviewer:  reviewers.Tenant,
			Store:     store,
			Namespace: "gateway-fixture",
			Metrics:   server.NewMetrics(),
		}, NewBrokerRouteAuth(reviewers, GatewayCredentialAuthOptions{
			Store:     store,
			Namespace: "gateway-fixture",
		}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))
	}
	chain := newChain()
	const homeHeader = "x-octogee-vm-home-token"
	const homePath = "/internal/fleet/computer-home/"
	const homeAudience = "octogee-api-vm-home"
	homeToken := sign(gceClaims(homeAudience))
	other := gceClaims(homeAudience)
	otherVM := other["google"].(map[string]any)["compute_engine"].(map[string]any)
	otherVM["instance_id"], otherVM["instance_name"] = "1234567890123456790", "vm-1234567890123456790"
	otherToken := sign(other)

	check := func(path, tenant string, want int, headers ...string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set(k8sauth.K8sSATokenHeader, tenant)
		for i := 0; i < len(headers); i += 2 {
			req.Header.Add(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s: got %d, want %d", path, rec.Code, want)
		}
	}
	const connector = "/internal/connectors/access-token"
	const runtime = "/internal/fleet/vm-runtime"
	const restore = homePath + "download-url"
	const identityHeader = "x-octogee-vm-user-identity-token"
	const identityAudience = "octogee-api-vm-user-identity"
	proof := sign(gceClaims(identityAudience))
	other["aud"] = identityAudience
	check(UserIdentityBrokerPath, gceTenantTok, 200, identityHeader, proof)
	check(UserIdentityBrokerPath, gceTenantTok, 403, identityHeader, sign(other))
	for _, bad := range []string{homeToken, gceGatewayTok, gceSidecarTok} {
		check(UserIdentityBrokerPath, gceTenantTok, 403, identityHeader, bad)
	}
	for _, header := range []string{homeHeader, identityHeader, k8sauth.SidecarBrokerTokenHeader, k8sauth.GatewayCredentialTokenHeader} {
		check(UserIdentityBrokerPath, gceTenantTok, 403, identityHeader, proof, header, proof)
	}
	check(UserIdentityBrokerPath, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	for _, route := range []string{connector, runtime, restore} {
		check(route, gceTenantTok, 403, identityHeader, proof)
	}
	for _, op := range []string{"download-url", "checkpoint-url", "commit", "prune"} {
		check(homePath+op, gceTenantTok, 200, homeHeader, homeToken)
	}
	check(restore, gceTenantTok, 403)
	check(restore, gceTenantTok, 403, homeHeader, otherToken)
	check(restore, gceTenantTok, 403, homeHeader, gceGatewayTok)
	check(restore, gceTenantTok, 403, homeHeader, gceSidecarTok)
	check(restore, gceTenantTok, 403, homeHeader, k8sSidecarTok)
	check(restore, gceTenantTok, 403, homeHeader, homeToken, homeHeader, homeToken)
	check(restore, gceTenantTok, 403, homeHeader, homeToken, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(restore, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(connector, gceTenantTok, 403, homeHeader, homeToken)
	check(runtime, gceTenantTok, 403, homeHeader, homeToken)
	check(runtime, gceTenantTok, 403, k8sauth.GatewayCredentialTokenHeader, gceGatewayTok, homeHeader, homeToken)
	const agentIdentity = "/internal/openclaw/activity/agent-identity"
	otherSidecar := gceClaims(k8sauth.SidecarBrokerTokenAudience)
	otherSidecarVM := otherSidecar["google"].(map[string]any)["compute_engine"].(map[string]any)
	otherSidecarVM["instance_id"], otherSidecarVM["instance_name"] = "1234567890123456790", "vm-1234567890123456790"
	// Without explicit compat opt-in, OCTOGEE_REJECT_GCE_SIDECAR_BROKER=true rejects all sidecar routes.
	check(connector, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(agentIdentity, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(runtime, gceTenantTok, 200, k8sauth.GatewayCredentialTokenHeader, gceGatewayTok)
	if k8sCalls != 0 {
		t.Fatalf("expected no Kubernetes TokenReview calls for VM credentials, got %d", k8sCalls)
	}
	check(connector, k8sTenantTok, 200, k8sauth.SidecarBrokerTokenHeader, k8sSidecarTok)
	check(UserIdentityBrokerPath, k8sTenantTok, 200, k8sauth.SidecarBrokerTokenHeader, k8sSidecarTok)
	check(UserIdentityBrokerPath, k8sTenantTok, 403, identityHeader, proof)

	// With explicit compat opt-in, unmigrated sidecar routes admit verified GCE sidecar JWTs
	// while routes with dedicated VM-only proofs still reject them.
	t.Setenv("OCTOGEE_ALLOW_GCE_UNMIGRATED_SIDECAR_ROUTES", "true")
	chain = newChain()
	check(connector, gceTenantTok, 200, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(agentIdentity, gceTenantTok, 200, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(agentIdentity, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceGatewayTok)
	check(agentIdentity, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, sign(otherSidecar))
	check(restore, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(UserIdentityBrokerPath, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)

	// During an API-first rollout, old agents still use the sidecar audience.
	t.Setenv("OCTOGEE_REJECT_GCE_SIDECAR_BROKER", "false")
	t.Setenv("OCTOGEE_ALLOW_GCE_UNMIGRATED_SIDECAR_ROUTES", "false")
	chain = newChain()
	check(restore, gceTenantTok, 200, k8sauth.SidecarBrokerTokenHeader, gceSidecarTok)
	check(restore, gceTenantTok, 403, k8sauth.SidecarBrokerTokenHeader, gceGatewayTok)
}
