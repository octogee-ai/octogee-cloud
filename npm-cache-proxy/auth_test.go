package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCapabilityAuthorizerReadsProjectedTokenEachCall(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var receivedSATokens []string
	var receivedBody string
	var receivedServiceKey string
	server := newPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedSATokens = append(receivedSATokens, r.Header.Get(k8sSATokenHeader))
		receivedServiceKey = r.Header.Get(internalServiceKeyHeader)
		raw, _ := io.ReadAll(r.Body)
		receivedBody = string(raw)
		if r.URL.Path != "/internal/fleet/npm-cache-authorize" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization":{"gatewayId":"gw-1","uid":"u-1","slug":"alice","podUid":"pod-1","audience":"octogee-npm-cache-proxy","expiresAt":"2026-08-30T12:10:00.000Z","maxRequests":100}}`))
	}))

	t.Setenv("INTERNAL_SERVICE_KEY", "loopback-key")
	authorizer := NewCapabilityAuthorizer(server.URL+"/", tokenFile, server.client)

	auth, err := authorizer.Authorize(context.Background(), "cap-token-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth == nil || auth.GatewayID != "gw-1" || auth.MaxRequests != 100 {
		t.Fatalf("unexpected auth: %+v", auth)
	}
	if receivedServiceKey != "loopback-key" {
		t.Fatalf("expected loopback internal service key, got %q", receivedServiceKey)
	}
	if receivedBody != `{"token":"cap-token-1"}` {
		t.Fatalf("unexpected body: %s", receivedBody)
	}

	if err := os.WriteFile(tokenFile, []byte("sa-token-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := authorizer.Authorize(context.Background(), "cap-token-2"); err != nil {
		t.Fatalf("unexpected error after rotation: %v", err)
	}
	if len(receivedSATokens) != 2 || receivedSATokens[0] != "sa-token-v1" || receivedSATokens[1] != "sa-token-v2" {
		t.Fatalf("expected rotated SA tokens, got %v", receivedSATokens)
	}
}

func TestCapabilityAuthorizerHandlesErrorsAndRejections(t *testing.T) {
	dir := t.TempDir()
	missingFile := filepath.Join(dir, "missing")
	authorizer := NewCapabilityAuthorizer("http://127.0.0.1:1", missingFile, nil)
	if _, err := authorizer.Authorize(context.Background(), "tok"); err == nil {
		t.Fatal("expected error for missing token file")
	}

	emptyFile := filepath.Join(dir, "empty")
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authorizer = NewCapabilityAuthorizer("http://127.0.0.1:1", emptyFile, nil)
	if _, err := authorizer.Authorize(context.Background(), "tok"); err == nil {
		t.Fatal("expected error for empty token file")
	}

	validFile := filepath.Join(dir, "token")
	if err := os.WriteFile(validFile, []byte("sa-tok"), 0o600); err != nil {
		t.Fatal(err)
	}

	var status atomic.Int32
	var body atomic.Value
	server := newPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		if v := body.Load(); v != nil {
			_, _ = w.Write([]byte(v.(string)))
		}
	}))

	authorizer = NewCapabilityAuthorizer(server.URL, validFile, server.client)

	status.Store(http.StatusForbidden)
	auth, err := authorizer.Authorize(context.Background(), "tok")
	if err != nil || auth != nil {
		t.Fatalf("expected (nil, nil) on 403, got (%+v, %v)", auth, err)
	}

	status.Store(http.StatusInternalServerError)
	if _, err := authorizer.Authorize(context.Background(), "tok"); err == nil {
		t.Fatal("expected error on 500")
	}

	status.Store(http.StatusOK)
	body.Store(`{"authorization":{"gatewayId":"gw","uid":"u","slug":"s","podUid":"p","audience":"wrong","expiresAt":"2026-08-30T12:10:00.000Z","maxRequests":1}}`)
	auth, err = authorizer.Authorize(context.Background(), "tok")
	if err != nil || auth != nil {
		t.Fatalf("expected (nil, nil) on wrong audience, got (%+v, %v)", auth, err)
	}
}

func TestArtifactTokenProviderMetadataCachingAndConcurrency(t *testing.T) {
	var calls atomic.Int32
	var failNext atomic.Bool
	server := newPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			t.Fatalf("missing Metadata-Flavor: Google header")
		}
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("scopes") != gcpCloudPlatformScope {
			t.Fatalf("unexpected scopes: %s", r.URL.Query().Get("scopes"))
		}
		n := calls.Add(1)
		if failNext.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + time.Now().Format("150405") + "-" + string(rune('0'+n)),
			"expires_in":   3600,
		})
	}))

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GCE_METADATA_HOST", server.Host)

	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	provider := NewArtifactTokenProvider(server.client)
	provider.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	var wg sync.WaitGroup
	tokens := make([]string, 20)
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, err := provider.Token(context.Background())
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			tokens[idx] = tok
		}(i)
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 singleflight metadata call, got %d", calls.Load())
	}
	for i := 1; i < len(tokens); i++ {
		if tokens[i] != tokens[0] {
			t.Fatalf("expected identical cached tokens, got %q vs %q", tokens[i], tokens[0])
		}
	}

	mu.Lock()
	now = now.Add(50 * time.Minute)
	mu.Unlock()
	tokCached, err := provider.Token(context.Background())
	if err != nil || tokCached != tokens[0] || calls.Load() != 1 {
		t.Fatalf("expected warm cache at 50m, calls=%d err=%v", calls.Load(), err)
	}

	mu.Lock()
	now = now.Add(6 * time.Minute)
	mu.Unlock()
	tokRefreshed, err := provider.Token(context.Background())
	if err != nil {
		t.Fatalf("unexpected refresh error: %v", err)
	}
	if calls.Load() != 2 || tokRefreshed == tokens[0] {
		t.Fatalf("expected refresh near expiry, calls=%d tok=%s", calls.Load(), tokRefreshed)
	}

	failNext.Store(true)
	mu.Lock()
	now = now.Add(56 * time.Minute)
	mu.Unlock()
	if _, err := provider.Token(context.Background()); err == nil {
		t.Fatal("expected error when metadata server fails")
	}

	failNext.Store(false)
	if _, err := provider.Token(context.Background()); err != nil {
		t.Fatalf("expected recovery after metadata error, got %v", err)
	}
	if calls.Load() != 4 {
		t.Fatalf("expected 4 total metadata calls, got %d", calls.Load())
	}
}

func TestArtifactTokenProviderServiceAccountAndAuthorizedUser(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	var lastGrantType string
	server := newPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		lastGrantType = r.FormValue("grant_type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"adc-token","expires_in":3600}`))
	}))

	dir := t.TempDir()
	saFile := filepath.Join(dir, "sa.json")
	saJSON, _ := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "proxy@example.iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    server.URL,
	})
	if err := os.WriteFile(saFile, saJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", saFile)
	provider := NewArtifactTokenProvider(server.client)
	tok, err := provider.Token(context.Background())
	if err != nil || tok != "adc-token" {
		t.Fatalf("expected adc-token from service_account, got (%q, %v)", tok, err)
	}
	if lastGrantType != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		t.Fatalf("unexpected grant_type: %s", lastGrantType)
	}

	userFile := filepath.Join(dir, "user.json")
	userJSON, _ := json.Marshal(map[string]string{
		"type":          "authorized_user",
		"client_id":     "cid",
		"client_secret": "csec",
		"refresh_token": "rtok",
		"token_uri":     server.URL,
	})
	if err := os.WriteFile(userFile, userJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", userFile)
	provider = NewArtifactTokenProvider(server.client)
	tok, err = provider.Token(context.Background())
	if err != nil || tok != "adc-token" {
		t.Fatalf("expected adc-token from authorized_user, got (%q, %v)", tok, err)
	}
	if lastGrantType != "refresh_token" {
		t.Fatalf("unexpected grant_type: %s", lastGrantType)
	}
}
