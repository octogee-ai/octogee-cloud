package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
)

func generateEdgeTestKeyPair(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), priv
}

func TestEdgeWarmStandbyClaimAndTransitionToRealServer(t *testing.T) {
	pubPEM, priv := generateEdgeTestKeyPair(t)
	_, turnPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	turnPKCS8, err := x509.MarshalPKCS8PrivateKey(turnPriv)
	if err != nil {
		t.Fatal(err)
	}
	turnPrivPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: turnPKCS8}))

	standbyLn := ws.NewPipeListener()
	defer standbyLn.Close()
	realLn := ws.NewPipeListener()
	defer realLn.Close()

	var listenCalls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	standbyReady := make(chan struct{})
	realReady := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- Run(ctx, Options{
			Getenv: func(k string) string {
				switch k {
				case "NODE_ENV":
					return "test"
				case "PUBLIC_APP_ORIGINS":
					return "https://app.example.com"
				case "OCTOGEE_WARM_STANDBY":
					return "true"
				case "FLEET_CONTROLLER_PUBLIC_KEY":
					return pubPEM
				case "TURN_CAPABILITY_SIGNING_KEY":
					return turnPrivPEM
				}
				return ""
			},
			ListenFn: func(string, string) (net.Listener, error) {
				if listenCalls.Add(1) == 1 {
					return standbyLn, nil
				}
				return realLn, nil
			},
			StandbyReady:          standbyReady,
			Ready:                 realReady,
			DisableBackgroundBoot: true,
		})
	}()

	select {
	case <-standbyReady:
	case err := <-done:
		t.Fatalf("Run exited before standby ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for standby ready")
	}

	standbyClient := &http.Client{Transport: &http.Transport{DialContext: standbyLn.DialContext, DisableKeepAlives: true}}

	// 1. /health returns 200 {"status":"standby"}
	hResp, err := standbyClient.Get("http://pipe.local/health")
	if err != nil {
		t.Fatalf("GET /health in standby: %v", err)
	}
	var hDoc map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&hDoc)
	hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || hDoc["status"] != "standby" {
		t.Fatalf("standby /health = %d %+v, want 200 status=standby", hResp.StatusCode, hDoc)
	}

	// 2. Public proxy traffic gets 503 standby
	pubResp, err := standbyClient.Get("http://pipe.local/openclaw")
	if err != nil {
		t.Fatalf("GET /openclaw in standby: %v", err)
	}
	var pubDoc map[string]any
	_ = json.NewDecoder(pubResp.Body).Decode(&pubDoc)
	pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusServiceUnavailable || pubDoc["error"] != "standby" {
		t.Fatalf("standby public route = %d %+v, want 503 error=standby", pubResp.StatusCode, pubDoc)
	}

	claimBody := `{"gatewayId":"gw-edge-1","revisionId":"rev-9","openclawGatewayToken":"tok-edge-secret","agentStoreDsn":"postgres://edge-db"}`

	// 3. Unsigned claim-edge rejected with 401
	unResp, err := standbyClient.Post("http://pipe.local"+InternalLifecycleClaimEdgePath, "application/json", strings.NewReader(claimBody))
	if err != nil {
		t.Fatalf("unsigned claim-edge: %v", err)
	}
	unResp.Body.Close()
	if unResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned claim-edge = %d, want 401", unResp.StatusCode)
	}

	// 4. Expired signature rejected with 401
	expReq, _ := http.NewRequest(http.MethodPost, "http://pipe.local"+InternalLifecycleClaimEdgePath, strings.NewReader(claimBody))
	expReq.Header.Set("Content-Type", "application/json")
	expReq.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    InternalLifecycleClaimEdgePath,
		JobID:   fleethttpauth.ClaimEdgeJobID("gw-edge-1"),
		RawBody: claimBody,
	}, time.Now().Add(-5*time.Minute).UnixMilli()))
	expResp, err := standbyClient.Do(expReq)
	if err != nil {
		t.Fatalf("expired claim-edge: %v", err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired claim-edge = %d, want 401", expResp.StatusCode)
	}

	// 5. Valid signed claim-edge succeeds and transitions to real gateway-edge server.
	goodReq, _ := http.NewRequest(http.MethodPost, "http://pipe.local"+InternalLifecycleClaimEdgePath, strings.NewReader(claimBody))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    InternalLifecycleClaimEdgePath,
		JobID:   fleethttpauth.ClaimEdgeJobID("gw-edge-1"),
		RawBody: claimBody,
	}, time.Now().UnixMilli()))
	goodResp, err := standbyClient.Do(goodReq)
	if err != nil {
		t.Fatalf("signed claim-edge: %v", err)
	}
	var claimDoc map[string]any
	_ = json.NewDecoder(goodResp.Body).Decode(&claimDoc)
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK || claimDoc["ok"] != true {
		t.Fatalf("signed claim-edge = %d %+v, want 200 ok:true", goodResp.StatusCode, claimDoc)
	}

	select {
	case <-realReady:
	case err := <-done:
		t.Fatalf("Run exited before real server ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for real gateway-edge server ready after claim")
	}

	if listenCalls.Load() != 2 {
		t.Fatalf("listenCalls = %d, want 2 (standby then real)", listenCalls.Load())
	}

	// Verify real server answers /health (no longer standby).
	realClient := &http.Client{Transport: &http.Transport{DialContext: realLn.DialContext, DisableKeepAlives: true}}
	realHealthResp, err := realClient.Get("http://pipe.local/health")
	if err != nil {
		t.Fatalf("GET /health on real server: %v", err)
	}
	var realHealthDoc map[string]any
	_ = json.NewDecoder(realHealthResp.Body).Decode(&realHealthDoc)
	realHealthResp.Body.Close()
	if realHealthResp.StatusCode != http.StatusOK || realHealthDoc["status"] == "standby" {
		t.Fatalf("expected non-standby real server /health, got %d %+v", realHealthResp.StatusCode, realHealthDoc)
	}

	// Verify env overlay projects claimed vars, clears OCTOGEE_WARM_STANDBY,
	// and preserves slot Secret vars like TURN_CAPABILITY_SIGNING_KEY.
	overlaid := overlayClaimedEdgeEnv(func(k string) string {
		if k == "TURN_CAPABILITY_SIGNING_KEY" {
			return turnPrivPEM
		}
		if k == "OCTOGEE_WARM_STANDBY" {
			return "true"
		}
		return ""
	}, &ClaimEdgeRequest{
		GatewayID:            "gw-edge-1",
		RevisionID:           "rev-9",
		OpenClawGatewayToken: "tok-edge-secret",
		AgentStoreDSN:        "postgres://edge-db",
	}, false)
	if overlaid("GATEWAY_ID") != "gw-edge-1" ||
		overlaid("GATEWAY_REVISION_ID") != "rev-9" ||
		overlaid("OPENCLAW_GATEWAY_TOKEN") != "tok-edge-secret" ||
		overlaid("OPENCLAW_AGENT_STORE_DSN") != "postgres://edge-db" ||
		overlaid("TURN_CAPABILITY_SIGNING_KEY") != turnPrivPEM ||
		overlaid("OCTOGEE_WARM_STANDBY") != "" {
		t.Fatal("overlayClaimedEdgeEnv did not project claimed env as expected")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected Run shutdown error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run shutdown")
	}
}
