package adminapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type fakeWatchClient struct {
	mu      sync.Mutex
	subs    map[string]chan platformstate.WatchEvent
	records map[string][]map[string]any
}

func newFakeWatchClient() *fakeWatchClient {
	return &fakeWatchClient{
		subs:    map[string]chan platformstate.WatchEvent{},
		records: map[string][]map[string]any{},
	}
}

func (f *fakeWatchClient) Watch(ctx context.Context, req platformstate.WatchRequest, _ platformstate.WatchOptions) (*WatchSubscriptionHandle, error) {
	f.mu.Lock()
	ch := make(chan platformstate.WatchEvent, 16)
	errs := make(chan error, 4)
	snap := append([]map[string]any(nil), f.records[req.Aggregate]...)
	f.subs[req.Aggregate] = ch
	f.mu.Unlock()

	subCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(ch)
		defer close(errs)
		ch <- platformstate.WatchEvent{Kind: platformstate.WatchEventSnapshot, Records: snap}
		<-subCtx.Done()
	}()

	return &WatchSubscriptionHandle{
		Events: ch,
		Errors: errs,
		Close: func() {
			cancel()
			<-done
		},
	}, nil
}

func (f *fakeWatchClient) pushChange(aggregate string, ch platformstate.WatchChange) {
	f.mu.Lock()
	target := f.subs[aggregate]
	f.mu.Unlock()
	if target != nil {
		target <- platformstate.WatchEvent{
			Kind:    platformstate.WatchEventChanges,
			Changes: []platformstate.WatchChange{ch},
		}
	}
}

type fakeUserLookup struct {
	users map[string]*platformstate.PlatformUserRecord
}

func (f fakeUserLookup) GetUserRecord(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return f.users[uid], nil
}

type fakeProvisioningClient struct{}

func (fakeProvisioningClient) GetProvisioning(_ context.Context, uid string) (map[string]any, error) {
	if uid == "missing" {
		return nil, nil
	}
	return map[string]any{"uid": uid, "ready": true}, nil
}

func (fakeProvisioningClient) GetProvisioningEvents(_ context.Context, _ string) ([]any, error) {
	return []any{map[string]any{"type": "ready"}}, nil
}

func (fakeProvisioningClient) RetryProvisioning(_ context.Context, uid string, _ *int, key string) (map[string]any, error) {
	return map[string]any{"uid": uid, "retried": true, "idempotencyKey": key}, nil
}

func (fakeProvisioningClient) ListProvisionings(_ context.Context, _ map[string]string) (map[string]any, error) {
	return map[string]any{"items": []any{map[string]any{"uid": "u1"}}}, nil
}

type fakeLogsSource struct{}

func (fakeLogsSource) List(_ context.Context, filter, _ string, _ int, _ string) ([]any, string, error) {
	return []any{
		map[string]any{"timestamp": "2026-12-13T12:00:00Z", "severity": "INFO", "jsonPayload": map[string]any{"message": "booted", "service": "glm-controller"}},
	}, "", nil
}

func generateTestOperatorKeys(t *testing.T) (privPEM string, pubPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519: %v", err)
	}
	privBytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal priv: %v", err)
	}
	pubBytes, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("marshal pub: %v", err)
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privBytes}))
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubBytes}))
	return privPEM, pubPEM
}

func signTestRS256JWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	clBytes, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(clBytes)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign rsa: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestHealthMetricsCORSAuthAndRateLimit(t *testing.T) {
	fixtureKey := t.Name()
	privPEM, pubPEM := generateTestOperatorKeys(t)
	pubKey, err := k8sauth.ParseOperatorPublicKey(pubPEM)
	if err != nil {
		t.Fatalf("parse pub: %v", err)
	}

	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa: %v", err)
	}
	jwksBody, _ := json.Marshal(map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"kid": "k1",
				"alg": "RS256",
				"use": "sig",
				"n":   base64.RawURLEncoding.EncodeToString(rsaPriv.PublicKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaPriv.PublicKey.E)).Bytes()),
			},
		},
	})
	jwksClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"max-age=300"}},
				Body:       io.NopCloser(bytes.NewReader(jwksBody)),
			}, nil
		}),
	}

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	opProv := NewOperatorKeyIdentityProvider(pubKey, "octogee-fleet", nil, nowFn)
	oidcProv, err := NewJWKSOIDCIdentityProvider(JWKSOIDCOptions{
		Issuer:     "https://issuer.example",
		Audience:   "admin-ui",
		JWKSURI:    "https://issuer.example/jwks.json",
		HTTPClient: jwksClient,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("oidc prov: %v", err)
	}
	combined, err := CombineIdentityProviders(opProv, oidcProv)
	if err != nil {
		t.Fatalf("combine: %v", err)
	}

	adminRole := "admin"
	userRole := "user"
	metrics := NewMetricsRegistry()
	metrics.RecordReconcile(true, now.UnixMilli())
	metrics.RecordGatewayHealth([]GatewayHealthSample{{GatewayID: "gw-1", AvailableReplicas: 1}})

	srv := NewServer(ServerDeps{
		Identity:           combined,
		InternalServiceKey: fixtureKey,
		UserAuthLookup: fakeUserLookup{users: map[string]*platformstate.PlatformUserRecord{
			"admin-uid":     {UID: "admin-uid", Role: &adminRole},
			"normal-uid":    {UID: "normal-uid", Role: &userRole},
			"suspended-uid": {UID: "suspended-uid", Role: &adminRole, AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"}},
		}},
		Metrics: metrics,
		LeaderStatus: func() leader.Status {
			return leader.Status{IsLeader: true, Identity: "pod-1", HolderIdentity: "pod-1", LeaseName: "glm-controller-leader"}
		},
		AllowedOrigins:     []string{"https://app.example.com"},
		AllowLocalOrigins:  true,
		AdminRateLimitMax:  3,
		ProvisioningClient: fakeProvisioningClient{},
		LogsSource:         fakeLogsSource{},
		Namespace:          "octogee-ns",
		Now:                nowFn,
	})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"role":"leader"`) {
		t.Fatalf("unexpected /healthz response: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `glm_reconcile_total{result="ok"} 1`) {
		t.Fatalf("unexpected /metrics response: %d %s", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodOptions, "/api/admin/provisioning", nil)
	req.Header.Set("Origin", "http://localhost:4322")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 204 || rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:4322" ||
		rec.Header().Get("Access-Control-Max-Age") != "3600" ||
		strings.Contains(strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers")), "x-internal-service-key") {
		t.Fatalf("unexpected CORS preflight: %d %+v", rec.Code, rec.Header())
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/provisioning", nil))
	if rec.Code != 401 {
		t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
	}
	if rec.Header().Get("X-Fleet-Controller-Role") != "leader" || rec.Header().Get("X-Fleet-Controller-Leader") != "pod-1" {
		t.Fatalf("missing leader headers: %+v", rec.Header())
	}

	aud := "octogee-fleet"
	opToken, err := k8sauth.SignOperatorToken(k8sauth.SignOperatorTokenOptions{
		Subject:       "chris",
		PrivateKeyPEM: privPEM,
		Audience:      &aud,
		Now:           nowFn,
	})
	if err != nil {
		t.Fatalf("sign operator token: %v", err)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/admin/users/u1/provisioning", nil)
	req.Header.Set("Authorization", "Bearer "+opToken)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ready":true`) {
		t.Fatalf("unexpected operator provisioning response: %d %s", rec.Code, rec.Body.String())
	}

	adminJWT := signTestRS256JWT(t, rsaPriv, "k1", map[string]any{
		"iss": "https://issuer.example", "aud": "admin-ui", "sub": "admin-uid", "exp": now.Add(time.Hour).Unix(),
	})
	normalJWT := signTestRS256JWT(t, rsaPriv, "k1", map[string]any{
		"iss": "https://issuer.example", "aud": "admin-ui", "sub": "normal-uid", "exp": now.Add(time.Hour).Unix(),
	})
	suspJWT := signTestRS256JWT(t, rsaPriv, "k1", map[string]any{
		"iss": "https://issuer.example", "aud": "admin-ui", "sub": "suspended-uid", "exp": now.Add(time.Hour).Unix(),
	})

	for _, tc := range []struct {
		name   string
		tok    string
		status int
	}{
		{"admin", adminJWT, 200},
		{"normal", normalJWT, 403},
		{"suspended", suspJWT, 403},
	} {
		req = httptest.NewRequest(http.MethodGet, "/api/admin/provisioning", nil)
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s expected %d, got %d: %s", tc.name, tc.status, rec.Code, rec.Body.String())
		}
	}

	req = httptest.NewRequest(http.MethodPost, "/api/admin/users/u1/provisioning/retry?dryRun=true", nil)
	req.Header.Set("X-Internal-Service-Key", fixtureKey)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("X-Internal-Service-Key must be rejected with 401, got %d %s", rec.Code, rec.Body.String())
	}

	dryRunOpToken, err := k8sauth.SignOperatorToken(k8sauth.SignOperatorTokenOptions{
		Subject:       "ops-retry",
		PrivateKeyPEM: privPEM,
		Audience:      &aud,
		Now:           nowFn,
	})
	if err != nil {
		t.Fatalf("sign dry-run operator token: %v", err)
	}
	for i := 0; i < 4; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/admin/users/u1/provisioning/retry?dryRun=true", nil)
		req.Header.Set("Authorization", "Bearer "+dryRunOpToken)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if i < 3 {
			if rec.Code != 200 || rec.Header().Get(AdminAPICapabilitiesHeader) != AdminAPIDryRunCapability ||
				!strings.Contains(rec.Body.String(), `"dryRun":true`) {
				t.Fatalf("dry-run expected 200, got %d %s", rec.Code, rec.Body.String())
			}
		} else if rec.Code != 429 {
			t.Fatalf("expected 429 rate limit on 4th operator call, got %d", rec.Code)
		}
	}

	for _, tc := range []struct {
		token string
		code  int
	}{{adminJWT, 200}, {normalJWT, 403}, {suspJWT, 403}} {
		req = httptest.NewRequest(http.MethodGet, "/api/admin/logs?follow=false", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("logs access status %d, want %d", rec.Code, tc.code)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/api/admin/logs?gateway=gw-1&follow=false", nil)
	req.Header.Set("Authorization", "Bearer "+opToken)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"message":"booted"`) || !strings.Contains(rec.Body.String(), `"service":"cowboy"`) {
		t.Fatalf("unexpected /logs response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestStateChangesAndFleetEventsSSE(t *testing.T) {
	watchClient := newFakeWatchClient()
	watchClient.records["builders"] = []map[string]any{
		{"uid": "u1", "slug": "alice", "admitted": true},
		{"uid": "u2", "slug": "bob", "admitted": true},
		{"uid": "u3", "slug": "carol", "admitted": true},
	}

	feed := NewStateChangeFeed(nil, nil, StateChangeFeedOptions{
		EpochID:      "ep1",
		WatchClient:  watchClient,
		PrimeTimeout: 2 * time.Second,
	})
	defer feed.Close()

	hub := NewFleetEventHub(nil, watchClient, 50*time.Millisecond, nil, time.Now)
	defer hub.Close()

	srv := NewServer(ServerDeps{
		Identity:    stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil),
		WatchClient: watchClient,
		StateFeed:   feed,
		FleetEvents: hub,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/admin/state-changes?aggregates=builders&limit=2", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("snapshot page 1 status %d: %s", rec.Code, rec.Body.String())
	}
	var page1 StateChangesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page1); err != nil {
		t.Fatalf("unmarshal page1: %v", err)
	}
	if len(page1.Items) != 2 || !page1.HasMore || page1.NextCursor == nil || !strings.HasPrefix(*page1.NextCursor, "s:ep1:") {
		t.Fatalf("unexpected page1: %+v", page1)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/admin/state-changes?aggregates=builders&limit=2&after="+*page1.NextCursor, nil)
	req.Header.Set("Authorization", "Bearer fixture")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var page2 StateChangesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page2); err != nil {
		t.Fatalf("unmarshal page2: %v", err)
	}
	if len(page2.Items) != 1 || page2.HasMore || page2.NextCursor == nil || !strings.HasPrefix(*page2.NextCursor, "c:ep1:") {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	watchClient.pushChange("builders", platformstate.WatchChange{
		Type:   platformstate.WatchChangeModified,
		Key:    "u2",
		Record: map[string]any{"uid": "u2", "slug": "bob-updated", "admitted": true},
	})
	deadline := time.Now().Add(time.Second)
	var delta StateChangesResponse
	for time.Now().Before(deadline) {
		req = httptest.NewRequest(http.MethodGet, "/api/admin/state-changes?aggregates=builders&after="+*page2.NextCursor, nil)
		req.Header.Set("Authorization", "Bearer fixture")
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		_ = json.Unmarshal(rec.Body.Bytes(), &delta)
		if len(delta.Items) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(delta.Items) != 1 || delta.Items[0].Key != "u2" {
		t.Fatalf("expected delta item u2, got %+v", delta)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/admin/state-changes?aggregates=builders&after=c:oldep:5", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var staleResp StateChangesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &staleResp)
	if !staleResp.SnapshotRequired {
		t.Fatalf("expected snapshotRequired=true for stale epoch cursor, got %+v", staleResp)
	}

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	var oneConn net.Listener = &singleConnListener{conn: serverConn}
	go func() {
		_ = http.Serve(oneConn, srv.Handler())
	}()

	sseReq, _ := http.NewRequest(http.MethodGet, "http://pipe/api/admin/fleet-events?once=1", nil)
	sseReq.Header.Set("Authorization", "Bearer fixture")
	if err := sseReq.Write(clientConn); err != nil {
		t.Fatalf("write sse req: %v", err)
	}
	reader := bufio.NewReader(clientConn)
	resp, err := http.ReadResponse(reader, sseReq)
	if err != nil {
		t.Fatalf("read sse resp: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected sse headers: %d %+v", resp.StatusCode, resp.Header)
	}

	readLine := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			readLine <- sc.Text()
		}
		close(readLine)
	}()

	time.Sleep(50 * time.Millisecond)
	watchClient.pushChange("builders", platformstate.WatchChange{
		Type:   platformstate.WatchChangeModified,
		Key:    "u1",
		Record: map[string]any{"uid": "u1", "slug": "alice", "admitted": true},
	})

	var gotReady, gotChanged bool
	timeout := time.After(2 * time.Second)
	for !gotChanged {
		select {
		case line, ok := <-readLine:
			if !ok {
				goto doneSSE
			}
			if line == "event: ready" {
				gotReady = true
			}
			if line == "event: changed" {
				gotChanged = true
			}
		case <-timeout:
			t.Fatalf("timed out waiting for SSE changed event (gotReady=%v)", gotReady)
		}
	}
doneSSE:
	if !gotReady || !gotChanged {
		t.Fatalf("expected ready and changed events, got ready=%v changed=%v", gotReady, gotChanged)
	}
}

func TestBuilderOwnerRebuildAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa: %v", err)
	}
	jwksBody, _ := json.Marshal(map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(rsaPriv.PublicKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaPriv.PublicKey.E)).Bytes()),
			},
		},
	})
	jwksClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(jwksBody)),
			}, nil
		}),
	}
	oidcProv, err := NewJWKSOIDCIdentityProvider(JWKSOIDCOptions{
		Issuer: "https://owner.example", Audience: "owner-ui", JWKSURI: "https://owner.example/jwks.json",
		HTTPClient: jwksClient, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("oidc prov: %v", err)
	}
	ownerJWT := signTestRS256JWT(t, rsaPriv, "k1", map[string]any{
		"iss": "https://owner.example", "aud": "owner-ui", "sub": "customer-1", "exp": now.Add(time.Hour).Unix(),
	})

	operatorProv := IdentityProviderFunc{
		IssuerList: []string{"https://operator.example"},
		Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil
		},
	}
	combinedProv, err := CombineIdentityProviders(oidcProv, operatorProv)
	if err != nil {
		t.Fatalf("combine: %v", err)
	}
	operatorJWT := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://operator.example"}`)) + ".sig"

	srv := NewServer(ServerDeps{
		Identity:           combinedProv,
		InternalServiceKey: "k",
		WatchClient:        newFakeWatchClient(),
		ReviewBuilderOwnerProduct: func(_ context.Context, token string) (bool, error) {
			return token == "valid-product-sa-jwt", nil
		},
		Now: nowFn,
	})

	req := httptest.NewRequest(http.MethodGet, "/internal/builder-owner-rebuild/source", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("expected 401 without headers, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/internal/builder-owner-rebuild/source", nil)
	req.Header.Set("X-Octogee-Owner-Rebuild-Service", "bad-product-jwt")
	req.Header.Set("Authorization", "Bearer "+ownerJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 for untrusted product SA, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/internal/builder-owner-rebuild/prepare?dryRun=true", strings.NewReader(`{"source":"s"}`))
	req.Header.Set("X-Octogee-Owner-Rebuild-Service", "valid-product-sa-jwt")
	req.Header.Set("Authorization", "Bearer "+ownerJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("expected 503 when store is nil after passing owner rebuild auth, got %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/admin/state-changes?aggregates=nope", nil)
	req.Header.Set("Authorization", "Bearer "+operatorJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 invalid aggregate, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/admin/logs?follow=false", nil)
	req.Header.Set("X-Internal-Service-Key", "k")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("internal credential must be rejected with 401, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/admin/logs?unknown=1", nil)
	req.Header.Set("Authorization", "Bearer "+operatorJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 unknown log param, got %d", rec.Code)
	}
}

type singleConnListener struct {
	mu   sync.Mutex
	conn net.Conn
	used bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.used {
		return nil, io.EOF
	}
	l.used = true
	return l.conn, nil
}

func (l *singleConnListener) Close() error { return nil }
func (l *singleConnListener) Addr() net.Addr {
	return &net.TCPAddr{}
}

func TestAdminCORSHeadersOnRateLimitAndOptionsExempt(t *testing.T) {
	now := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)
	adminRole := "admin"
	srv := NewServer(ServerDeps{
		Identity: stubIdentity(VerifiedIdentity{OwnerID: "admin-uid"}, nil),
		UserAuthLookup: fakeUserLookup{users: map[string]*platformstate.PlatformUserRecord{
			"admin-uid": {UID: "admin-uid", Role: &adminRole},
		}},
		AllowedOrigins:       []string{"https://app.example.com"},
		AdminRateLimitMax:    2,
		AdminRateLimitWindow: time.Minute,
		ProvisioningClient:   fakeProvisioningClient{},
		Now:                  func() time.Time { return now },
	})

	doReq := func(method, path, origin, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "198.51.100.10:12345"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	const origin = "https://app.example.com"
	for i := 0; i < 2; i++ {
		rec := doReq(http.MethodGet, "/api/admin/provisioning", origin, "Bearer valid")
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, rec.Code)
		}
	}

	limited := doReq(http.MethodGet, "/api/admin/provisioning", origin, "Bearer valid")
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd actor request status = %d, want 429", limited.Code)
	}
	if limited.Header().Get("Access-Control-Allow-Origin") != origin ||
		limited.Header().Get("Access-Control-Allow-Credentials") != "true" ||
		limited.Header().Get("Vary") != "Origin" {
		t.Fatalf("429 response missing CORS headers: %+v", limited.Header())
	}

	preflight := doReq(http.MethodOptions, "/api/admin/provisioning", origin, "")
	if preflight.Code != http.StatusNoContent ||
		preflight.Header().Get("Access-Control-Allow-Origin") != origin ||
		preflight.Header().Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("OPTIONS preflight after actor 429 failed: code=%d headers=%+v", preflight.Code, preflight.Header())
	}

	// Exhaust pre-auth limiter (`min 1200` when default, or custom via direct middleware test) and confirm OPTIONS stays exempt.
	preAuthSrv := NewRequireAdminMiddleware(
		AuthMiddlewareDeps{Identity: stubIdentity(VerifiedIdentity{}, errors.New("bad"))},
		NewRateLimiter(2, time.Minute, func() time.Time { return now }),
		nil,
	)
	wrapped := CORSMiddleware([]string{origin}, false, preAuthSrv(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/admin/placement", nil)
		req.RemoteAddr = "198.51.100.20:12345"
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("pre-auth req %d = %d, want 401", i+1, rec.Code)
		}
	}
	preLimitedReq := httptest.NewRequest(http.MethodGet, "/api/admin/placement", nil)
	preLimitedReq.RemoteAddr = "198.51.100.20:12345"
	preLimitedReq.Header.Set("Origin", origin)
	preLimitedRec := httptest.NewRecorder()
	wrapped.ServeHTTP(preLimitedRec, preLimitedReq)
	if preLimitedRec.Code != http.StatusTooManyRequests || preLimitedRec.Header().Get("Access-Control-Allow-Origin") != origin {
		t.Fatalf("pre-auth 429 missing CORS headers: code=%d headers=%+v", preLimitedRec.Code, preLimitedRec.Header())
	}
	preOptReq := httptest.NewRequest(http.MethodOptions, "/api/admin/placement", nil)
	preOptReq.RemoteAddr = "198.51.100.20:12345"
	preOptReq.Header.Set("Origin", origin)
	preOptRec := httptest.NewRecorder()
	wrapped.ServeHTTP(preOptRec, preOptReq)
	if preOptRec.Code != http.StatusNoContent ||
		preOptRec.Header().Get("Access-Control-Allow-Origin") != origin ||
		preOptRec.Header().Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("pre-auth OPTIONS failed: code=%d headers=%+v", preOptRec.Code, preOptRec.Header())
	}
}
