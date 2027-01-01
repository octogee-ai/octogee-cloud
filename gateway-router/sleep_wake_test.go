package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- Test credential helpers (independent stdlib signers) ---

func testSignHMAC2Part(t *testing.T, secret []byte, claims map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payloadB64 + "." + sigB64
}

func testSignEd25519JWT(t *testing.T, priv ed25519.PrivateKey, claims map[string]any) string {
	t.Helper()
	hdrB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	input := hdrB64 + "." + payloadB64
	sig := ed25519.Sign(priv, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func testSignEd255192Part(t *testing.T, priv ed25519.PrivateKey, claims map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sig := ed25519.Sign(priv, []byte(payloadB64))
	return payloadB64 + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func testEncodeEd25519PublicPEM(t *testing.T, pub ed25519.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// --- 1. SSE Sync, Token Rotation, Keepalive, Update/Remove, Resync & Last-Event-ID ---

func TestSleepWakeSSESyncResyncAndTokenRotation(t *testing.T) {
	netSim := newPipeNetwork(t)
	tokenDir := t.TempDir()
	tokenFile := filepath.Join(tokenDir, "sa-token")
	if err := os.WriteFile(tokenFile, []byte("sa-token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	type sseConnRecord struct {
		auth        string
		accept      string
		lastEventID string
	}
	var (
		mu          sync.Mutex
		connections []sseConnRecord
		connNum     int
		release1    = make(chan struct{})
		hold2       = make(chan struct{})
	)
	defer close(hold2)

	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/sleep/events" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		connNum++
		n := connNum
		connections = append(connections, sseConnRecord{
			auth:        r.Header.Get("Authorization"),
			accept:      r.Header.Get("Accept"),
			lastEventID: r.Header.Get("Last-Event-ID"),
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)

		switch n {
		case 1:
			// Stream 1: snapshot -> keepalive -> update -> stale update -> remove -> drop
			fmt.Fprint(w, "id: 100\nevent: snapshot\ndata: {\"cursor\":\"100\",\"gateways\":[{\"gatewayId\":\"gw-a\",\"sleepState\":\"sleeping\",\"sleepEpoch\":5,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000},{\"gatewayId\":\"gw-b\",\"sleepState\":\"awake\",\"sleepEpoch\":2,\"wakeMode\":\"snapshot\",\"origin\":\"http://10.4.0.2:3001\",\"lastStateChangeAt\":1001}]}\n\n")
			flusher.Flush()
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			fmt.Fprint(w, "id: 101\nevent: update\ndata: {\"gatewayId\":\"gw-a\",\"sleepState\":\"awake\",\"sleepEpoch\":6,\"wakeMode\":\"snapshot\",\"origin\":\"http://10.4.0.10:3001\",\"lastStateChangeAt\":2000}\n\n")
			flusher.Flush()
			// Stale lower-epoch update must be ignored.
			fmt.Fprint(w, "id: 102\nevent: update\ndata: {\"gatewayId\":\"gw-a\",\"sleepState\":\"sleeping\",\"sleepEpoch\":4,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1500}\n\n")
			flusher.Flush()
			// Remove gw-b.
			fmt.Fprint(w, "id: 103\nevent: remove\ndata: {\"gatewayId\":\"gw-b\"}\n\n")
			flusher.Flush()
			<-release1
			// Rotate token right before dropping stream 1 so reconnect must read v2 from disk.
			_ = os.WriteFile(tokenFile, []byte("sa-token-v2"), 0o600)
			return
		default:
			// Stream 2: resync clears stale state, followed by fresh snapshot.
			fmt.Fprint(w, "event: resync\ndata: {\"reason\":\"cursor-expired\"}\n\n")
			flusher.Flush()
			fmt.Fprint(w, "id: 200\nevent: snapshot\ndata: {\"cursor\":\"200\",\"gateways\":[{\"gatewayId\":\"gw-c\",\"sleepState\":\"sleeping_prep\",\"sleepEpoch\":9,\"wakeMode\":\"cold_upgrade\",\"origin\":\"\",\"lastStateChangeAt\":3000}]}\n\n")
			flusher.Flush()
			select {
			case <-r.Context().Done():
			case <-hold2:
			}
		}
	}))

	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:     "http://" + controllerAddr,
		SATokenFile:       tokenFile,
		SSEInitialBackoff: 15 * time.Millisecond,
		SSEMaxBackoff:     50 * time.Millisecond,
		DialContext:       netSim.dialContext,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord.Start(ctx)
	defer coord.Close()

	// Wait for stream 1 events to apply.
	waitUntil(t, 3*time.Second, "stream 1 snapshot/update/remove applied", func() bool {
		a, okA := coord.Lookup("gw-a")
		_, okB := coord.Lookup("gw-b")
		return okA && a.SleepState == SleepStateAwake && a.SleepEpoch == 6 && a.Origin == "http://10.4.0.10:3001" && !okB
	})

	// Drop stream 1 and trigger reconnect with rotated token + Last-Event-ID.
	close(release1)

	waitUntil(t, 3*time.Second, "stream 2 resync and new snapshot applied", func() bool {
		_, okA := coord.Lookup("gw-a")
		c, okC := coord.Lookup("gw-c")
		return !okA && okC && c.SleepState == SleepStateSleepingPrep && c.SleepEpoch == 9
	})

	mu.Lock()
	defer mu.Unlock()
	if len(connections) < 2 {
		t.Fatalf("expected at least 2 SSE connections, got %d", len(connections))
	}
	if connections[0].auth != "Bearer sa-token-v1" || connections[0].accept != "text/event-stream" || connections[0].lastEventID != "" {
		t.Fatalf("unexpected first SSE headers: %+v", connections[0])
	}
	if connections[1].auth != "Bearer sa-token-v2" || connections[1].lastEventID != "103" {
		t.Fatalf("expected rotated token and Last-Event-ID=103 on reconnect, got %+v", connections[1])
	}
}

// --- 2. Auth-Before-Wake Security Gate (SEC-1) ---

func TestSleepWakeAuthBeforeWakeFailClosedAndCredentialTypes(t *testing.T) {
	hmacSecret := []byte("super-secret-edge-hmac-key-32-bytes!!")
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	var wakeCalls atomic.Int32
	netSim := newPipeNetwork(t)
	wokenAddr := netSim.serve("10.4.2.19:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "woken-ok:"+r.URL.Path)
	}))

	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/wake") {
			wakeCalls.Add(1)
			gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
			writeJSON(w, http.StatusOK, WakeResult{
				GatewayID:  gwID,
				SleepState: SleepStateAwake,
				SleepEpoch: 11,
				Origin:     "http://" + wokenAddr,
				WakeMode:   "snapshot",
				CacheTier:  "warm",
			})
			return
		}
		http.NotFound(w, r)
	}))

	cidrs, err := ParseAllowedCIDRs("10.4.0.0/16")
	if err != nil {
		t.Fatal(err)
	}

	// Subtest A: Fail-closed default when NO keys are configured.
	t.Run("fail-closed default rejects even with cookies and bearer", func(t *testing.T) {
		coord := NewSleepWakeCoordinator(SleepWakeOptions{
			ControllerURL:      "http://" + controllerAddr,
			AllowedOriginCIDRs: cidrs,
			DialContext:        netSim.dialContext,
		})
		defer coord.Close()
		coord.upsertState(SleepSummary{GatewayID: "gw-fc", SleepState: SleepStateSleeping, SleepEpoch: 10})

		router := NewRouter(RouterOptions{
			Namespace:   "octogee",
			DialContext: netSim.dialContext,
			SleepWake:   coord,
		})

		req := httptest.NewRequest(http.MethodGet, "/g/gw-fc/status", nil)
		req.Header.Set("Authorization", "Bearer "+testSignHMAC2Part(t, hmacSecret, map[string]any{"gid": "gw-fc", "abs": time.Now().Add(time.Hour).UnixMilli()}))
		req.AddCookie(&http.Cookie{Name: DefaultEdgeSessionCookieName, Value: "anything"})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 fail-closed, got %d body=%s", rec.Code, rec.Body.String())
		}
		if wakeCalls.Load() != 0 {
			t.Fatalf("expected 0 wake calls on fail-closed reject, got %d", wakeCalls.Load())
		}
	})

	// Subtest B: Unauthenticated / invalid / expired / cross-gateway requests rejected across all sleeping states.
	t.Run("rejects unauthenticated and invalid credentials without waking", func(t *testing.T) {
		coord := NewSleepWakeCoordinator(SleepWakeOptions{
			ControllerURL:      "http://" + controllerAddr,
			AllowedOriginCIDRs: cidrs,
			AuthConfig: WakeAuthConfig{
				HMACSecrets:       [][]byte{hmacSecret},
				Ed25519PublicKeys: []ed25519.PublicKey{edPub},
			},
			DialContext: netSim.dialContext,
		})
		defer coord.Close()
		coord.upsertState(SleepSummary{GatewayID: "gw-sleep", SleepState: SleepStateSleeping, SleepEpoch: 10})
		coord.upsertState(SleepSummary{GatewayID: "gw-prep", SleepState: SleepStateSleepingPrep, SleepEpoch: 10})
		coord.upsertState(SleepSummary{GatewayID: "gw-waking", SleepState: SleepStateWaking, SleepEpoch: 10})

		router := NewRouter(RouterOptions{
			Namespace:      "octogee",
			DialContext:    netSim.dialContext,
			AllowedOrigins: []string{"https://app.example.com"},
			SleepWake:      coord,
		})

		expiredCookie := testSignHMAC2Part(t, hmacSecret, map[string]any{
			"gid": "gw-sleep",
			"abs": time.Now().Add(-time.Minute).UnixMilli(),
		})
		wrongGWCookie := testSignHMAC2Part(t, hmacSecret, map[string]any{
			"gid": "gw-other",
			"abs": time.Now().Add(time.Hour).UnixMilli(),
		})
		wrongKeyCookie := testSignHMAC2Part(t, []byte("wrong-secret-key"), map[string]any{
			"gid": "gw-sleep",
			"abs": time.Now().Add(time.Hour).UnixMilli(),
		})
		algNoneJWT := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte(`{"gid":"gw-sleep","exp":9999999999}`)) + ".sig"

		cases := []struct {
			name string
			req  func() *http.Request
		}{
			{
				name: "unauthenticated sleeping",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-sleep/status", nil)
					r.Header.Set("Origin", "https://app.example.com")
					return r
				},
			},
			{
				name: "unauthenticated sleeping_prep",
				req:  func() *http.Request { return httptest.NewRequest(http.MethodGet, "/g/gw-prep/status", nil) },
			},
			{
				name: "unauthenticated waking",
				req:  func() *http.Request { return httptest.NewRequest(http.MethodGet, "/g/gw-waking/status", nil) },
			},
			{
				name: "expired HMAC cookie",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-sleep/status", nil)
					r.AddCookie(&http.Cookie{Name: DefaultEdgeSessionCookieName, Value: expiredCookie})
					return r
				},
			},
			{
				name: "cross-gateway HMAC cookie",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-sleep/status", nil)
					r.AddCookie(&http.Cookie{Name: DefaultOpenClawSessionCookieName, Value: wrongGWCookie})
					return r
				},
			},
			{
				name: "wrong HMAC key",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-sleep/status", nil)
					r.AddCookie(&http.Cookie{Name: DefaultEdgeSessionCookieName, Value: wrongKeyCookie})
					return r
				},
			},
			{
				name: "alg=none JWT rejected",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-sleep/status", nil)
					r.Header.Set("Authorization", "Bearer "+algNoneJWT)
					return r
				},
			},
			{
				name: "unauthenticated WS upgrade rejected before hijack",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-sleep/ws", nil)
					r.Header.Set("Connection", "Upgrade")
					r.Header.Set("Upgrade", "websocket")
					return r
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, tc.req())
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("expected 401, got %d body=%s", rec.Code, rec.Body.String())
				}
			})
		}
		if wakeCalls.Load() != 0 {
			t.Fatalf("expected 0 wake calls for all rejected cases, got %d", wakeCalls.Load())
		}
	})

	// Subtest C: Valid signed credentials wake sleeping gateways cleanly.
	t.Run("accepts valid HMAC cookies, Ed25519 bearer JWT, and launch/WS tickets", func(t *testing.T) {
		coord := NewSleepWakeCoordinator(SleepWakeOptions{
			ControllerURL:      "http://" + controllerAddr,
			AllowedOriginCIDRs: cidrs,
			AuthConfig: WakeAuthConfig{
				HMACSecrets:       [][]byte{hmacSecret},
				Ed25519PublicKeys: []ed25519.PublicKey{edPub},
			},
			DialContext: netSim.dialContext,
		})
		defer coord.Close()
		router := NewRouter(RouterOptions{
			Namespace:   "octogee",
			DialContext: netSim.dialContext,
			SleepWake:   coord,
		})

		futureMs := time.Now().Add(10 * time.Minute).UnixMilli()
		futureSec := time.Now().Add(10 * time.Minute).Unix()

		validCases := []struct {
			name string
			gwID string
			req  func() *http.Request
		}{
			{
				name: "octogee_gw_session HMAC cookie",
				gwID: "gw-c1",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-c1/chat", nil)
					r.AddCookie(&http.Cookie{
						Name:  DefaultEdgeSessionCookieName,
						Value: testSignHMAC2Part(t, hmacSecret, map[string]any{"gatewayId": "gw-c1", "exp": futureSec}),
					})
					return r
				},
			},
			{
				name: "__Secure-octogee-openclaw HMAC cookie",
				gwID: "gw-c2",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-c2/chat", nil)
					r.AddCookie(&http.Cookie{
						Name:  DefaultOpenClawSessionCookieName,
						Value: testSignHMAC2Part(t, hmacSecret, map[string]any{"sid": "s1", "uid": "u1", "gid": "gw-c2", "abs": futureMs}),
					})
					return r
				},
			},
			{
				name: "Authorization Bearer Ed25519 JWT",
				gwID: "gw-c3",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, "/g/gw-c3/chat", nil)
					r.Header.Set("Authorization", "Bearer "+testSignEd25519JWT(t, edPriv, map[string]any{"gatewayId": "gw-c3", "exp": futureSec}))
					return r
				},
			},
			{
				name: "Signed launch ticket in path",
				gwID: "gw-c4",
				req: func() *http.Request {
					ticket := testSignEd255192Part(t, edPriv, map[string]any{"gid": "gw-c4", "exp": futureSec})
					return httptest.NewRequest(http.MethodGet, "/g/gw-c4/openclaw/launch/"+ticket, nil)
				},
			},
			{
				name: "Signed WS ticket in query",
				gwID: "gw-c5",
				req: func() *http.Request {
					ticket := testSignHMAC2Part(t, hmacSecret, map[string]any{"gid": "gw-c5", "exp": futureSec})
					return httptest.NewRequest(http.MethodGet, "/g/gw-c5/ws?ws_ticket="+ticket, nil)
				},
			},
		}

		for _, tc := range validCases {
			t.Run(tc.name, func(t *testing.T) {
				coord.upsertState(SleepSummary{GatewayID: tc.gwID, SleepState: SleepStateSleeping, SleepEpoch: 10})
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, tc.req())
				if rec.Code != http.StatusOK {
					t.Fatalf("expected 200 after wake, got %d body=%s", rec.Code, rec.Body.String())
				}
				if !strings.HasPrefix(rec.Body.String(), "woken-ok:/api/g/"+tc.gwID+"/") {
					t.Fatalf("unexpected body %q", rec.Body.String())
				}
			})
		}
		if wakeCalls.Load() != int32(len(validCases)) {
			t.Fatalf("expected %d wake calls, got %d", len(validCases), wakeCalls.Load())
		}
	})
}

// --- 3. Single-Flight Concurrent HTTP + Pre-Hijack WS Hold & Direct Pod IP Routing ---

type trackingHijackResponseWriter struct {
	http.ResponseWriter
	hijacked atomic.Bool
	onHijack func()
}

func (w *trackingHijackResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked.Store(true)
	if w.onHijack != nil {
		w.onHijack()
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func TestSleepWakeSingleFlightConcurrentHTTPAndPreHijackWS(t *testing.T) {
	netSim := newPipeNetwork(t)
	hmacSecret := []byte("single-flight-secret-key-0123456789")

	// Stale ClusterIP / old origin MUST NOT be dialed once Wake returns the new Pod IP.
	var staleDials atomic.Int32
	netSim.serve("stale-pod:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		staleDials.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))

	// Woken Pod IP serves both HTTP and WebSocket echo.
	wokenAddr := netSim.serve("10.4.9.42:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUpgradeRequest(r) {
			rc := http.NewResponseController(w)
			conn, _, err := rc.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			accept := wsAcceptKey(r.Header.Get("Sec-WebSocket-Key"))
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
			buf := make([]byte, 64)
			n, _ := conn.Read(buf)
			if n > 0 {
				_, _ = conn.Write([]byte("echo:" + string(buf[:n])))
			}
			return
		}
		_, _ = io.WriteString(w, "direct-pod:"+r.URL.Path)
	}))

	wakeStarted := make(chan struct{})
	releaseWake := make(chan struct{})
	var wakeCalls atomic.Int32

	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/sleep/gw-sf/wake" {
			if wakeCalls.Add(1) == 1 {
				close(wakeStarted)
			}
			<-releaseWake
			writeJSON(w, http.StatusOK, WakeResult{
				GatewayID:  "gw-sf",
				SleepState: SleepStateAwake,
				SleepEpoch: 43,
				Origin:     "http://" + wokenAddr,
				WakeMode:   "snapshot",
				CacheTier:  "warm",
			})
			return
		}
		http.NotFound(w, r)
	}))

	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16")
	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:      "http://" + controllerAddr,
		AllowedOriginCIDRs: cidrs,
		AuthConfig:         WakeAuthConfig{HMACSecrets: [][]byte{hmacSecret}},
		DialContext:        netSim.dialContext,
	})
	defer coord.Close()
	coord.upsertState(SleepSummary{GatewayID: "gw-sf", SleepState: SleepStateSleeping, SleepEpoch: 42})

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(_, _ string) string { return "http://stale-pod:3001" },
		DialContext:            netSim.dialContext,
		SleepWake:              coord,
	})

	var wsHijackedBeforeRelease atomic.Bool
	var wakeReleased atomic.Bool
	wrappedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUpgradeRequest(r) {
			tw := &trackingHijackResponseWriter{
				ResponseWriter: w,
				onHijack: func() {
					if !wakeReleased.Load() {
						wsHijackedBeforeRelease.Store(true)
					}
				},
			}
			router.ServeHTTP(tw, r)
			return
		}
		router.ServeHTTP(w, r)
	})

	routerAddr := netSim.serve("router:3001", wrappedHandler)
	client := netSim.httpClient()
	validCookie := testSignHMAC2Part(t, hmacSecret, map[string]any{
		"gid": "gw-sf",
		"abs": time.Now().Add(time.Hour).UnixMilli(),
	})

	// Launch 3 concurrent HTTP requests + 1 concurrent WebSocket upgrade while gateway is sleeping.
	var wg sync.WaitGroup
	httpResults := make([]string, 3)
	httpErrs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/g/gw-sf/item/%d", routerAddr, idx), nil)
			req.AddCookie(&http.Cookie{Name: DefaultEdgeSessionCookieName, Value: validCookie})
			res, err := client.Do(req)
			if err != nil {
				httpErrs[idx] = err
				return
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				httpErrs[idx] = fmt.Errorf("status %d: %s", res.StatusCode, string(body))
				return
			}
			httpResults[idx] = string(body)
		}(i)
	}

	wsErrCh := make(chan error, 1)
	wsEchoCh := make(chan string, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
		if err != nil {
			wsErrCh <- err
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(conn, "GET /g/gw-sf/ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nCookie: %s=%s\r\n\r\n",
			routerAddr, DefaultEdgeSessionCookieName, validCookie)
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
		if err != nil {
			wsErrCh <- err
			return
		}
		if resp.StatusCode != http.StatusSwitchingProtocols {
			wsErrCh <- fmt.Errorf("expected 101, got %d", resp.StatusCode)
			return
		}
		_, _ = conn.Write([]byte("ping"))
		buf := make([]byte, 32)
		n, err := br.Read(buf)
		if err != nil {
			wsErrCh <- err
			return
		}
		wsEchoCh <- string(buf[:n])
	}()

	// Wait until Wake has started and all 4 waiters are queued in the single flight.
	<-wakeStarted
	waitUntil(t, 2*time.Second, "all 4 waiters held in single flight", func() bool {
		coord.holdMu.Lock()
		n := coord.globalHoldWaiters
		coord.holdMu.Unlock()
		return n == 4
	})

	// Prove WS has NOT hijacked while Wake is in-flight!
	if wsHijackedBeforeRelease.Load() {
		t.Fatal("WebSocket hijacked BEFORE Wake() completed")
	}

	// Release Wake and verify all 4 succeed against woken pod IP with exactly 1 Wake RPC.
	wakeReleased.Store(true)
	close(releaseWake)
	wg.Wait()

	if wsHijackedBeforeRelease.Load() {
		t.Fatal("WebSocket hijacked BEFORE Wake() completed")
	}
	if wakeCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 single-flight Wake call, got %d", wakeCalls.Load())
	}
	if staleDials.Load() != 0 {
		t.Fatalf("expected 0 dials to stale origin, got %d", staleDials.Load())
	}
	for i := range 3 {
		if httpErrs[i] != nil {
			t.Fatalf("http[%d] failed: %v", i, httpErrs[i])
		}
		want := fmt.Sprintf("direct-pod:/api/g/gw-sf/item/%d", i)
		if httpResults[i] != want {
			t.Fatalf("http[%d] = %q, want %q", i, httpResults[i], want)
		}
	}
	select {
	case err := <-wsErrCh:
		t.Fatalf("ws failed: %v", err)
	case echo := <-wsEchoCh:
		if echo != "echo:ping" {
			t.Fatalf("ws echo = %q, want echo:ping", echo)
		}
	default:
		t.Fatal("missing ws result")
	}
}

// --- 4. Context Cancellation During Hold (Partial & Complete) ---

func TestSleepWakeContextCancellationNoLeaks(t *testing.T) {
	netSim := newPipeNetwork(t)
	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16")

	wakeStarted := make(chan string, 4)
	releaseShared := make(chan struct{})
	upstreamCancelled := make(chan string, 4)

	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
		wakeStarted <- gwID
		if gwID == "gw-shared" {
			select {
			case <-releaseShared:
				writeJSON(w, http.StatusOK, WakeResult{
					GatewayID:  gwID,
					SleepState: SleepStateAwake,
					SleepEpoch: 2,
					Origin:     "http://10.4.1.2:3001",
				})
			case <-r.Context().Done():
				upstreamCancelled <- gwID
			}
			return
		}
		// gw-solo blocks until cancelled.
		<-r.Context().Done()
		upstreamCancelled <- gwID
	}))

	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:      "http://" + controllerAddr,
		AllowedOriginCIDRs: cidrs,
		DialContext:        netSim.dialContext,
	})
	defer coord.Close()

	// Case 1: 2 waiters on gw-shared; cancel waiter 1 -> waiter 2 still completes!
	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := coord.WaitAwakeWithIP(ctx1, "gw-shared", "http", "198.51.100.1")
		err1Ch <- err
	}()
	<-wakeStarted

	res2Ch := make(chan WakeResult, 1)
	err2Ch := make(chan error, 1)
	go func() {
		res, err := coord.WaitAwakeWithIP(context.Background(), "gw-shared", "http", "198.51.100.2")
		res2Ch <- res
		err2Ch <- err
	}()
	waitUntil(t, 2*time.Second, "2 waiters on gw-shared", func() bool {
		coord.holdMu.Lock()
		n := coord.perGatewayWaiters["gw-shared"]
		coord.holdMu.Unlock()
		return n == 2
	})

	cancel1()
	if err := <-err1Ch; err != context.Canceled {
		t.Fatalf("expected context.Canceled for waiter 1, got %v", err)
	}
	close(releaseShared)
	if err := <-err2Ch; err != nil {
		t.Fatalf("waiter 2 should succeed after waiter 1 cancelled, got %v", err)
	}
	if res := <-res2Ch; res.Origin != "http://10.4.1.2:3001" {
		t.Fatalf("unexpected waiter 2 result: %+v", res)
	}

	// Case 2: Only waiter on gw-solo cancels -> upstream wake RPC cancels cleanly & hold slots return to 0.
	ctxSolo, cancelSolo := context.WithCancel(context.Background())
	soloErrCh := make(chan error, 1)
	go func() {
		_, err := coord.WaitAwakeWithIP(ctxSolo, "gw-solo", "http", "198.51.100.3")
		soloErrCh <- err
	}()
	if gw := <-wakeStarted; gw != "gw-solo" {
		t.Fatalf("expected gw-solo wake, got %q", gw)
	}
	cancelSolo()
	if err := <-soloErrCh; err != context.Canceled {
		t.Fatalf("expected context.Canceled for gw-solo, got %v", err)
	}
	select {
	case gw := <-upstreamCancelled:
		if gw != "gw-solo" {
			t.Fatalf("expected gw-solo upstream cancel, got %q", gw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream wake cancellation when last waiter left")
	}

	coord.holdMu.Lock()
	defer coord.holdMu.Unlock()
	if coord.globalHoldWaiters != 0 || len(coord.perGatewayWaiters) != 0 || len(coord.perIPWaiters) != 0 {
		t.Fatalf("leaked hold counters: global=%d gw=%v ip=%v", coord.globalHoldWaiters, coord.perGatewayWaiters, coord.perIPWaiters)
	}
}

// --- 5. Hold Queue Bounds (Global, Per-Gateway, Per-IP -> 503 + Retry-After) ---

func TestSleepWakeHoldQueueBounds(t *testing.T) {
	netSim := newPipeNetwork(t)
	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16")
	releaseWake := make(chan struct{})

	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
		select {
		case <-releaseWake:
			writeJSON(w, http.StatusOK, WakeResult{
				GatewayID:  gwID,
				SleepState: SleepStateAwake,
				SleepEpoch: 2,
				Origin:     "http://10.4.0.5:3001",
			})
		case <-r.Context().Done():
		}
	}))
	netSim.serve("10.4.0.5:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))

	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:            "http://" + controllerAddr,
		AllowedOriginCIDRs:       cidrs,
		Authenticator:            func(_ *http.Request, _ string) bool { return true },
		MaxGlobalHoldWaiters:     3,
		MaxPerGatewayHoldWaiters: 2,
		MaxPerIPHoldWaiters:      2,
		HoldRetryAfterSeconds:    5,
		DialContext:              netSim.dialContext,
	})
	defer coord.Close()
	for _, gw := range []string{"gw-1", "gw-2", "gw-3"} {
		coord.upsertState(SleepSummary{GatewayID: gw, SleepState: SleepStateSleeping, SleepEpoch: 1})
	}

	router := NewRouter(RouterOptions{
		Namespace:   "octogee",
		DialContext: netSim.dialContext,
		SleepWake:   coord,
	})

	startHeld := func(gwID, remoteAddr string) <-chan *httptest.ResponseRecorder {
		ch := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest(http.MethodGet, "/g/"+gwID+"/test", nil)
			req.RemoteAddr = remoteAddr
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			ch <- rec
		}()
		return ch
	}

	// Fill per-gateway limit (2) on gw-1 from two distinct IPs.
	r1 := startHeld("gw-1", "198.51.100.1:1001")
	r2 := startHeld("gw-1", "198.51.100.2:1002")
	waitUntil(t, 2*time.Second, "2 held waiters on gw-1", func() bool {
		coord.holdMu.Lock()
		n := coord.perGatewayWaiters["gw-1"]
		coord.holdMu.Unlock()
		return n == 2
	})

	// 3rd request to gw-1 from a 3rd IP hits per-gateway limit -> 503 + Retry-After: 5.
	reqOverGW := httptest.NewRequest(http.MethodGet, "/g/gw-1/test", nil)
	reqOverGW.RemoteAddr = "198.51.100.3:1003"
	recOverGW := httptest.NewRecorder()
	router.ServeHTTP(recOverGW, reqOverGW)
	if recOverGW.Code != http.StatusServiceUnavailable || recOverGW.Header().Get("Retry-After") != "5" {
		t.Fatalf("per-gateway overflow: status=%d Retry-After=%q", recOverGW.Code, recOverGW.Header().Get("Retry-After"))
	}

	// 1st request to gw-2 from IP .1 succeeds (IP .1 now has 2 waiters, global now has 3).
	r3 := startHeld("gw-2", "198.51.100.1:1004")
	waitUntil(t, 2*time.Second, "global waiters == 3", func() bool {
		coord.holdMu.Lock()
		n := coord.globalHoldWaiters
		coord.holdMu.Unlock()
		return n == 3
	})

	// Request to gw-3 from fresh IP .9 hits global limit (3) -> 503 + Retry-After: 5.
	reqOverGlobal := httptest.NewRequest(http.MethodGet, "/g/gw-3/test", nil)
	reqOverGlobal.RemoteAddr = "198.51.100.9:1009"
	recOverGlobal := httptest.NewRecorder()
	router.ServeHTTP(recOverGlobal, reqOverGlobal)
	if recOverGlobal.Code != http.StatusServiceUnavailable || recOverGlobal.Header().Get("Retry-After") != "5" {
		t.Fatalf("global overflow: status=%d Retry-After=%q", recOverGlobal.Code, recOverGlobal.Header().Get("Retry-After"))
	}

	// Release all 3 held waiters and verify clean completion.
	close(releaseWake)
	for i, ch := range []<-chan *httptest.ResponseRecorder{r1, r2, r3} {
		rec := <-ch
		if rec.Code != http.StatusOK {
			t.Fatalf("held request %d failed: status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	// Separately test per-IP limit (2) when global limit allows more.
	releaseWake2 := make(chan struct{})
	controllerAddr2 := netSim.serve("controller2:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
		<-releaseWake2
		writeJSON(w, http.StatusOK, WakeResult{
			GatewayID:  gwID,
			SleepState: SleepStateAwake,
			SleepEpoch: 2,
			Origin:     "http://10.4.0.5:3001",
		})
	}))
	coord2 := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:            "http://" + controllerAddr2,
		AllowedOriginCIDRs:       cidrs,
		Authenticator:            func(_ *http.Request, _ string) bool { return true },
		MaxGlobalHoldWaiters:     10,
		MaxPerGatewayHoldWaiters: 10,
		MaxPerIPHoldWaiters:      1,
		HoldRetryAfterSeconds:    3,
		DialContext:              netSim.dialContext,
	})
	defer coord2.Close()
	coord2.upsertState(SleepSummary{GatewayID: "gw-ip1", SleepState: SleepStateSleeping, SleepEpoch: 1})
	coord2.upsertState(SleepSummary{GatewayID: "gw-ip2", SleepState: SleepStateSleeping, SleepEpoch: 1})
	router2 := NewRouter(RouterOptions{Namespace: "octogee", DialContext: netSim.dialContext, SleepWake: coord2})

	heldDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/g/gw-ip1/test", nil)
		req.RemoteAddr = "203.0.113.7:5000"
		rec := httptest.NewRecorder()
		router2.ServeHTTP(rec, req)
		heldDone <- rec.Code
	}()
	waitUntil(t, 2*time.Second, "per-IP waiter == 1", func() bool {
		coord2.holdMu.Lock()
		n := coord2.perIPWaiters["203.0.113.7"]
		coord2.holdMu.Unlock()
		return n == 1
	})

	// Second request from same IP to DIFFERENT gateway hits per-IP limit (1) -> 503 + Retry-After: 3.
	reqOverIP := httptest.NewRequest(http.MethodGet, "/g/gw-ip2/test", nil)
	reqOverIP.RemoteAddr = "203.0.113.7:5001"
	recOverIP := httptest.NewRecorder()
	router2.ServeHTTP(recOverIP, reqOverIP)
	if recOverIP.Code != http.StatusServiceUnavailable || recOverIP.Header().Get("Retry-After") != "3" {
		t.Fatalf("per-IP overflow: status=%d Retry-After=%q", recOverIP.Code, recOverIP.Header().Get("Retry-After"))
	}

	close(releaseWake2)
	if code := <-heldDone; code != http.StatusOK {
		t.Fatalf("expected 200 for held per-IP request, got %d", code)
	}
}

// --- 6. CIDR Validation (Wake & SSE Origins) ---

func TestSleepWakeOriginCIDRValidation(t *testing.T) {
	netSim := newPipeNetwork(t)
	var forbiddenDials atomic.Int32

	dialSpy := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "169.254.") || strings.Contains(addr, "evil.internal") {
			forbiddenDials.Add(1)
		}
		return netSim.dialContext(ctx, network, addr)
	}

	badOrigin := "http://169.254.169.254:3001"
	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
		writeJSON(w, http.StatusOK, WakeResult{
			GatewayID:  gwID,
			SleepState: SleepStateAwake,
			SleepEpoch: 5,
			Origin:     badOrigin,
		})
	}))

	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16, fd00:10::/48")
	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:      "http://" + controllerAddr,
		AllowedOriginCIDRs: cidrs,
		Authenticator:      func(_ *http.Request, _ string) bool { return true },
		DialContext:        dialSpy,
	})
	defer coord.Close()

	// Unit-level boundary checks across SSRF payloads.
	rejected := []string{
		"http://169.254.169.254:3001",
		"http://[::ffff:169.254.169.254]:3001",
		"http://evil.internal:3001",
		"http://10.5.0.1:3001",
		"http://127.0.0.1:3001",
		"http://user:pass@10.4.0.1:3001",
		"http://10.4.0.1:3001/extra",
		"ftp://10.4.0.1:3001",
	}
	for _, o := range rejected {
		if err := coord.ValidateOrigin(o); err == nil {
			t.Fatalf("expected ValidateOrigin(%q) to be rejected", o)
		}
	}
	for _, o := range []string{"http://10.4.2.19:3001", "http://[fd00:10::42]:3001"} {
		if err := coord.ValidateOrigin(o); err != nil {
			t.Fatalf("expected ValidateOrigin(%q) to be allowed, got %v", o, err)
		}
	}

	// Empty CIDR allowlist fails closed.
	emptyCIDRCoord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL: "http://" + controllerAddr,
	})
	defer emptyCIDRCoord.Close()
	if err := emptyCIDRCoord.ValidateOrigin("http://10.4.2.19:3001"); err == nil {
		t.Fatal("expected empty ALLOWED_GATEWAY_ORIGIN_CIDRS to reject all dynamic origins")
	}

	// End-to-end: Wake() returning out-of-CIDR origin returns 502 and NEVER dials it.
	coord.upsertState(SleepSummary{GatewayID: "gw-ssrf-wake", SleepState: SleepStateSleeping, SleepEpoch: 4})
	// End-to-end: SSE awake state with out-of-CIDR origin returns 502 and NEVER dials it.
	coord.upsertState(SleepSummary{GatewayID: "gw-ssrf-sse", SleepState: SleepStateAwake, SleepEpoch: 4, Origin: "http://169.254.169.254:3001"})

	router := NewRouter(RouterOptions{
		Namespace:   "octogee",
		DialContext: dialSpy,
		SleepWake:   coord,
	})

	for _, path := range []string{"/g/gw-ssrf-wake/chat", "/g/gw-ssrf-sse/chat"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: expected 502 on rejected CIDR origin, got %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	if forbiddenDials.Load() != 0 {
		t.Fatalf("expected 0 dials to forbidden origins, got %d", forbiddenDials.Load())
	}
}

// --- 7. Safe Single 502 / Connection-Refused Race-Fallback Retry ---

func TestSleepWakeSafe502RetryOnlyZeroBodyIdempotentAndNeverLaunch(t *testing.T) {
	netSim := newPipeNetwork(t)
	hmacSecret := []byte("retry-secret-key-0123456789abcdef")

	// Stale pod returns 502 (for gw-502), while gw-connrefused points to an unbound port (ECONNREFUSED).
	netSim.serve("10.4.0.10:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "stale-502")
	}))

	// Fresh woken pod returns 200 OK.
	var freshHits atomic.Int32
	freshAddr := netSim.serve("10.4.0.99:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		freshHits.Add(1)
		w.Header().Set("X-Pod", "fresh")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "fresh:"+r.Method+":"+r.URL.Path)
		}
	}))

	// Broken woken pod always returns 502 (verifies at-most-1 retry).
	var still502Hits atomic.Int32
	still502Addr := netSim.serve("10.4.0.88:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		still502Hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "still-502")
	}))

	var wakeCalls atomic.Int32
	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wakeCalls.Add(1)
		gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
		origin := "http://" + freshAddr
		if gwID == "gw-loop" {
			origin = "http://" + still502Addr
		}
		writeJSON(w, http.StatusOK, WakeResult{
			GatewayID:  gwID,
			SleepState: SleepStateAwake,
			SleepEpoch: 20,
			Origin:     origin,
		})
	}))

	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16")
	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:      "http://" + controllerAddr,
		AllowedOriginCIDRs: cidrs,
		AuthConfig:         WakeAuthConfig{HMACSecrets: [][]byte{hmacSecret}},
		DialContext:        netSim.dialContext,
	})
	defer coord.Close()

	router := NewRouter(RouterOptions{
		Namespace: "octogee",
		TargetOriginForGateway: func(_, gwID string) string {
			if gwID == "gw-refused" {
				return "http://10.4.0.77:3001" // nobody listening -> ECONNREFUSED
			}
			return "http://10.4.0.10:3001" // returns 502
		},
		DialContext: netSim.dialContext,
		SleepWake:   coord,
	})

	authCookie := func(gwID string) *http.Cookie {
		return &http.Cookie{
			Name:  DefaultEdgeSessionCookieName,
			Value: testSignHMAC2Part(t, hmacSecret, map[string]any{"gid": gwID, "abs": time.Now().Add(time.Hour).UnixMilli()}),
		}
	}

	// Allowed retries: GET, HEAD, OPTIONS (zero-body) on 502 and ECONNREFUSED.
	allowed := []struct {
		gwID   string
		method string
		path   string
	}{
		{"gw-get", http.MethodGet, "/g/gw-get/status"},
		{"gw-head", http.MethodHead, "/g/gw-head/status"},
		{"gw-opt", http.MethodOptions, "/g/gw-opt/status"},
		{"gw-refused", http.MethodGet, "/g/gw-refused/status"},
	}
	for _, tc := range allowed {
		coord.upsertState(SleepSummary{GatewayID: tc.gwID, SleepState: SleepStateAwake, SleepEpoch: 19})
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(authCookie(tc.gwID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Pod") != "fresh" {
			t.Fatalf("%s %s: expected 200 from fresh pod after single retry, got status=%d pod=%q body=%s",
				tc.method, tc.path, rec.Code, rec.Header().Get("X-Pod"), rec.Body.String())
		}
	}

	// Single-retry bound: if woken pod still returns 502, must not loop.
	wakeBefore := wakeCalls.Load()
	coord.upsertState(SleepSummary{GatewayID: "gw-loop", SleepState: SleepStateAwake, SleepEpoch: 19})
	loopReq := httptest.NewRequest(http.MethodGet, "/g/gw-loop/status", nil)
	loopReq.AddCookie(authCookie("gw-loop"))
	loopRec := httptest.NewRecorder()
	router.ServeHTTP(loopRec, loopReq)
	if loopRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when woken pod also returns 502, got %d", loopRec.Code)
	}
	if wakeCalls.Load()-wakeBefore != 1 || still502Hits.Load() != 1 {
		t.Fatalf("expected exactly 1 wake & 1 retry, got wakes=%d hits=%d", wakeCalls.Load()-wakeBefore, still502Hits.Load())
	}

	// Forbidden retries: POST, GET with body, chunked GET, /openclaw/launch/*, unauthenticated GET.
	wakeBeforeForbidden := wakeCalls.Load()
	launchTicket := testSignHMAC2Part(t, hmacSecret, map[string]any{"gid": "gw-launch", "abs": time.Now().Add(time.Hour).UnixMilli()})
	forbidden := []struct {
		name string
		gwID string
		req  func() *http.Request
	}{
		{
			name: "POST with empty body never retried",
			gwID: "gw-post-empty",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/g/gw-post-empty/action", nil)
				r.AddCookie(authCookie("gw-post-empty"))
				return r
			},
		},
		{
			name: "POST with JSON body never retried",
			gwID: "gw-post-body",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/g/gw-post-body/action", strings.NewReader(`{"x":1}`))
				r.AddCookie(authCookie("gw-post-body"))
				return r
			},
		},
		{
			name: "GET with non-zero body never retried",
			gwID: "gw-get-body",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/g/gw-get-body/status", strings.NewReader("payload"))
				r.AddCookie(authCookie("gw-get-body"))
				return r
			},
		},
		{
			name: "GET with chunked unknown length never retried",
			gwID: "gw-get-chunked",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/g/gw-get-chunked/status", io.NopCloser(bytes.NewReader(nil)))
				r.ContentLength = -1
				r.TransferEncoding = []string{"chunked"}
				r.AddCookie(authCookie("gw-get-chunked"))
				return r
			},
		},
		{
			name: "GET /openclaw/launch/* NEVER retried",
			gwID: "gw-launch",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/g/gw-launch/openclaw/launch/"+launchTicket, nil)
				r.AddCookie(authCookie("gw-launch"))
				return r
			},
		},
		{
			name: "Unauthenticated GET on 502 NEVER calls Wake",
			gwID: "gw-unauth",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "/g/gw-unauth/status", nil)
			},
		},
	}

	for _, tc := range forbidden {
		t.Run(tc.name, func(t *testing.T) {
			coord.upsertState(SleepSummary{GatewayID: tc.gwID, SleepState: SleepStateAwake, SleepEpoch: 19})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, tc.req())
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("expected original 502 without retry, got %d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
	if wakeCalls.Load() != wakeBeforeForbidden {
		t.Fatalf("expected 0 wake calls for forbidden retry cases, got %d", wakeCalls.Load()-wakeBeforeForbidden)
	}
}

// --- 8. Active WS Connection & Byte-Transfer Activity Tracker + 500-Entry Batch Cap ---

func TestSleepWakeActiveWSByteTransferActivityAndBatchCap(t *testing.T) {
	netSim := newPipeNetwork(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("activity-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	var nowMs atomic.Int64
	nowMs.Store(1_798_216_000_000)

	var (
		batchMu      sync.Mutex
		batches      []map[string]int64
		activityAuth string
	)
	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/sleep/activity":
			var req activityBatchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			batchMu.Lock()
			activityAuth = r.Header.Get("Authorization")
			batches = append(batches, req.Gateways)
			batchMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]int{"accepted": len(req.Gateways)})
		case "/internal/sleep/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))

	// WS upstream echoes bytes until client closes.
	upstreamAddr := netSim.serve("10.4.5.5:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		conn, _, err := rc.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		accept := wsAcceptKey(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_, _ = io.Copy(conn, conn)
	}))

	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16")
	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:         "http://" + controllerAddr,
		SATokenFile:           tokenFile,
		AllowedOriginCIDRs:    cidrs,
		ActivityFlushInterval: 25 * time.Millisecond,
		DialContext:           netSim.dialContext,
		Now:                   func() time.Time { return time.UnixMilli(nowMs.Load()) },
	})
	coord.upsertState(SleepSummary{
		GatewayID:  "gw-ws",
		SleepState: SleepStateAwake,
		SleepEpoch: 1,
		Origin:     "http://" + upstreamAddr,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord.Start(ctx)
	defer coord.Close()

	router := NewRouter(RouterOptions{
		Namespace:   "octogee",
		DialContext: netSim.dialContext,
		SleepWake:   coord,
	})
	routerAddr := netSim.serve("router:3001", router)

	// Open an active WebSocket session through proxyUpgrade.
	conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(conn, "GET /g/gw-ws/terminal HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", routerAddr)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("ws upgrade failed: err=%v resp=%v", err, resp)
	}

	// Verify activeConnections == 1 across session lifetime.
	waitUntil(t, 2*time.Second, "activeConnections == 1", func() bool {
		return coord.ActiveConnections("gw-ws") == 1
	})

	// Advance clock by 120s (past 90s idle threshold) and send terminal bytes over the open WS.
	t120 := int64(1_798_216_120_000)
	nowMs.Store(t120)
	if _, err := conn.Write([]byte("ls -la\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, err := br.Read(buf)
	if err != nil || string(buf[:n]) != "ls -la\n" {
		t.Fatalf("echo failed: n=%d err=%v data=%q", n, err, string(buf[:n]))
	}

	// Wait for periodic activity flusher to POST the updated timestamp >= t120.
	waitUntil(t, 2*time.Second, "activity batch flushed with timestamp >= t120", func() bool {
		batchMu.Lock()
		defer batchMu.Unlock()
		for _, b := range batches {
			if ts, ok := b["gw-ws"]; ok && ts >= t120 {
				return true
			}
		}
		return false
	})

	batchMu.Lock()
	gotAuth := activityAuth
	batchMu.Unlock()
	if gotAuth != "Bearer activity-sa-token" {
		t.Fatalf("expected SA bearer token on activity POST, got %q", gotAuth)
	}

	// Close WS and confirm activeConnections returns to 0.
	_ = conn.Close()
	waitUntil(t, 2*time.Second, "activeConnections returns to 0 after close", func() bool {
		return coord.ActiveConnections("gw-ws") == 0
	})

	// Verify max 500 entries per POST /internal/sleep/activity batch, first while
	// the timed flush may take some of them, then once it cannot.
	reported := func(prefix string) int {
		batchMu.Lock()
		defer batchMu.Unlock()
		seen := make(map[string]bool, 1050)
		for idx, b := range batches {
			if len(b) > MaxActivityBatchSize {
				t.Fatalf("batch[%d] exceeded max %d entries: got %d", idx, MaxActivityBatchSize, len(b))
			}
			for id := range b {
				if strings.HasPrefix(id, prefix) {
					seen[id] = true
				}
			}
		}
		return len(seen)
	}
	flush := func(prefix string) {
		for i := range 1050 {
			coord.RecordActivity(fmt.Sprintf("%s%04d", prefix, i))
		}
		if err := coord.FlushActivity(context.Background()); err != nil {
			t.Fatalf("FlushActivity failed: %v", err)
		}
	}
	flush("gw-batch-")
	waitUntil(t, 10*time.Second, "all 1,050 gateways reported", func() bool { return reported("gw-batch-") == 1050 })
	coord.Close()
	flush("gw-closed-")
	if got := reported("gw-closed-"); got != 1050 {
		t.Fatalf("%d gateways were reported when the flush returned, want 1050", got)
	}
}

// --- 9. NewServer Env Wiring (Optional vs Enabled) ---

func TestNewServerSleepWakeEnvWiring(t *testing.T) {
	netSim := newPipeNetwork(t)
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemPub := testEncodeEd25519PublicPEM(t, edPub)
	tokenFile := filepath.Join(t.TempDir(), "sa-token")
	if err := os.WriteFile(tokenFile, []byte("env-sa-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}

	wokenAddr := netSim.serve("10.8.1.7:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "env-woken-ok")
	}))

	controllerAddr := netSim.serve("sleep-ctrl:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-sa-jwt" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/internal/sleep/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			fmt.Fprint(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-env\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n")
			flusher.Flush()
			<-r.Context().Done()
		case "/internal/sleep/gw-env/wake":
			writeJSON(w, http.StatusOK, WakeResult{
				GatewayID:  "gw-env",
				SleepState: SleepStateAwake,
				SleepEpoch: 2,
				Origin:     "http://" + wokenAddr,
			})
		case "/internal/sleep/activity":
			writeJSON(w, http.StatusOK, map[string]int{"accepted": 1})
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	env := map[string]string{
		"K8S_NAMESPACE":                      "octogee",
		"SLEEP_WAKE_CONTROLLER_URL":          "http://" + controllerAddr,
		"SLEEP_WAKE_SA_TOKEN_FILE":           tokenFile,
		"ALLOWED_GATEWAY_ORIGIN_CIDRS":       "10.8.0.0/16",
		"SLEEP_WAKE_AUTH_ED25519_PUBLIC_KEY": pemPub,
	}
	router := NewServer(ServerOptions{
		Context:     ctx,
		Getenv:      func(k string) string { return env[k] },
		DialContext: netSim.dialContext,
	})
	defer router.Close()

	// Wait for SSE snapshot to populate gw-env as sleeping.
	waitUntil(t, 2*time.Second, "gw-env synced via SSE", func() bool {
		s, ok := router.sleepWake.Lookup("gw-env")
		return ok && s.SleepState == SleepStateSleeping
	})

	// Unauthenticated request fails with 401.
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/g/gw-env/ping", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", unauthRec.Code)
	}

	// Authenticated Ed25519 Bearer JWT wakes and routes directly to 10.8.1.7:3001.
	authReq := httptest.NewRequest(http.MethodGet, "/g/gw-env/ping", nil)
	authReq.Header.Set("Authorization", "Bearer "+testSignEd25519JWT(t, edPriv, map[string]any{
		"gatewayId": "gw-env",
		"exp":       time.Now().Add(time.Hour).Unix(),
	}))
	authRec := httptest.NewRecorder()
	router.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Body.String() != "env-woken-ok" {
		t.Fatalf("expected 200 env-woken-ok, got %d %q", authRec.Code, authRec.Body.String())
	}
}

func TestSleepWakeStandbyRetryAndStructuredErrors(t *testing.T) {
	netSim := newPipeNetwork(t)
	wokenAddr := netSim.serve("10.4.3.3:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "after-standby-retry")
	}))

	var standbyAttempts atomic.Int32
	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/internal/sleep/gw-standby/wake":
			if standbyAttempts.Add(1) == 1 {
				w.Header().Set("X-Octogee-Leader-Required", "true")
				w.Header().Set("Retry-After", "0")
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "standby", "code": "leader_required"})
				return
			}
			writeJSON(w, http.StatusOK, WakeResult{
				GatewayID:  "gw-standby",
				SleepState: SleepStateAwake,
				SleepEpoch: 2,
				Origin:     "http://" + wokenAddr,
			})
		case "/internal/sleep/gw-429/wake":
			w.Header().Set("Retry-After", "7")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "thrash limit", "code": "wake_rate_limited"})
		case "/internal/sleep/gw-504/wake":
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "timed out", "code": "wake_timeout"})
		case "/internal/sleep/gw-409/wake":
			writeJSON(w, http.StatusConflict, map[string]string{"error": "retiring", "code": "gateway_not_wakeable"})
		default:
			http.NotFound(w, r)
		}
	}))

	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16")
	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:      "http://" + controllerAddr,
		AllowedOriginCIDRs: cidrs,
		Authenticator:      func(_ *http.Request, _ string) bool { return true },
		DialContext:        netSim.dialContext,
	})
	defer coord.Close()
	for _, gw := range []string{"gw-standby", "gw-429", "gw-504", "gw-409"} {
		coord.upsertState(SleepSummary{GatewayID: gw, SleepState: SleepStateSleeping, SleepEpoch: 1})
	}

	router := NewRouter(RouterOptions{Namespace: "octogee", DialContext: netSim.dialContext, SleepWake: coord})

	recStandby := httptest.NewRecorder()
	router.ServeHTTP(recStandby, httptest.NewRequest(http.MethodGet, "/g/gw-standby/ok", nil))
	if recStandby.Code != http.StatusOK || recStandby.Body.String() != "after-standby-retry" || standbyAttempts.Load() != 2 {
		t.Fatalf("standby retry failed: status=%d body=%q attempts=%d", recStandby.Code, recStandby.Body.String(), standbyAttempts.Load())
	}

	rec429 := httptest.NewRecorder()
	router.ServeHTTP(rec429, httptest.NewRequest(http.MethodGet, "/g/gw-429/ok", nil))
	if rec429.Code != http.StatusTooManyRequests || rec429.Header().Get("Retry-After") != "7" {
		t.Fatalf("429 mapping failed: status=%d Retry-After=%q", rec429.Code, rec429.Header().Get("Retry-After"))
	}

	rec504 := httptest.NewRecorder()
	router.ServeHTTP(rec504, httptest.NewRequest(http.MethodGet, "/g/gw-504/ok", nil))
	if rec504.Code != http.StatusGatewayTimeout {
		t.Fatalf("504 mapping failed: status=%d", rec504.Code)
	}

	rec409 := httptest.NewRecorder()
	router.ServeHTTP(rec409, httptest.NewRequest(http.MethodGet, "/g/gw-409/ok", nil))
	if rec409.Code != http.StatusConflict {
		t.Fatalf("409 mapping failed: status=%d", rec409.Code)
	}
}

func TestNewServerSleepWakeDisabledWhenEnvUnset(t *testing.T) {
	router := NewServer(ServerOptions{
		Getenv: func(k string) string {
			if k == "K8S_NAMESPACE" {
				return "octogee"
			}
			return ""
		},
	})
	defer router.Close()
	if router.sleepWake != nil {
		t.Fatal("expected sleepWake to be nil when SLEEP_WAKE_CONTROLLER_URL is unset")
	}
}

type testSleepRoundTripFunc func(*http.Request) (*http.Response, error)

func (f testSleepRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSleepWakeHardeningSecretsCacheActivityAndOriginZone(t *testing.T) {
	// 1. Malformed base64:/hex: prefixed secrets must be skipped (never treated as literal keys).
	if got := parseHMACSecrets("base64:!!!bad!!!,hex:nothex"); len(got) != 0 {
		t.Fatalf("expected 0 secrets for malformed prefixed entries, got %d", len(got))
	}
	if got := parseHMACSecrets("base64:!!!bad!!!,valid-raw"); len(got) != 1 || string(got[0]) != "valid-raw" {
		t.Fatalf("unexpected parsed secrets: %q", got)
	}

	// 2. ticketCacheOrder must compact expired entries rather than growing unboundedly.
	curTime := time.Unix(1_798_220_000, 0)
	cidrs, _ := ParseAllowedCIDRs("10.4.0.0/16,fe80::/10")
	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:         "http://127.0.0.1:1",
		AllowedOriginCIDRs:    cidrs,
		TicketCacheTTL:        time.Second,
		TicketCacheMaxEntries: 4,
		Now:                   func() time.Time { return curTime },
		HTTPClient: &http.Client{
			Transport: testSleepRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"accepted":1}`)),
				}, nil
			}),
		},
	})
	defer coord.Close()

	for i := 0; i < 40; i++ {
		curTime = curTime.Add(2 * time.Second)
		key := sha256.Sum256([]byte(fmt.Sprintf("gw-1\x00ticket-%d", i)))
		coord.cacheVerifiedTicket(key, curTime)
	}
	coord.ticketCacheMu.Lock()
	orderLen := len(coord.ticketCacheOrder)
	coord.ticketCacheMu.Unlock()
	if orderLen > 8 {
		t.Fatalf("ticketCacheOrder leaked: len=%d, want <= 8", orderLen)
	}

	// 3. Activity map entries are evicted on FlushActivity once idle & flushed.
	coord.RecordActivity("gw-ephemeral-1")
	if err := coord.FlushActivity(context.Background()); err != nil {
		t.Fatalf("FlushActivity err = %v", err)
	}
	coord.activityMu.RLock()
	actLen := len(coord.activity)
	coord.activityMu.RUnlock()
	if actLen != 0 {
		t.Fatalf("expected flushed idle activity entry evicted, got %d entries", actLen)
	}

	// 4. ValidateOrigin rejects IPv6 zone identifiers.
	if err := coord.ValidateOrigin("http://[fe80::1%25eth0]:3001"); err == nil {
		t.Fatal("expected ValidateOrigin to reject IPv6 zone identifier")
	}
}

func TestSleepWakeActivityConcurrentFlushRemoveStateAndRetryNoLoss(t *testing.T) {
	inFlightFlush := make(chan struct{})
	releaseFlush := make(chan struct{})
	var flushAttempt atomic.Int32
	var flushedMu sync.Mutex
	var flushedGateways []map[string]int64

	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL: "http://127.0.0.1:1",
		HTTPClient: &http.Client{
			Transport: testSleepRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				attempt := flushAttempt.Add(1)
				var payload activityBatchRequest
				_ = json.NewDecoder(r.Body).Decode(&payload)
				if attempt == 1 {
					close(inFlightFlush)
					<-releaseFlush
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("temporary failure")),
					}, nil
				}
				flushedMu.Lock()
				flushedGateways = append(flushedGateways, payload.Gateways)
				flushedMu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"accepted":1}`)),
				}, nil
			}),
		},
	})
	defer coord.Close()

	// Seed state & activity for gw-race, then start a FlushActivity that will fail.
	coord.upsertState(SleepSummary{GatewayID: "gw-race", SleepState: SleepStateAwake, SleepEpoch: 1})
	coord.RecordActivity("gw-race")

	flushErrCh := make(chan error, 1)
	go func() {
		flushErrCh <- coord.FlushActivity(context.Background())
	}()
	<-inFlightFlush

	// While the flush HTTP POST is in flight, removeState runs concurrently and
	// MUST NOT evict the in-flight entry (otherwise the failed flush retry is lost).
	coord.removeState("gw-race")
	close(releaseFlush)

	if err := <-flushErrCh; err == nil {
		t.Fatal("expected first FlushActivity attempt to return error")
	}

	// Next FlushActivity must still have gw-race dirty and successfully flush it.
	if err := coord.FlushActivity(context.Background()); err != nil {
		t.Fatalf("retry FlushActivity err = %v", err)
	}
	flushedMu.Lock()
	foundRetry := false
	for _, batch := range flushedGateways {
		if batch["gw-race"] > 0 {
			foundRetry = true
		}
	}
	flushedMu.Unlock()
	if !foundRetry {
		t.Fatalf("expected failed flush for gw-race to be retried after concurrent removeState; flushed=%v", flushedGateways)
	}

	// Exercise concurrent TrackConnection + RecordActivity + removeState + FlushActivity under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				rel := coord.TrackConnection("gw-conn-race")
				if coord.ActiveConnections("gw-conn-race") <= 0 {
					t.Errorf("active connections dropped to <= 0 while connection held")
				}
				coord.RecordActivity("gw-conn-race")
				coord.upsertState(SleepSummary{GatewayID: "gw-conn-race", SleepState: SleepStateAwake, SleepEpoch: int64(j + 1)})
				coord.removeState("gw-conn-race")
				_ = coord.FlushActivity(context.Background())
				rel()
			}
		}()
	}
	wg.Wait()
	if got := coord.ActiveConnections("gw-conn-race"); got != 0 {
		t.Fatalf("ActiveConnections after all releases = %d, want 0", got)
	}
	if err := coord.FlushActivity(context.Background()); err != nil {
		t.Fatalf("final FlushActivity err = %v", err)
	}

	// Verify RecordActivity samples c.now() INSIDE activityMu so a caller blocked
	// behind an eviction never recreates an evicted entry with an older timestamp.
	var clockMs atomic.Int64
	clockMs.Store(1000)
	orderedCoord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL: "http://127.0.0.1:1",
		Now:           func() time.Time { return time.UnixMilli(clockMs.Load()) },
		HTTPClient: &http.Client{
			Transport: testSleepRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"accepted":1}`)),
				}, nil
			}),
		},
	})
	defer orderedCoord.Close()

	// Hold activityMu while launching RecordActivity, advance the clock to 5000,
	// then release activityMu: RecordActivity must sample 5000 (not pre-lock 1000).
	orderedCoord.activityMu.Lock()
	recDone := make(chan struct{})
	go func() {
		defer close(recDone)
		orderedCoord.RecordActivity("gw-clock-order")
	}()
	time.Sleep(10 * time.Millisecond)
	clockMs.Store(5000)
	orderedCoord.activityMu.Unlock()
	<-recDone

	orderedCoord.activityMu.RLock()
	gotTs := orderedCoord.activity["gw-clock-order"].lastActivityMs
	orderedCoord.activityMu.RUnlock()
	if gotTs != 5000 {
		t.Fatalf("RecordActivity recorded timestamp %d, want 5000 (must sample clock under activityMu)", gotTs)
	}
}

func TestSleepWakeVerifyTypAudIssClaims(t *testing.T) {
	hmacSecret := []byte("typ-aud-iss-secret-key-0123456789")
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_798_220_000, 0).UTC()
	futureExp := now.Add(10 * time.Minute).Unix()

	signJWTWithHeader := func(hdr string, claims map[string]any) string {
		t.Helper()
		hdrB64 := base64.RawURLEncoding.EncodeToString([]byte(hdr))
		raw, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		input := hdrB64 + "." + base64.RawURLEncoding.EncodeToString(raw)
		sig := ed25519.Sign(edPriv, []byte(input))
		return input + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	defaultAuth := NewSignedWakeAuthenticator(WakeAuthConfig{
		HMACSecrets:       [][]byte{hmacSecret},
		Ed25519PublicKeys: []ed25519.PublicKey{edPub},
		Now:               func() time.Time { return now },
	})
	pinnedAuth := NewSignedWakeAuthenticator(WakeAuthConfig{
		HMACSecrets:       [][]byte{hmacSecret},
		Ed25519PublicKeys: []ed25519.PublicKey{edPub},
		AllowedIssuers:    []string{"https://issuer.octogee.test"},
		AllowedAudiences:  []string{"octogee-gateway-router"},
		Now:               func() time.Time { return now },
	})

	reqWithBearer := func(tok string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/g/gw-1/chat", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}

	cases := []struct {
		name string
		auth WakeAuthenticator
		tok  string
		want bool
	}{
		{"default omits typ/aud/iss", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp}), true},
		{"default typ JWT uppercase", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp}), true},
		{"default typ jwt lowercase", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"jwt"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp}), true},
		{"default rejects typ at+jwt", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"at+jwt"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp}), false},
		{"default rejects typ empty", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":""}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp}), false},
		{"default rejects typ null", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":null}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp}), false},
		{"default accepts matching aud string", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": "gw-1"}), true},
		{"default accepts matching aud list", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": []string{"other", "gw-1"}}), true},
		{"default rejects wrong aud", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": "octogee-api"}), false},
		{"default rejects empty aud array", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": []string{}}), false},
		{"default rejects null aud", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": nil}), false},
		{"default rejects empty string in aud list", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": []string{"gw-1", ""}}), false},
		{"default rejects unexpected iss", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": "https://other.example"}), false},
		{"default rejects null iss", defaultAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": nil}), false},
		{"default 2-part rejects wrong aud", defaultAuth, testSignHMAC2Part(t, hmacSecret, map[string]any{"gid": "gw-1", "exp": futureExp, "aud": "other"}), false},
		{"default 2-part rejects unexpected iss", defaultAuth, testSignHMAC2Part(t, hmacSecret, map[string]any{"gid": "gw-1", "exp": futureExp, "iss": "https://other.example"}), false},
		{"pinned accepts matching iss and aud", pinnedAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": "https://issuer.octogee.test", "aud": "octogee-gateway-router"}), true},
		{"pinned accepts matching aud array", pinnedAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": "https://issuer.octogee.test", "aud": []string{"other", "octogee-gateway-router"}}), true},
		{"pinned rejects missing iss", pinnedAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "aud": "octogee-gateway-router"}), false},
		{"pinned rejects wrong iss", pinnedAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": "https://evil.test", "aud": "octogee-gateway-router"}), false},
		{"pinned rejects missing aud", pinnedAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": "https://issuer.octogee.test"}), false},
		{"pinned rejects wrong aud", pinnedAuth, signJWTWithHeader(`{"alg":"EdDSA","typ":"JWT"}`, map[string]any{"gatewayId": "gw-1", "exp": futureExp, "iss": "https://issuer.octogee.test", "aud": "gw-1"}), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.auth(reqWithBearer(tc.tok), "gw-1"); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
