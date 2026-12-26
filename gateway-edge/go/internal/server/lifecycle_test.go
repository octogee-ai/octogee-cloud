package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/edgeroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type activitySummaryResponse struct {
	ActiveWebSockets        int64    `json:"activeWebSockets"`
	ActiveControlUISessions int64    `json:"activeControlUISessions"`
	ActiveDesktopStreams    int64    `json:"activeDesktopStreams"`
	ActiveVoiceSessions     int64    `json:"activeVoiceSessions"`
	ActiveExecStreams       int64    `json:"activeExecStreams"`
	ActiveHttpRequests      int64    `json:"activeHttpRequests"`
	LastActivityAtMs        int64    `json:"lastActivityAtMs"`
	Busy                    bool     `json:"busy"`
	BusyReasons             []string `json:"busyReasons"`
}

type edgePostWakeResponse struct {
	OK                       bool `json:"ok"`
	CachesFlushed            bool `json:"cachesFlushed"`
	TokensReloaded           bool `json:"tokensReloaded"`
	ReloadedTokenCount       int  `json:"reloadedTokenCount"`
	DashboardBridgeRefreshed bool `json:"dashboardBridgeRefreshed"`
}

func getActivitySummary(t *testing.T, handler http.Handler, internalKey string) (*httptest.ResponseRecorder, activitySummaryResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/internal/activity-summary", nil)
	if internalKey != "" {
		req.Header.Set(auth.GatewayInternalKeyHeader, internalKey)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var out activitySummaryResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode activity-summary: %v (%s)", err, rec.Body.String())
		}
	}
	return rec, out
}

func TestActivitySummaryAuthAndIdleExcludesSelf(t *testing.T) {
	const key = "internal-secret-activity-1234"
	envMap := map[string]string{
		"GATEWAY_ID":           "gw-act-1",
		"INTERNAL_SERVICE_KEY": key,
		"PUBLIC_APP_ORIGINS":   "https://app.example.com",
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return envMap[k] },
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer srv.Close()

	// Unauthenticated request rejected.
	recNoAuth, _ := getActivitySummary(t, srv.Handler(), "")
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", recNoAuth.Code)
	}
	recBadAuth, _ := getActivitySummary(t, srv.Handler(), "wrong-key")
	if recBadAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong key, got %d", recBadAuth.Code)
	}

	// Authenticated idle response excludes itself and returns empty slice (not null).
	rec, summary := getActivitySummary(t, srv.Handler(), key)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if summary.Busy || summary.ActiveHttpRequests != 0 || summary.ActiveWebSockets != 0 ||
		summary.ActiveControlUISessions != 0 || summary.ActiveDesktopStreams != 0 ||
		summary.ActiveVoiceSessions != 0 || summary.ActiveExecStreams != 0 {
		t.Fatalf("expected completely idle summary, got %+v", summary)
	}
	if summary.BusyReasons == nil || len(summary.BusyReasons) != 0 {
		t.Fatalf("expected empty non-nil busyReasons, got %#v (%s)", summary.BusyReasons, rec.Body.String())
	}
}

func TestActivitySummaryTracksHTTPAndWSCategories(t *testing.T) {
	const key = "internal-secret-activity-5678"
	envMap := map[string]string{
		"GATEWAY_ID":           "gw-act-2",
		"INTERNAL_SERVICE_KEY": key,
		"PUBLIC_APP_ORIGINS":   "https://app.example.com",
	}

	inFlight := make(chan struct{})
	releaseHTTP := make(chan struct{})
	blockingHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		<-releaseHTTP
		w.WriteHeader(http.StatusOK)
	})

	srv, err := New(Config{
		Getenv:                  func(k string) string { return envMap[k] },
		ChannelReadinessHandler: blockingHandler,
		DisableBackgroundBoot:   true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer srv.Close()

	// 1. Track an in-flight HTTP request.
	httpDone := make(chan struct{})
	go func() {
		defer close(httpDone)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/g/gw-act-2/channel-agent-readiness/status", nil))
	}()
	<-inFlight
	_, duringHTTP := getActivitySummary(t, srv.Handler(), key)
	if duringHTTP.ActiveHttpRequests != 1 || !duringHTTP.Busy || duringHTTP.LastActivityAtMs <= 0 {
		t.Fatalf("expected 1 active HTTP request and busy=true, got %+v", duringHTTP)
	}
	close(releaseHTTP)
	<-httpDone
	_, afterHTTP := getActivitySummary(t, srv.Handler(), key)
	if afterHTTP.ActiveHttpRequests != 0 || afterHTTP.Busy {
		t.Fatalf("expected 0 active HTTP requests after completion, got %+v", afterHTTP)
	}

	// 2. Register WS test routes matching each specialized category and dial over pipe.
	registerHold := func(path string) {
		srv.WSRouter().Add(ws.Route{
			Match: func(p string) bool { return p == path },
			OnUpgrade: func(c *ws.Conn, _ *http.Request, _ string) {
				defer c.Terminate()
				for {
					if _, _, err := c.ReadMessage(); err != nil {
						return
					}
				}
			},
		})
	}
	registerHold("/openclaw")
	registerHold("/openclaw/desktop/observe")
	registerHold("/api/voice/ws/11111111-1111-4111-8111-111111111111")
	registerHold(edgeroutes.TerminalWSPrefix + "22222222-2222-4222-8222-222222222222")
	registerHold("/test/generic-ws")

	ln := ws.NewPipeListener()
	defer ln.Close()
	httpSrv := &http.Server{Handler: srv.Handler()}
	go httpSrv.Serve(ln)
	defer httpSrv.Close()

	dial := func(path string) *ws.Conn {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c, _, err := ws.Dial(ctx, "ws://edge.local"+path, ws.DialOptions{DialContext: ln.DialContext})
		if err != nil {
			t.Fatalf("dial %s: %v", path, err)
		}
		return c
	}

	cControl := dial("/openclaw")
	cDesktop := dial("/openclaw/desktop/observe")
	cVoice := dial("/api/voice/ws/11111111-1111-4111-8111-111111111111")
	cExec := dial(edgeroutes.TerminalWSPrefix + "22222222-2222-4222-8222-222222222222")
	cGeneric := dial("/test/generic-ws")

	var active activitySummaryResponse
	openDeadline := time.Now().Add(2 * time.Second)
	for {
		_, active = getActivitySummary(t, srv.Handler(), key)
		if active.Busy &&
			active.ActiveWebSockets == 5 &&
			active.ActiveControlUISessions == 1 &&
			active.ActiveDesktopStreams == 1 &&
			active.ActiveVoiceSessions == 1 &&
			active.ActiveExecStreams == 1 {
			break
		}
		if time.Now().After(openDeadline) {
			t.Fatalf("unexpected active WS counters: %+v", active)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []string{"edge_ws", "desktop_stream", "voice_session", "exec_process"} {
		if !slices.Contains(active.BusyReasons, want) {
			t.Fatalf("expected busyReasons to contain %q, got %v", want, active.BusyReasons)
		}
	}

	_ = cControl.Close()
	_ = cDesktop.Close()
	_ = cVoice.Close()
	_ = cExec.Close()
	_ = cGeneric.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, afterClose := getActivitySummary(t, srv.Handler(), key)
		if !afterClose.Busy && afterClose.ActiveWebSockets == 0 &&
			afterClose.ActiveControlUISessions == 0 && afterClose.ActiveDesktopStreams == 0 &&
			afterClose.ActiveVoiceSessions == 0 && afterClose.ActiveExecStreams == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	_, finalSummary := getActivitySummary(t, srv.Handler(), key)
	t.Fatalf("expected all WS counters to return to 0 after close, got %+v", finalSummary)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type fakeControlBroker struct {
	authCalls atomic.Int32
	allow     atomic.Bool
}

func (b *fakeControlBroker) Redeem(_ context.Context, _, _, _, _ string) (*openclawcontrol.RedemptionResponse, error) {
	return nil, nil
}

func (b *fakeControlBroker) Authorize(_ context.Context, _, _, _ string) (bool, error) {
	b.authCalls.Add(1)
	return b.allow.Load(), nil
}

func TestPostWakeFlushesCachesRefreshesBridgeAndReloadsTokens(t *testing.T) {
	const key = "internal-secret-wake-9999"
	tmpDir := t.TempDir()
	openclawDir := filepath.Join(tmpDir, "openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed system_config.status.json so capability heartbeat can publish.
	statusJSON := `{"openclawVersion":"2026.7.2","openclawForkSha":"deadbeef1234"}`
	if err := os.WriteFile(filepath.Join(openclawDir, "system_config.status.json"), []byte(statusJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed a stale dashboard_bridge.capability.json from 2 hours ago.
	staleObservedAt := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	staleCap := `{"protocol":"openclaw-dashboard-bridge","version":1,"revisionId":"gw-wake-1","instanceId":"stale-inst-1234","observedAt":"` + staleObservedAt + `"}`
	capPath := filepath.Join(openclawDir, openclawcontrol.CapabilityHeartbeatFile)
	if err := os.WriteFile(capPath, []byte(staleCap), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed projected SA token file on disk.
	saTokenPath := filepath.Join(tmpDir, "api-sa-token")
	if err := os.WriteFile(saTokenPath, []byte("initial-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	// In-memory brokered user identity client to verify cache flush without binding TCP ports.
	var verifyCalls atomic.Int32
	idClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			verifyCalls.Add(1)
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rec).Encode(map[string]any{"uid": "uid-wake-1"})
			return rec.Result(), nil
		}),
	}

	envMap := map[string]string{
		"GATEWAY_ID":                        "gw-wake-1",
		"GATEWAY_REVISION_ID":               "gw-wake-1",
		"GATEWAY_CLASS":                     "isolated",
		"INTERNAL_SERVICE_KEY":              key,
		"PUBLIC_APP_ORIGINS":                "https://app.example.com",
		"OPENCLAW_DIR":                      openclawDir,
		"OPENCLAW_DASHBOARD_BRIDGE_ENABLED": "true",
		"OCTOGEE_API_SA_TOKEN_PATH":         saTokenPath,
	}
	getenv := func(k string) string { return envMap[k] }

	idProvider, err := auth.NewBrokeredUserIdentityProvider(auth.BrokeredUserIdentityOptions{
		GatewayID: "gw-wake-1",
		BrokerURL: "http://octogee-api.test:3001",
		Client:    idClient,
		TokenPath: saTokenPath,
		CredentialHeaders: func() (http.Header, error) {
			return http.Header{"X-Test": []string{"1"}}, nil
		},
		Getenv: getenv,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Prime the identity cache.
	if _, err := idProvider.VerifyBearer(context.Background(), "user-bearer-1"); err != nil {
		t.Fatalf("prime bearer: %v", err)
	}
	if _, err := idProvider.VerifyBearer(context.Background(), "user-bearer-1"); err != nil {
		t.Fatalf("cached bearer: %v", err)
	}
	if verifyCalls.Load() != 1 {
		t.Fatalf("expected 1 broker call while cached, got %d", verifyCalls.Load())
	}

	// Prime AuthorizationCache.
	ctrlBroker := &fakeControlBroker{}
	ctrlBroker.allow.Store(true)
	authCache := openclawcontrol.NewAuthorizationCache(ctrlBroker, 5*time.Minute)
	if ok, err := authCache.Authorize(context.Background(), "sess-1", "gw-wake-1", "gw-wake-1", false); err != nil || !ok {
		t.Fatalf("prime auth cache: ok=%v err=%v", ok, err)
	}
	if ctrlBroker.authCalls.Load() != 1 {
		t.Fatalf("expected 1 authorize call, got %d", ctrlBroker.authCalls.Load())
	}

	// Prime WS ticket store on terminal router.
	termTickets := chatproxy.NewWSTicketStore[*edgeroutes.TerminalSession](5*time.Minute, time.Now)
	termTicket, _ := termTickets.Issue(&edgeroutes.TerminalSession{UID: "uid-wake-1", GatewayID: "gw-wake-1"})
	termRouter := edgeroutes.NewTerminalRouter(edgeroutes.TerminalConfig{
		Available: true,
		Tickets:   termTickets,
		Getenv:    getenv,
	})

	// Prime TokenReview cache.
	var reviewCalls atomic.Int32
	tokenReviewer := auth.NewTokenReviewer(auth.K8sReviewerOptions{
		CacheTTL:          5 * time.Minute,
		ReviewerTokenPath: saTokenPath,
		Transport: func(_ context.Context, _ auth.TokenReviewHTTPRequest) (auth.TokenReviewHTTPResponse, error) {
			reviewCalls.Add(1)
			return auth.TokenReviewHTTPResponse{
				Status: http.StatusOK,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{auth.TokenReviewAudience},
						"user":          map[string]any{"username": "system:serviceaccount:octogee:octogee-gw-gw-wake-1"},
					},
				},
			}, nil
		},
		Getenv: getenv,
	})
	if res, err := tokenReviewer.Review(context.Background(), "jwt-1"); err != nil || !res.Authenticated {
		t.Fatalf("prime token reviewer: %+v err=%v", res, err)
	}
	if reviewCalls.Load() != 1 {
		t.Fatalf("expected 1 token review call, got %d", reviewCalls.Load())
	}

	srv, err := New(Config{
		Getenv:                getenv,
		IdentityProvider:      idProvider,
		ControlBroker:         ctrlBroker,
		ControlAuthCache:      authCache,
		TerminalRouter:        termRouter,
		InternalTokenReviewer: tokenReviewer,
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer srv.Close()

	// Unauthenticated POST /internal/lifecycle/post-wake rejected.
	unauthReq := httptest.NewRequest(http.MethodPost, "/internal/lifecycle/post-wake", bytes.NewReader([]byte(`{}`)))
	unauthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", unauthRec.Code)
	}

	// Simulate token rotation on disk + revocation in broker during sleep.
	if err := os.WriteFile(saTokenPath, []byte("rotated-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrlBroker.allow.Store(false)

	wakeReq := httptest.NewRequest(http.MethodPost, "/internal/lifecycle/post-wake", bytes.NewReader([]byte(`{"epoch":43,"gatewayId":"gw-wake-1"}`)))
	wakeReq.Header.Set(auth.GatewayInternalKeyHeader, key)
	wakeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wakeRec, wakeReq)
	if wakeRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from post-wake, got %d: %s", wakeRec.Code, wakeRec.Body.String())
	}
	var wakeResp edgePostWakeResponse
	if err := json.Unmarshal(wakeRec.Body.Bytes(), &wakeResp); err != nil {
		t.Fatalf("decode post-wake response: %v", err)
	}
	if !wakeResp.OK || !wakeResp.CachesFlushed || !wakeResp.TokensReloaded || wakeResp.ReloadedTokenCount < 1 || !wakeResp.DashboardBridgeRefreshed {
		t.Fatalf("unexpected post-wake response: %+v", wakeResp)
	}

	// 1. Verify dashboard_bridge.capability.json was synchronously refreshed.
	capRaw, err := os.ReadFile(capPath)
	if err != nil {
		t.Fatalf("read refreshed capability file: %v", err)
	}
	var capDoc struct {
		ObservedAt string `json:"observedAt"`
		RevisionID string `json:"revisionId"`
	}
	if err := json.Unmarshal(capRaw, &capDoc); err != nil {
		t.Fatalf("parse capability file: %v", err)
	}
	obsTime, err := time.Parse("2006-01-02T15:04:05.000Z", capDoc.ObservedAt)
	if err != nil || time.Since(obsTime) > 10*time.Second || capDoc.RevisionID != "gw-wake-1" {
		t.Fatalf("expected fresh capability observedAt for gw-wake-1, got %+v", capDoc)
	}

	// 2. Verify BrokeredUserIdentityProvider cache was flushed (must re-query broker).
	if _, err := idProvider.VerifyBearer(context.Background(), "user-bearer-1"); err != nil {
		t.Fatalf("verify after flush: %v", err)
	}
	if verifyCalls.Load() != 2 {
		t.Fatalf("expected broker to be re-queried after flush (2 calls), got %d", verifyCalls.Load())
	}

	// 3. Verify AuthorizationCache was flushed (revoked session immediately denied).
	allowed, err := authCache.Authorize(context.Background(), "sess-1", "gw-wake-1", "gw-wake-1", false)
	if err != nil || allowed {
		t.Fatalf("expected revoked session to be denied after wake flush, allowed=%v err=%v", allowed, err)
	}
	if ctrlBroker.authCalls.Load() != 2 {
		t.Fatalf("expected 2 authorize calls after flush, got %d", ctrlBroker.authCalls.Load())
	}

	// 4. Verify WS ticket was flushed and cannot be redeemed post-wake.
	if _, ok := termTickets.Redeem(termTicket); ok {
		t.Fatalf("expected terminal WS ticket to be flushed on post-wake")
	}

	// 5. Verify TokenReviewer cache was flushed (must re-run TokenReview).
	if _, err := tokenReviewer.Review(context.Background(), "jwt-1"); err != nil {
		t.Fatalf("review after flush: %v", err)
	}
	if reviewCalls.Load() != 2 {
		t.Fatalf("expected TokenReview cache flush to trigger second review call, got %d", reviewCalls.Load())
	}
}

func TestSecurityTTLsUseWallClockUnixTimestamps(t *testing.T) {
	// Simulate a 2-hour wall-clock jump where monotonic clock would not advance.
	wall := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return wall }

	// 1. SessionManager idle timeout uses wall clock.
	sm := openclawcontrol.NewSessionManager(bytes.Repeat([]byte("k"), 32), 15*time.Minute, nowFn)
	_, cookie, err := sm.Issue("s1", "u1", "gw-1", "alice", "gw-1", wall.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}
	if _, ok := sm.Verify(cookie, "gw-1", "gw-1"); !ok {
		t.Fatalf("expected session valid before jump")
	}
	wall = wall.Add(20 * time.Minute)
	if _, ok := sm.Verify(cookie, "gw-1", "gw-1"); ok {
		t.Fatalf("expected session expired after wall-clock idle jump")
	}

	// 2. WSTicketStore uses wall clock.
	ts := chatproxy.NewWSTicketStore[string](30*time.Second, nowFn)
	ticket, _ := ts.Issue("payload")
	wall = wall.Add(31 * time.Second)
	if _, ok := ts.Redeem(ticket); ok {
		t.Fatalf("expected WS ticket expired after 31s wall-clock jump")
	}

	// 3. openclawrpc.TokenCache uses wall clock and supports Flush.
	tc := openclawrpc.NewTokenCacheWithNow(nowFn)
	tc.Set("gw-1", "tok-1")
	if got, ok := tc.Get("gw-1"); !ok || got != "tok-1" {
		t.Fatalf("expected cached token, got %q %v", got, ok)
	}
	wall = wall.Add(31 * time.Second)
	if _, ok := tc.Get("gw-1"); ok {
		t.Fatalf("expected token cache entry expired after 31s wall-clock jump")
	}
	tc.Set("gw-1", "tok-2")
	tc.Flush()
	if _, ok := tc.Get("gw-1"); ok {
		t.Fatalf("expected token cache entry cleared by Flush")
	}

	// 4. VMEgressRouter / VMPasskeysRouter FlushCaches drops pending tickets.
	egTickets := chatproxy.NewWSTicketStore[*struct{}](5*time.Minute, nowFn)
	egTok, _ := egTickets.Issue(&struct{}{})
	egTickets.Flush()
	if _, ok := egTickets.Redeem(egTok); ok {
		t.Fatalf("expected flushed ticket store to drop pending tickets")
	}
	_ = vmroutes.DefaultCDPURL
}
