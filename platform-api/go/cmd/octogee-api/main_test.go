package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func TestIgnoreCompatArgs(t *testing.T) {
	got := ignoreCompatArgs([]string{"/usr/local/bin/octogee-api", "dist/octogee-api/src/main.js", "--flag"})
	want := []string{"/usr/local/bin/octogee-api", "--flag"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ignoreCompatArgs = %v, want %v", got, want)
	}
}

func TestExtraCACertsLoadingAndWSRouting(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "test-extra-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatalf("write ca file: %v", err)
	}
	pool, err := server.LoadExtraCACerts(caPath)
	if err != nil || pool == nil {
		t.Fatalf("LoadExtraCACerts failed: pool=%v err=%v", pool, err)
	}

	called := ""
	mux := &wsUpgradeMux{
		next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = "http:" + r.URL.Path
			w.WriteHeader(http.StatusOK)
		}),
		whiteboard: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = "ws-wb:" + r.URL.Path
			w.WriteHeader(http.StatusSwitchingProtocols)
		}),
		voiceRelay: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = "ws-voice:" + r.URL.Path
			w.WriteHeader(http.StatusSwitchingProtocols)
		}),
		openAILive: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = "ws-live:" + r.URL.Path
			w.WriteHeader(http.StatusSwitchingProtocols)
		}),
		mattermost: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = "ws-mm:" + r.URL.Path
			w.WriteHeader(http.StatusSwitchingProtocols)
		}),
	}

	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if called != "http:/api/health" {
		t.Fatalf("expected http route, got %q", called)
	}

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/api/v4/websocket", "ws-mm:/api/v4/websocket"},
		{"/api/workspace/whiteboard/ws/ticket-1", "ws-wb:/api/workspace/whiteboard/ws/ticket-1"},
		{"/internal/voice/stt", "ws-voice:/internal/voice/stt"},
		{"/internal/voice/openai/live", "ws-live:/internal/voice/openai/live"},
	} {
		called = ""
		wsReq := httptest.NewRequest(http.MethodGet, tc.path, nil)
		wsReq.Header.Set("Upgrade", "websocket")
		wsRec := httptest.NewRecorder()
		mux.ServeHTTP(wsRec, wsReq)
		if called != tc.want {
			t.Fatalf("path %s routed to %q, want %q", tc.path, called, tc.want)
		}
	}
}

func TestDeploymentGiteaURL(t *testing.T) {
	t.Setenv("GITEA_URL", "")
	for _, namespace := range []string{"octogee", "fixture-blue"} {
		if got := deploymentGiteaURL(namespace); got != "http://octogee-gitea-http."+namespace+".svc.cluster.local:3000" {
			t.Fatalf("workspace broker origin %q", got)
		}
	}
	if deploymentGiteaURL("invalid/namespace") != "" {
		t.Fatal("invalid pod namespace")
	}
	t.Setenv("GITEA_URL", "https://git.example.test/")
	if deploymentGiteaURL("octogee") != "https://git.example.test" {
		t.Fatal("explicit Gitea origin ignored")
	}
}

type secretManagerRT func(*http.Request) (*http.Response, error)

func (f secretManagerRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewSecretStoreFromEnvPassesGCPRegionToSecretManager(t *testing.T) {
	env := map[string]string{
		"SECRET_STORE_BACKEND":      "secret-manager",
		"GCP_PROJECT_ID":            "proj-reg",
		"GCP_REGION":                "us-central1",
		"GOOGLE_OAUTH_ACCESS_TOKEN": "tok",
	}
	st, err := newSecretStoreFromEnv(nil, func(k string) string { return env[k] })
	if err != nil || st == nil {
		t.Fatalf("newSecretStoreFromEnv: st=%v err=%v", st, err)
	}
	gcpStore, ok := st.(*secretstore.GCPSecretManagerStore)
	if !ok {
		t.Fatalf("expected *GCPSecretManagerStore, got %T", st)
	}
	// Verify behavioral replication payload produced when GCP_REGION is configured.
	var sawLocation string
	origTransport := http.DefaultTransport
	http.DefaultTransport = secretManagerRT(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/secrets") {
			var body struct {
				Replication struct {
					UserManaged struct {
						Replicas []struct {
							Location string `json:"location"`
						} `json:"replicas"`
					} `json:"userManaged"`
				} `json:"replication"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			if len(body.Replication.UserManaged.Replicas) == 1 {
				sawLocation = body.Replication.UserManaged.Replicas[0].Location
			}
		}
		rec := httptest.NewRecorder()
		_, _ = io.WriteString(rec, `{"name":"projects/proj-reg/secrets/s1/versions/1","version":3,"bindings":[]}`)
		return rec.Result(), nil
	})
	defer func() { http.DefaultTransport = origTransport }()

	if _, err := gcpStore.WriteSecret(context.Background(), secretstore.SecretWrite{Name: "s1", Value: "v1"}); err != nil {
		t.Fatalf("WriteSecret: %v", err)
	}
	if sawLocation != "us-central1" {
		t.Fatalf("expected userManaged replica location us-central1 from GCP_REGION, got %q", sawLocation)
	}
}

func generateMainTestTurnKeyPair(t *testing.T) (pubPEM, privPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
}

func mintMainTestTurnToken(t *testing.T, privPEM, gatewayID string, clock func() time.Time) string {
	t.Helper()
	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := signer.Mint(turncap.Claims{
		GatewayID:   gatewayID,
		WorkspaceID: "ws-1",
		AgentID:     "octogee-ws-1-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   "ch-1",
		TurnID:      "turn-1",
		TaintClass:  turncap.TaintTrustedOwner,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestGatewayTurnCapabilityKeyLookupNormalizesMissingRecord(t *testing.T) {
	ctx := t.Context()
	dbErr := errors.New("postgres unavailable")

	// Direct and wrapped MissingRecordError translate to ("", nil); real errors propagate.
	if got, err := gatewayTurnCapabilityKeyLookup(func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, &platformstate.MissingRecordError{}
	})(ctx, "gw-1"); err != nil || got != "" {
		t.Fatalf("direct MissingRecordError got (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := gatewayTurnCapabilityKeyLookup(func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, fmt.Errorf("lookup failed: %w", &platformstate.MissingRecordError{})
	})(ctx, "gw-1"); err != nil || got != "" {
		t.Fatalf("wrapped MissingRecordError got (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := gatewayTurnCapabilityKeyLookup(func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, nil
	})(ctx, "gw-1"); err != nil || got != "" {
		t.Fatalf("nil entry got (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := gatewayTurnCapabilityKeyLookup(func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, dbErr
	})(ctx, "gw-1"); !errors.Is(err, dbErr) || got != "" {
		t.Fatalf("real error got (%q, %v), want (\"\", dbErr)", got, err)
	}

	// End-to-end integration with brokers.TurnVerifier:
	// (a) removing a gateway's key after TTL immediately evicts the cached verifier (no 30s stale grace acceptance),
	// (b) MissingRecordError on an uncached gateway does not populate 5s failure backoff when the key is registered next.
	pubA, privA := generateMainTestTurnKeyPair(t)
	pubNew, privNew := generateMainTestTurnKeyPair(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var keysMu sync.Mutex
	keys := map[string]*platformstate.GatewayTurnCapabilityKey{
		"gw-removed": {GatewayID: "gw-removed", PublicKeyPEM: pubA},
	}
	getKey := func(_ context.Context, gatewayID string) (*platformstate.GatewayTurnCapabilityKey, error) {
		keysMu.Lock()
		defer keysMu.Unlock()
		entry, ok := keys[gatewayID]
		if !ok {
			return nil, &platformstate.MissingRecordError{}
		}
		return entry, nil
	}

	verifier, err := brokers.TurnVerifierFromEnvWithLookup(func(k string) string {
		if k == "TURN_CAPABILITY_ENFORCE" {
			return "true"
		}
		return ""
	}, gatewayTurnCapabilityKeyLookup(getKey), turncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatalf("TurnVerifierFromEnvWithLookup: %v", err)
	}
	verifier = verifier.WithClock(clock)

	// (a) Populate cache for gw-removed at T=0, then delete its key and advance 61s (past 60s TTL, inside 30s stale grace).
	tokA := mintMainTestTurnToken(t, privA, "gw-removed", clock)
	if _, err := verifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-removed"); err != nil {
		t.Fatalf("initial verify for gw-removed failed: %v", err)
	}
	keysMu.Lock()
	delete(keys, "gw-removed")
	keysMu.Unlock()

	advance(61 * time.Second)
	tokA = mintMainTestTurnToken(t, privA, "gw-removed", clock)
	if _, err := verifier.VerifyRequest(nil, map[string]any{"turnToken": tokA}, "gw-removed"); !errors.Is(err, turncap.ErrKeyNotFound) {
		t.Fatalf("removed key after TTL must be evicted immediately without stale grace acceptance; got err=%v", err)
	}

	// (b) Query an uncached gateway while absent (MissingRecordError), then immediately register its key at 0s elapsed.
	tokNew := mintMainTestTurnToken(t, privNew, "gw-new", clock)
	if _, err := verifier.VerifyRequest(nil, map[string]any{"turnToken": tokNew}, "gw-new"); !errors.Is(err, turncap.ErrKeyNotFound) {
		t.Fatalf("uncached missing gateway expected ErrKeyNotFound, got %v", err)
	}
	keysMu.Lock()
	keys["gw-new"] = &platformstate.GatewayTurnCapabilityKey{GatewayID: "gw-new", PublicKeyPEM: pubNew}
	keysMu.Unlock()

	// Without advancing clock (0s elapsed), newly registered key MUST verify immediately (no 5s failure backoff).
	if _, err := verifier.VerifyRequest(nil, map[string]any{"turnToken": tokNew}, "gw-new"); err != nil {
		t.Fatalf("newly registered key after MissingRecordError must verify immediately without failure backoff, got: %v", err)
	}
}
