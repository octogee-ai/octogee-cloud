package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSleepWakeOpaqueTicketVerificationFallbackAndCache(t *testing.T) {
	netSim := newPipeNetwork(t)
	tokenFile := filepath.Join(t.TempDir(), "sa-token")
	if err := os.WriteFile(tokenFile, []byte("projected-sleep-sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hmacSecret := []byte("shared-edge-router-hmac-secret-32b")
	wokenAddr := netSim.serve("10.4.3.10:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "woken:"+r.URL.Path)
	}))

	var wakeCalls atomic.Int32
	controllerAddr := netSim.serve("controller:8081", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/wake") {
			wakeCalls.Add(1)
			gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
			writeJSON(w, http.StatusOK, WakeResult{
				GatewayID:  gwID,
				SleepState: SleepStateAwake,
				SleepEpoch: 20,
				Origin:     "http://" + wokenAddr,
				WakeMode:   "snapshot",
				CacheTier:  "warm",
			})
			return
		}
		http.NotFound(w, r)
	}))

	var (
		verifyCalls atomic.Int32
		mu          sync.Mutex
		validSet    = map[string]bool{
			"gw-launch|opaque-launch-ticket-1": true,
			"gw-ws|opaque-ws-ticket-1":         true,
			"gw-ws-path|opaque-ws-path-1":      true,
		}
		verifyDelay  time.Duration
		verifyStatus int
		lastAuth     string
	)
	verifierAddr := netSim.serve("octogee-api:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/sleep/verify-edge-ticket" {
			http.NotFound(w, r)
			return
		}
		verifyCalls.Add(1)
		mu.Lock()
		delay := verifyDelay
		forcedStatus := verifyStatus
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if forcedStatus != 0 {
			writeJSON(w, forcedStatus, map[string]any{"valid": false})
			return
		}
		var req opaqueTicketVerifyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"valid": false})
			return
		}
		mu.Lock()
		ok := validSet[req.GatewayID+"|"+req.Ticket]
		mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"valid": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"valid": true})
	}))

	cidrs, err := ParseAllowedCIDRs("10.4.0.0/16")
	if err != nil {
		t.Fatal(err)
	}

	var nowMu sync.Mutex
	curNow := time.Unix(1_798_220_000, 0).UTC()
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	coord := NewSleepWakeCoordinator(SleepWakeOptions{
		ControllerURL:         "http://" + controllerAddr,
		TicketVerifyURL:       "http://" + verifierAddr + "/internal/sleep/verify-edge-ticket",
		TicketVerifyTimeout:   150 * time.Millisecond,
		TicketCacheTTL:        15 * time.Second,
		TicketCacheMaxEntries: 4,
		SATokenFile:           tokenFile,
		AllowedOriginCIDRs:    cidrs,
		AuthConfig: WakeAuthConfig{
			HMACSecrets: [][]byte{hmacSecret},
			Now:         nowFn,
		},
		DialContext: netSim.dialContext,
		Now:         nowFn,
	})
	defer coord.Close()

	router := NewRouter(RouterOptions{
		Namespace:   "octogee",
		DialContext: netSim.dialContext,
		SleepWake:   coord,
	})

	// 1. Opaque launch ticket wakes sleeping gateway via verifier fallback.
	coord.upsertState(SleepSummary{GatewayID: "gw-launch", SleepState: SleepStateSleeping, SleepEpoch: 10})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/g/gw-launch/openclaw/launch/opaque-launch-ticket-1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "woken:/api/g/gw-launch/openclaw/launch/opaque-launch-ticket-1") {
		t.Fatalf("launch wake failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if verifyCalls.Load() != 1 || wakeCalls.Load() != 1 {
		t.Fatalf("expected 1 verify + 1 wake call, got verify=%d wake=%d", verifyCalls.Load(), wakeCalls.Load())
	}
	mu.Lock()
	if lastAuth != "Bearer projected-sleep-sa-jwt" {
		mu.Unlock()
		t.Fatalf("verifier Authorization = %q, want Bearer projected-sleep-sa-jwt", lastAuth)
	}
	mu.Unlock()

	// 2. Positive cache hit avoids second verifier RPC within 15s TTL.
	if !coord.AuthenticateWake(httptest.NewRequest(http.MethodGet, "/g/gw-launch/openclaw/launch/opaque-launch-ticket-1", nil), "gw-launch") {
		t.Fatal("expected cached positive auth")
	}
	if verifyCalls.Load() != 1 {
		t.Fatalf("expected cache hit (verifyCalls=1), got %d", verifyCalls.Load())
	}

	// 3. After TTL expires, verifier is consulted again.
	advance(16 * time.Second)
	if !coord.AuthenticateWake(httptest.NewRequest(http.MethodGet, "/g/gw-launch/openclaw/launch/opaque-launch-ticket-1", nil), "gw-launch") {
		t.Fatal("expected re-verification after cache TTL expiry")
	}
	if verifyCalls.Load() != 2 {
		t.Fatalf("expected verifyCalls=2 after expiry, got %d", verifyCalls.Load())
	}

	// 4. Opaque WS ticket via query param (?ticket=) and path (/g/<gw>/api/openclaw/ws/<ticket>) both work.
	coord.upsertState(SleepSummary{GatewayID: "gw-ws", SleepState: SleepStateSleeping, SleepEpoch: 10})
	recWS := httptest.NewRecorder()
	router.ServeHTTP(recWS, httptest.NewRequest(http.MethodGet, "/g/gw-ws/ws?ticket=opaque-ws-ticket-1", nil))
	if recWS.Code != http.StatusOK {
		t.Fatalf("ws query ticket wake failed: status=%d body=%s", recWS.Code, recWS.Body.String())
	}

	coord.upsertState(SleepSummary{GatewayID: "gw-ws-path", SleepState: SleepStateSleeping, SleepEpoch: 10})
	recWSPath := httptest.NewRecorder()
	router.ServeHTTP(recWSPath, httptest.NewRequest(http.MethodGet, "/g/gw-ws-path/api/openclaw/ws/opaque-ws-path-1", nil))
	if recWSPath.Code != http.StatusOK {
		t.Fatalf("ws path ticket wake failed: status=%d body=%s", recWSPath.Code, recWSPath.Body.String())
	}

	// 5. Companion signed octogee_gw_session cookie verifies locally with ZERO verifier calls.
	beforeCookieCalls := verifyCalls.Load()
	cookieReq := httptest.NewRequest(http.MethodGet, "/g/gw-cookie/openclaw/new", nil)
	cookieReq.AddCookie(&http.Cookie{
		Name: DefaultEdgeSessionCookieName,
		Value: testSignHMAC2Part(t, hmacSecret, map[string]any{
			"gatewayId": "gw-cookie",
			"uid":       "user-1",
			"exp":       nowFn().Add(time.Hour).Unix(),
		}),
	})
	if !coord.AuthenticateWake(cookieReq, "gw-cookie") {
		t.Fatal("expected signed octogee_gw_session cookie to authenticate locally")
	}
	if verifyCalls.Load() != beforeCookieCalls {
		t.Fatalf("signed cookie should not call verifier; got %d extra calls", verifyCalls.Load()-beforeCookieCalls)
	}

	// 6. Invalid ticket, wrong gateway, 500 error, and timeout all fail closed (401) and do NOT wake.
	coord.upsertState(SleepSummary{GatewayID: "gw-bad", SleepState: SleepStateSleeping, SleepEpoch: 10})
	wakesBeforeBad := wakeCalls.Load()

	// Unknown ticket
	recBad := httptest.NewRecorder()
	router.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/g/gw-bad/openclaw/launch/unknown-ticket", nil))
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("unknown ticket status = %d, want 401", recBad.Code)
	}

	// Cross-gateway ticket (valid for gw-launch, NOT gw-bad)
	recCross := httptest.NewRecorder()
	router.ServeHTTP(recCross, httptest.NewRequest(http.MethodGet, "/g/gw-bad/openclaw/launch/opaque-launch-ticket-1", nil))
	if recCross.Code != http.StatusUnauthorized {
		t.Fatalf("cross-gateway ticket status = %d, want 401", recCross.Code)
	}

	// Verifier 500 error
	mu.Lock()
	verifyStatus = http.StatusInternalServerError
	mu.Unlock()
	rec500 := httptest.NewRecorder()
	router.ServeHTTP(rec500, httptest.NewRequest(http.MethodGet, "/g/gw-bad/openclaw/launch/err-ticket", nil))
	if rec500.Code != http.StatusUnauthorized {
		t.Fatalf("verifier 500 status = %d, want 401", rec500.Code)
	}

	// Verifier timeout
	mu.Lock()
	verifyStatus = 0
	verifyDelay = 400 * time.Millisecond
	mu.Unlock()
	recTimeout := httptest.NewRecorder()
	router.ServeHTTP(recTimeout, httptest.NewRequest(http.MethodGet, "/g/gw-bad/openclaw/launch/slow-ticket", nil))
	if recTimeout.Code != http.StatusUnauthorized {
		t.Fatalf("verifier timeout status = %d, want 401", recTimeout.Code)
	}
	mu.Lock()
	verifyDelay = 0
	mu.Unlock()

	if wakeCalls.Load() != wakesBeforeBad {
		t.Fatalf("expected 0 wakes for failed ticket verifications, got %d", wakeCalls.Load()-wakesBeforeBad)
	}

	// 7. Cache eviction honors TicketCacheMaxEntries=4.
	for i := 0; i < 6; i++ {
		tok := "cap-ticket-" + strconv.Itoa(i)
		mu.Lock()
		validSet["gw-cap|"+tok] = true
		mu.Unlock()
		req := httptest.NewRequest(http.MethodGet, "/g/gw-cap/openclaw/launch/"+tok, nil)
		if !coord.AuthenticateWake(req, "gw-cap") {
			t.Fatalf("expected %s to verify", tok)
		}
	}
	coord.ticketCacheMu.Lock()
	cacheSize := len(coord.ticketCache)
	coord.ticketCacheMu.Unlock()
	if cacheSize > 4 {
		t.Fatalf("ticketCache exceeded max entries: got %d, want <= 4", cacheSize)
	}
}

func TestSleepWakeOpaqueTicketFailsClosedWhenVerifierUnconfigured(t *testing.T) {
	coord := NewSleepWakeCoordinatorFromEnv(func(k string) string {
		switch k {
		case "SLEEP_WAKE_CONTROLLER_URL":
			return "http://glm-controller-leader:8080"
		default:
			return ""
		}
	}, nil, nil, nil, nil)
	if coord == nil {
		t.Fatal("expected coordinator")
	}
	defer coord.Close()

	req := httptest.NewRequest(http.MethodGet, "/g/gw-1/openclaw/launch/opaque-ticket-abc", nil)
	if coord.AuthenticateWake(req, "gw-1") {
		t.Fatal("expected fail-closed false when SLEEP_WAKE_TICKET_VERIFY_URL is unset")
	}
}

func TestNewSleepWakeCoordinatorFromEnvWiresTicketVerifyURL(t *testing.T) {
	coord := NewSleepWakeCoordinatorFromEnv(func(k string) string {
		switch k {
		case "SLEEP_WAKE_CONTROLLER_URL":
			return "http://glm-controller-leader:8080"
		case "SLEEP_WAKE_TICKET_VERIFY_URL":
			return "http://octogee-api.octogee.svc.cluster.local:3001/internal/sleep/verify-edge-ticket"
		case "SLEEP_WAKE_TICKET_VERIFY_TIMEOUT_MS":
			return "1500"
		case "SLEEP_WAKE_TICKET_CACHE_TTL_MS":
			return "12000"
		default:
			return ""
		}
	}, nil, nil, nil, nil)
	if coord == nil {
		t.Fatal("expected coordinator")
	}
	defer coord.Close()
	if coord.ticketVerifyURL != "http://octogee-api.octogee.svc.cluster.local:3001/internal/sleep/verify-edge-ticket" {
		t.Fatalf("ticketVerifyURL = %q", coord.ticketVerifyURL)
	}
	if coord.ticketVerifyTimeout != 1500*time.Millisecond {
		t.Fatalf("ticketVerifyTimeout = %v", coord.ticketVerifyTimeout)
	}
	if coord.ticketCacheTTL != 12*time.Second {
		t.Fatalf("ticketCacheTTL = %v", coord.ticketCacheTTL)
	}
}
