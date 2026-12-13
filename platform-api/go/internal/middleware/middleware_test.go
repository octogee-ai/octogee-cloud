package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type mockTenantStore struct {
	roots      map[string]*platformstate.GatewayRoot
	saToRoot   map[string]*platformstate.GatewayRoot
	users      map[string]*platformstate.PlatformUserRecord
	slugUsers  map[string]*platformstate.PlatformUserRecord
	gwUsers    map[string][]platformstate.PlatformUserRecord
	fleet      map[string]*platformstate.FleetRegistryRecord
	vmLookup   map[string]string
	inboundMig map[string]bool
	denials    []string
	heldAccess string
}

func (m *mockTenantStore) GetGatewayRoot(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return m.roots[gwID], nil
}

func (m *mockTenantStore) FindGatewayRootByServiceAccountName(_ context.Context, sa string) (*platformstate.GatewayRoot, error) {
	return m.saToRoot[sa], nil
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
	return m.slugUsers[slug], nil
}

func (m *mockTenantStore) ListUsersByGateway(_ context.Context, gwID string) ([]platformstate.PlatformUserRecord, error) {
	return m.gwUsers[gwID], nil
}

func (m *mockTenantStore) HasRunningInboundMigration(_ context.Context, uid, gwID string) (bool, error) {
	return m.inboundMig[uid+":"+gwID], nil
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

func TestTenantBindingAndEnforcement(t *testing.T) {
	owner := "u1"
	slug := "alice"
	store := &mockTenantStore{
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: &owner, BuilderSlug: &slug},
			"gw2": {GatewayID: "gw2", DesiredStatus: "running", GatewayClass: "shared"},
		},
		users: map[string]*platformstate.PlatformUserRecord{
			"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
			"u2": {UID: "u2", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw2"}},
		},
		slugUsers: map[string]*platformstate.PlatformUserRecord{
			"alice": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
		},
		gwUsers: map[string][]platformstate.PlatformUserRecord{
			"gw1": {{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}},
		},
	}

	metrics := server.NewMetrics()
	reviewer := func(_ context.Context, jwt string, _ ...ReviewOptions) (ExtendedReviewResult, error) {
		if strings.Contains(jwt, "platform") {
			return ExtendedReviewResult{
				ReviewResult: k8sauth.ReviewResult{
					Authenticated: true,
					SAName:        "octogee-product-api",
					Namespace:     "octogee",
					Audiences:     []string{k8sauth.TenantBindingAudience},
				},
			}, nil
		}
		return ExtendedReviewResult{
			ReviewResult: k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        "octogee-gw-gw1",
				Namespace:     "octogee",
				Audiences:     []string{k8sauth.TenantBindingAudience},
				PodName:       "octogee-gateway-gw1-0",
				PodUID:        "pod-uid-1",
			},
		}, nil
	}

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := BoundTenantFromContext(r.Context())
		server.WriteJSON(w, http.StatusOK, map[string]any{"bound": b})
	})

	enforced := NewTenantEnforcementMiddleware(TenantEnforcementOptions{
		Store: store,
		ReadFlowGateway: func(_ context.Context, flowID string) (string, error) {
			if flowID == "flow1" {
				return "gw1", nil
			}
			return "gw2", nil
		},
	}, okHandler)
	boundMW := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
		Reviewer:  reviewer,
		Store:     store,
		Namespace: "octogee",
		Metrics:   metrics,
	}, enforced)

	recMissing := httptest.NewRecorder()
	boundMW.ServeHTTP(recMissing, httptest.NewRequest(http.MethodPost, "/internal/fleet/user-snapshot", strings.NewReader(`{"gatewayId":"gw1"}`)))
	if recMissing.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when missing SA token, got %d", recMissing.Code)
	}

	gwJWT := makeWellFormedJWT("kubernetes/serviceaccount")
	reqMatch := httptest.NewRequest(http.MethodPost, "/internal/fleet/user-snapshot", strings.NewReader(`{"gatewayId":"gw1","uid":"u1"}`))
	reqMatch.Header.Set(k8sauth.K8sSATokenHeader, gwJWT)
	reqMatch.Header.Set("Content-Type", "application/json")
	recMatch := httptest.NewRecorder()
	boundMW.ServeHTTP(recMatch, reqMatch)
	if recMatch.Code != http.StatusOK {
		t.Fatalf("expected 200 for matching gateway & uid, got %d: %s", recMatch.Code, recMatch.Body.String())
	}

	reqCrossGw := httptest.NewRequest(http.MethodPost, "/internal/fleet/user-snapshot", strings.NewReader(`{"gatewayId":"gw2","uid":"u1"}`))
	reqCrossGw.Header.Set(k8sauth.K8sSATokenHeader, gwJWT)
	reqCrossGw.Header.Set("Content-Type", "application/json")
	recCrossGw := httptest.NewRecorder()
	boundMW.ServeHTTP(recCrossGw, reqCrossGw)
	if recCrossGw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-gateway mismatch, got %d", recCrossGw.Code)
	}

	reqForeignUID := httptest.NewRequest(http.MethodPost, "/internal/fleet/set-provisioning-status", strings.NewReader(`{"uid":"u2"}`))
	reqForeignUID.Header.Set(k8sauth.K8sSATokenHeader, gwJWT)
	reqForeignUID.Header.Set("Content-Type", "application/json")
	recForeignUID := httptest.NewRecorder()
	boundMW.ServeHTTP(recForeignUID, reqForeignUID)
	if recForeignUID.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign uid, got %d", recForeignUID.Code)
	}

	reqPlatform := httptest.NewRequest(http.MethodPost, "/internal/fleet/user-snapshot", strings.NewReader(`{"gatewayId":"gw1"}`))
	reqPlatform.Header.Set(k8sauth.K8sSATokenHeader, gwJWT)
	reqPlatform.Header.Set("Content-Type", "application/json")
	_ = reqPlatform

	reqPlatOnly := httptest.NewRequest(http.MethodGet, "/internal/platform/users/u1", nil)
	reqPlatOnly.Header.Set(k8sauth.K8sSATokenHeader, gwJWT)
	recPlatDeny := httptest.NewRecorder()
	boundMW.ServeHTTP(recPlatDeny, reqPlatOnly)
	if recPlatDeny.Code != http.StatusForbidden {
		t.Fatalf("expected gateway caller denied from platform-only route, got %d", recPlatDeny.Code)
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
			strippedExtra = r.Header.Get("x-octogee-verified-tenant-spoof") == "" && r.Header.Get(k8sauth.K8sSATokenHeader) == ""
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"proxied":true}`)),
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
	ctx := WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"})
	rec := httptest.NewRecorder()
	proxyMW.ServeHTTP(rec, req.WithContext(ctx))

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
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	_ = priv

	store := &mockTenantStore{
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated"},
		},
		vmLookup: map[string]string{"12345": "gw1"},
	}
	k8sRev := func(_ context.Context, _ string, _ ...ReviewOptions) (ExtendedReviewResult, error) {
		return ExtendedReviewResult{
			ReviewResult: k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        "octogee-gw-gw1",
				Namespace:     "octogee",
				Audiences:     []string{k8sauth.GatewayCredentialTokenAudience},
				PodName:       "octogee-gateway-gw1-0",
				PodUID:        "pod-1",
			},
		}, nil
	}
	gceRev := NewGCEIdentityReviewer(GCEIdentityReviewerOptions{
		Audience:            k8sauth.TenantBindingAudience,
		ProjectID:           "example",
		ServiceAccountEmail: "gw-vm@example.iam.gserviceaccount.com",
		Namespace:           "octogee",
		Verify: func(_ context.Context, _, _ string) (map[string]any, error) {
			return map[string]any{
				"iss":            "https://accounts.google.com",
				"email":          "gw-vm@example.iam.gserviceaccount.com",
				"email_verified": true,
				"google": map[string]any{
					"compute_engine": map[string]any{
						"project_id":    "example",
						"zone":          "us-central1-a",
						"instance_id":   "12345",
						"instance_name": "vm-12345",
					},
				},
			}, nil
		},
	})
	dispatcher := NewIssuerDispatchingReviewer(k8sRev, gceRev)
	gceRes, err := dispatcher(context.Background(), makeWellFormedJWT("https://accounts.google.com"))
	if err != nil || !gceRes.Authenticated || gceRes.ComputeInstance == nil || gceRes.ComputeInstance.InstanceID != "12345" {
		t.Fatalf("expected GCE review success, got %+v err=%v", gceRes, err)
	}

	credMW := NewGatewayCredentialAuthMiddleware(GatewayCredentialAuthOptions{
		Reviewer:  k8sRev,
		Store:     store,
		Namespace: "octogee",
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	validTok := strings.Repeat("a", 20) + "." + strings.Repeat("b", 20) + "." + strings.Repeat("c", 20)
	reqGood := httptest.NewRequest(http.MethodPost, "/internal/fleet/assigned-users", nil)
	reqGood.Header.Set(k8sauth.GatewayCredentialTokenHeader, validTok)
	ctx := WithBoundTenant(reqGood.Context(), BoundTenant{
		Kind:      "gateway",
		GatewayID: "gw1",
		SAName:    "octogee-gw-gw1",
		PodName:   "octogee-gateway-gw1-0",
		PodUID:    "pod-1",
	})
	recGood := httptest.NewRecorder()
	credMW.ServeHTTP(recGood, reqGood.WithContext(ctx))
	if recGood.Code != http.StatusOK {
		t.Fatalf("expected 200 on exact pod credential match, got %d", recGood.Code)
	}

	reqBadPod := httptest.NewRequest(http.MethodPost, "/internal/fleet/assigned-users", nil)
	reqBadPod.Header.Set(k8sauth.GatewayCredentialTokenHeader, validTok)
	ctxWrongPod := WithBoundTenant(reqBadPod.Context(), BoundTenant{
		Kind:      "gateway",
		GatewayID: "gw1",
		SAName:    "octogee-gw-gw1",
		PodName:   "octogee-gateway-gw1-99",
		PodUID:    "pod-99",
	})
	recBadPod := httptest.NewRecorder()
	credMW.ServeHTTP(recBadPod, reqBadPod.WithContext(ctxWrongPod))
	if recBadPod.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when pod mismatch on credential auth, got %d", recBadPod.Code)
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
