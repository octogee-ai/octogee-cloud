package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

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
		{"/api/workspace/whiteboard/ws/ticket-1", "ws-wb:/api/workspace/whiteboard/ws/ticket-1"},
		{"/internal/voice/stt", "ws-voice:/internal/voice/stt"},
		{"/api/voice/relay", "ws-voice:/api/voice/relay"},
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
