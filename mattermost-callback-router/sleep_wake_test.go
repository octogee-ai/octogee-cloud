package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestSleepWakeSSEStateSyncReconnectAndTokenRotation(t *testing.T) {
	pn := newPipeNetwork()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("jwt-token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var authHeaders []string
	var lastEventIDs []string
	connCount := 0
	secondStreamDone := make(chan struct{})
	firstStreamRelease := make(chan struct{})
	secondStreamProceed := make(chan struct{})

	controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/sleep/events" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		connCount++
		attempt := connCount
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		lastEventIDs = append(lastEventIDs, r.Header.Get("Last-Event-ID"))
		mu.Unlock()

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		if attempt == 1 {
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "id: 100\nevent: snapshot\ndata: {\"cursor\":\"100\",\"gateways\":[{\"gatewayId\":\"gw-a\",\"sleepState\":\"sleeping\",\"sleepEpoch\":10,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000},{\"gatewayId\":\"gw-b\",\"sleepState\":\"awake\",\"sleepEpoch\":5,\"wakeMode\":\"snapshot\",\"origin\":\"http://127.0.0.1:19999\",\"lastStateChangeAt\":1000}]}\n\n")
			_, _ = io.WriteString(w, "id: 101\nevent: update\ndata: {\"gatewayId\":\"gw-a\",\"sleepState\":\"waking\",\"sleepEpoch\":11,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1001}\n\n")
			// Stale epoch update must not regress gw-a.
			_, _ = io.WriteString(w, "id: 102\nevent: update\ndata: {\"gatewayId\":\"gw-a\",\"sleepState\":\"sleeping\",\"sleepEpoch\":9,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":999}\n\n")
			_, _ = io.WriteString(w, "id: 103\nevent: remove\ndata: {\"gatewayId\":\"gw-b\"}\n\n")
			flusher.Flush()
			<-firstStreamRelease
			return
		}

		// Second connection tests resync clearing map followed by fresh snapshot.
		_, _ = io.WriteString(w, "event: resync\ndata: {\"reason\":\"cursor-expired\"}\n\n")
		flusher.Flush()
		<-secondStreamProceed
		_, _ = io.WriteString(w, "id: 200\nevent: snapshot\ndata: {\"cursor\":\"200\",\"gateways\":[{\"gatewayId\":\"gw-c\",\"sleepState\":\"sleeping_prep\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":2000}]}\n\n")
		flusher.Flush()
		select {
		case <-r.Context().Done():
		case <-secondStreamDone:
		}
	}))
	defer close(secondStreamDone)

	ctx, cancel := context.WithCancel(context.Background())
	client, err := newSleepWakeClient(ctx, sleepWakeConfig{
		controllerURL:      controller.URL,
		saTokenFile:        tokenFile,
		allowedOriginCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		transport:          pn.transport(),
	})
	if err != nil {
		t.Fatalf("newSleepWakeClient: %v", err)
	}
	defer func() {
		cancel()
		client.Close()
	}()

	waitUntil(t, 2*time.Second, "initial snapshot+update+remove applied", func() bool {
		a, okA := client.lookup("gw-a")
		_, okB := client.lookup("gw-b")
		return okA && a.SleepState == sleepStateWaking && a.SleepEpoch == 11 && !okB
	})

	// Rotate SA token on disk before dropping the first stream.
	if err := os.WriteFile(tokenFile, []byte("jwt-token-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	close(firstStreamRelease)

	// After reconnect, resync clears gw-a before the fresh snapshot arrives.
	waitUntil(t, 2*time.Second, "resync clears stale map", func() bool {
		_, okA := client.lookup("gw-a")
		mu.Lock()
		n := connCount
		mu.Unlock()
		return n >= 2 && !okA
	})

	close(secondStreamProceed)
	waitUntil(t, 2*time.Second, "post-resync snapshot applied", func() bool {
		c, okC := client.lookup("gw-c")
		return okC && c.SleepState == sleepStateSleepingPrep && c.SleepEpoch == 1
	})

	mu.Lock()
	defer mu.Unlock()
	if len(authHeaders) < 2 {
		t.Fatalf("expected at least 2 SSE connections, got %d", len(authHeaders))
	}
	if authHeaders[0] != "Bearer jwt-token-v1" {
		t.Fatalf("first SSE auth = %q, want Bearer jwt-token-v1", authHeaders[0])
	}
	if authHeaders[1] != "Bearer jwt-token-v2" {
		t.Fatalf("rotated SSE auth = %q, want Bearer jwt-token-v2", authHeaders[1])
	}
	if lastEventIDs[0] != "" {
		t.Fatalf("first Last-Event-ID = %q, want empty", lastEventIDs[0])
	}
	if lastEventIDs[1] != "103" {
		t.Fatalf("reconnect Last-Event-ID = %q, want 103", lastEventIDs[1])
	}
}

func TestWakeBeforeSigningProducesFreshTimestampAndUsesReturnedOrigin(t *testing.T) {
	pn := newPipeNetwork()
	httpClient := pn.client()
	signingKey, pub := generateTestKeyPair(t)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("sleep-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate clock starting at t=1000ms and jumping past the 30s Ed25519 proof window during Wake().
	var nowMs atomic.Int64
	nowMs.Store(1_000)

	var staleCalled atomic.Bool
	staleEdge := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		staleCalled.Store(true)
		http.Error(w, "stale pod", http.StatusBadGateway)
	}))

	var receivedTS string
	var receivedVerified bool
	var receivedBody string
	freshEdge := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receivedBody = string(body)
		receivedTS = r.Header.Get("x-octogee-agent-control-timestamp")
		receivedVerified = verifyAgentControlProof(
			body,
			r.Header.Get("x-octogee-agent-control-gateway"),
			receivedTS,
			r.Header.Get("x-octogee-agent-control-signature"),
			pub,
			nowMs.Load(),
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"update":{"message":"approved"}}`))
	}))

	var wakeCalls atomic.Int32
	var wakeReq wakeRequest
	var wakeAuth string
	sseDone := make(chan struct{})
	controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/sleep/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-sleep\",\"sleepState\":\"sleeping\",\"sleepEpoch\":42,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-sseDone:
			}
		case "/internal/sleep/gw-sleep/wake":
			wakeCalls.Add(1)
			wakeAuth = r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&wakeReq)
			// Advance clock by 45s (> 30s proof window) during wake to prove signing happens strictly AFTER wake.
			nowMs.Store(46_000)
			writeJSON(w, http.StatusOK, wakeResponse{
				GatewayID:     "gw-sleep",
				SleepState:    sleepStateAwake,
				SleepEpoch:    43,
				Origin:        freshEdge.URL,
				WakeMode:      "snapshot",
				CacheTier:     "warm",
				WakeLatencyMs: 2450,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer close(sseDone)

	ctx, cancel := context.WithCancel(context.Background())
	sleepClient, err := newSleepWakeClient(ctx, sleepWakeConfig{
		controllerURL:      controller.URL,
		saTokenFile:        tokenFile,
		wakeTimeout:        4 * time.Second,
		allowedOriginCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		transport:          pn.transport(),
	})
	if err != nil {
		t.Fatalf("newSleepWakeClient: %v", err)
	}
	defer func() {
		cancel()
		sleepClient.Close()
	}()

	waitUntil(t, 2*time.Second, "gw-sleep visible as sleeping", func() bool {
		s, ok := sleepClient.lookup("gw-sleep")
		return ok && s.SleepState == sleepStateSleeping
	})

	routerHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:       "octogee",
		signingKey:      signingKey,
		now:             func() time.Time { return time.UnixMilli(nowMs.Load()) },
		resolveVmOrigin: func(string) string { return staleEdge.URL },
		targetOrigin:    func(string) string { return staleEdge.URL },
		sleepWake:       sleepClient,
		transport:       pn.transport(),
	})
	if err != nil {
		t.Fatalf("newAgentControlCallbackRouter: %v", err)
	}
	routerSrv := pn.serve(t, routerHandler)

	resp, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/gw-sleep/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{"context":{"action":"approve"}}`),
	)
	if err != nil {
		t.Fatalf("POST interaction: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s, want 200", resp.StatusCode, string(b))
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != `{"update":{"message":"approved"}}` {
		t.Fatalf("response body = %q", string(body))
	}
	if staleCalled.Load() {
		t.Fatal("router dialed stale ConfigMap/EndpointSlice origin instead of Wake() origin")
	}
	if wakeAuth != "Bearer sleep-jwt" {
		t.Fatalf("wake auth = %q, want Bearer sleep-jwt", wakeAuth)
	}
	if wakeReq.Reason != "mattermost_callback" || wakeReq.Async || wakeReq.TimeoutMs <= 0 || wakeReq.TimeoutMs > 4000 {
		t.Fatalf("unexpected wake request: %+v", wakeReq)
	}
	if receivedTS != "46000" {
		t.Fatalf("signature timestamp = %q, want 46000 (computed after wake)", receivedTS)
	}
	if !receivedVerified {
		t.Fatal("downstream gateway failed Ed25519 proof verification against post-wake clock")
	}
	if receivedBody != `{"context":{"action":"approve"}}` {
		t.Fatalf("received body = %q", receivedBody)
	}

	// Second callback after wake uses cached awake state + returned origin with zero extra Wake() calls.
	nowMs.Store(47_000)
	resp2, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/gw-sleep/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{"context":{"action":"second"}}`),
	)
	if err != nil {
		t.Fatalf("second POST interaction: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", resp2.StatusCode)
	}
	if wakeCalls.Load() != 1 {
		t.Fatalf("wakeCalls = %d, want 1 (awake state cached after first wake)", wakeCalls.Load())
	}
	if staleCalled.Load() {
		t.Fatal("second callback dialed stale origin instead of awake origin")
	}
	if receivedTS != "47000" || !receivedVerified {
		t.Fatalf("second callback timestamp=%q verified=%v", receivedTS, receivedVerified)
	}
}

func TestWakeTimeoutAnd504ReturnEphemeralJSONAndTriggerAsyncWake(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sleepState   string
		controllerFn func(w http.ResponseWriter, r *http.Request, holdCh chan struct{})
	}{
		{
			name:       "client_deadline_exceeded",
			sleepState: sleepStateSleeping,
			controllerFn: func(w http.ResponseWriter, r *http.Request, holdCh chan struct{}) {
				select {
				case <-r.Context().Done():
				case <-holdCh:
				}
			},
		},
		{
			name:       "server_504_timeout",
			sleepState: sleepStateWaking,
			controllerFn: func(w http.ResponseWriter, _ *http.Request, _ chan struct{}) {
				writeJSON(w, http.StatusGatewayTimeout, map[string]string{
					"error": "wake timed out",
					"code":  "wake_timeout",
				})
			},
		},
		{
			name:       "sleeping_prep_504_timeout",
			sleepState: sleepStateSleepingPrep,
			controllerFn: func(w http.ResponseWriter, _ *http.Request, _ chan struct{}) {
				writeJSON(w, http.StatusGatewayTimeout, map[string]string{
					"error": "wake timed out",
					"code":  "wake_timeout",
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pn := newPipeNetwork()
			httpClient := pn.client()
			signingKey, _ := generateTestKeyPair(t)

			var syncCalls atomic.Int32
			var asyncCalls atomic.Int32
			asyncDone := make(chan wakeRequest, 1)
			holdCh := make(chan struct{})
			defer close(holdCh)

			sseDone := make(chan struct{})
			defer close(sseDone)

			controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/internal/sleep/events":
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-cold\",\"sleepState\":%q,\"sleepEpoch\":7,\"wakeMode\":\"cold_boot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n", tc.sleepState)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-sseDone:
					}
				case "/internal/sleep/gw-cold/wake":
					var req wakeRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					if req.Async {
						asyncCalls.Add(1)
						select {
						case asyncDone <- req:
						default:
						}
						writeJSON(w, http.StatusAccepted, map[string]any{
							"gatewayId":  "gw-cold",
							"sleepState": "waking",
							"sleepEpoch": 8,
						})
						return
					}
					syncCalls.Add(1)
					tc.controllerFn(w, r, holdCh)
				default:
					http.NotFound(w, r)
				}
			}))

			var gatewayDialed atomic.Bool
			ctx, cancel := context.WithCancel(context.Background())
			handler, err := newMattermostCallbackRouterHandler(serverOptions{
				ctx: ctx,
				env: map[string]string{
					"K8S_NAMESPACE":             "octogee",
					"AGENT_CONTROL_ROUTER_KEY":  signingKey,
					"SLEEP_WAKE_CONTROLLER_URL": controller.URL,
					"CALLBACK_WAKE_TIMEOUT_MS":  "80",
					"SLEEP_WAKE_ALLOWED_CIDRS":  "127.0.0.0/8",
				},
				targetOrigin: func(string) string {
					gatewayDialed.Store(true)
					return "http://127.0.0.1:1"
				},
				transport: pn.transport(),
			})
			if err != nil {
				t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
			}
			defer func() {
				cancel()
				handler.(*callbackRouter).Close()
			}()

			waitUntil(t, 2*time.Second, "gw-cold state synced", func() bool {
				s, ok := handler.(*callbackRouter).sleepWake.lookup("gw-cold")
				return ok && s.SleepState == tc.sleepState
			})

			routerSrv := pn.serve(t, handler)
			start := time.Now()
			resp, err := httpClient.Post(
				routerSrv.URL+"/internal/openclaw/mattermost/gw-cold/mattermost/interactions/default",
				"application/json",
				strings.NewReader(`{"context":{"action":"click"}}`),
			)
			if err != nil {
				t.Fatalf("POST interaction: %v", err)
			}
			defer resp.Body.Close()
			elapsed := time.Since(start)

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			var payload map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if payload["ephemeral_text"] != wakePendingEphemeralText {
				t.Fatalf("ephemeral_text = %q, want %q", payload["ephemeral_text"], wakePendingEphemeralText)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("expected bounded wake timeout, took %v", elapsed)
			}
			if gatewayDialed.Load() {
				t.Fatal("gateway should not be dialed when wake timed out")
			}
			if syncCalls.Load() != 1 {
				t.Fatalf("sync wake calls = %d, want 1", syncCalls.Load())
			}

			select {
			case asyncReq := <-asyncDone:
				if !asyncReq.Async || asyncReq.Reason != "mattermost_callback" {
					t.Fatalf("unexpected async wake payload: %+v", asyncReq)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("expected async wake request to fire after timeout")
			}
			if asyncCalls.Load() != 1 {
				t.Fatalf("async wake calls = %d, want 1", asyncCalls.Load())
			}
		})
	}
}

func TestCIDROriginValidationBlocksUntrustedOriginsAndAllowsValidCIDRs(t *testing.T) {
	defaultCIDRs, err := parseCIDRList("")
	if err != nil {
		t.Fatalf("parseCIDRList default: %v", err)
	}

	validCases := []string{
		"http://10.4.2.19:3001",
		"https://172.16.5.10:3001",
		"http://192.168.1.50:3001",
		"http://100.64.1.2:3001",
		"http://[fd00::42]:3001",
		"http://[::ffff:10.4.2.19]:3001",
	}
	for _, raw := range validCases {
		if _, err := validateOriginAgainstCIDRs(raw, defaultCIDRs); err != nil {
			t.Errorf("expected %q to be allowed by default CIDRs, got error: %v", raw, err)
		}
	}

	rejectedCases := []string{
		"",
		"http://169.254.169.254:80",
		"http://[::ffff:169.254.169.254]:80",
		"http://127.0.0.1:3001",
		"http://[::1]:3001",
		"http://198.51.100.10:3001",
		"http://gateway-edge-gw1.default.svc.cluster.local:3001",
		"http://10.4.2.19",
		"ftp://10.4.2.19:3001",
		"http://user:pass@10.4.2.19:3001",
		"http://10.4.2.19:3001/injected",
		"http://10.4.2.19:3001?a=1",
		"http://[fe80::1%25eth0]:3001",
	}
	for _, raw := range rejectedCases {
		if got, err := validateOriginAgainstCIDRs(raw, defaultCIDRs); err == nil {
			t.Errorf("expected %q to be rejected by default CIDRs, but got %q", raw, got)
		}
	}

	// End-to-end proof: Wake() returning a disallowed IP (127.0.0.1 when only 10.4.0.0/16 is allowed)
	// fails closed with 502 and NEVER dials the returned origin.
	pn := newPipeNetwork()
	httpClient := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	var evilDialed atomic.Bool
	evilTarget := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilDialed.Store(true)
		w.WriteHeader(http.StatusOK)
	}))

	sseDone := make(chan struct{})
	defer close(sseDone)
	controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/sleep/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-evil\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-sseDone:
			}
		case "/internal/sleep/gw-evil/wake":
			writeJSON(w, http.StatusOK, wakeResponse{
				GatewayID:  "gw-evil",
				SleepState: sleepStateAwake,
				SleepEpoch: 2,
				Origin:     evilTarget.URL, // 127.0.0.1:<port> — outside 10.4.0.0/16
				WakeMode:   "snapshot",
			})
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(context.Background())
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		ctx: ctx,
		env: map[string]string{
			"K8S_NAMESPACE":             "octogee",
			"AGENT_CONTROL_ROUTER_KEY":  signingKey,
			"SLEEP_WAKE_CONTROLLER_URL": controller.URL,
			"SLEEP_WAKE_ALLOWED_CIDRS":  "10.4.0.0/16",
		},
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	defer func() {
		cancel()
		handler.(*callbackRouter).Close()
	}()

	waitUntil(t, 2*time.Second, "gw-evil synced", func() bool {
		_, ok := handler.(*callbackRouter).sleepWake.lookup("gw-evil")
		return ok
	})

	routerSrv := pn.serve(t, handler)
	resp, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/gw-evil/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST gw-evil: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if evilDialed.Load() {
		t.Fatal("disallowed origin was dialed despite CIDR allowlist")
	}
}

func TestHoldQueueBoundsPerGatewayAndGlobal(t *testing.T) {
	pn := newPipeNetwork()
	httpClient := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	edge := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "delivered"})
	}))

	releaseWakes := make(chan struct{})
	inFlightSync := make(chan string, 10)
	asyncTriggered := make(chan string, 10)
	sseDone := make(chan struct{})
	defer close(sseDone)

	controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/sleep/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-1\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000},{\"gatewayId\":\"gw-2\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000},{\"gatewayId\":\"gw-3\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-sseDone:
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/internal/sleep/") && strings.HasSuffix(r.URL.Path, "/wake") {
			gwID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/sleep/"), "/wake")
			var req wakeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Async {
				asyncTriggered <- gwID
				writeJSON(w, http.StatusAccepted, map[string]any{"gatewayId": gwID, "sleepState": "waking", "sleepEpoch": 2})
				return
			}
			inFlightSync <- gwID
			select {
			case <-releaseWakes:
				writeJSON(w, http.StatusOK, wakeResponse{
					GatewayID:  gwID,
					SleepState: sleepStateAwake,
					SleepEpoch: 2,
					Origin:     edge.URL,
					WakeMode:   "snapshot",
				})
			case <-r.Context().Done():
			}
			return
		}
		http.NotFound(w, r)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	// Per-gateway limit = 1, global limit = 2.
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		ctx: ctx,
		env: map[string]string{
			"K8S_NAMESPACE":                            "octogee",
			"AGENT_CONTROL_ROUTER_KEY":                 signingKey,
			"SLEEP_WAKE_CONTROLLER_URL":                controller.URL,
			"SLEEP_WAKE_ALLOWED_CIDRS":                 "127.0.0.0/8",
			"CALLBACK_WAKE_TIMEOUT_MS":                 "3000",
			"CALLBACK_WAKE_MAX_CONCURRENT_PER_GATEWAY": "1",
			"CALLBACK_WAKE_MAX_CONCURRENT_GLOBAL":      "2",
		},
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	defer func() {
		cancel()
		handler.(*callbackRouter).Close()
	}()

	waitUntil(t, 2*time.Second, "gw-1, gw-2, gw-3 synced", func() bool {
		sw := handler.(*callbackRouter).sleepWake
		_, ok1 := sw.lookup("gw-1")
		_, ok2 := sw.lookup("gw-2")
		_, ok3 := sw.lookup("gw-3")
		return ok1 && ok2 && ok3
	})

	routerSrv := pn.serve(t, handler)
	sendPost := func(gwID string) (int, map[string]string) {
		resp, err := httpClient.Post(
			routerSrv.URL+"/internal/openclaw/mattermost/"+gwID+"/mattermost/interactions/default",
			"application/json",
			strings.NewReader(`{"action":"go"}`),
		)
		if err != nil {
			t.Fatalf("POST %s: %v", gwID, err)
		}
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// Start hold #1 on gw-1 (fills per-gateway limit for gw-1, global=1/2).
	var wg sync.WaitGroup
	var hold1Status int
	var hold1Body map[string]string
	wg.Add(1)
	go func() {
		defer wg.Done()
		hold1Status, hold1Body = sendPost("gw-1")
	}()
	if got := <-inFlightSync; got != "gw-1" {
		t.Fatalf("expected gw-1 in flight, got %q", got)
	}

	// Second concurrent request on gw-1 hits per-gateway cap (1) and immediately returns ephemeral JSON.
	statusPerGW, bodyPerGW := sendPost("gw-1")
	if statusPerGW != http.StatusOK || bodyPerGW["ephemeral_text"] != wakePendingEphemeralText {
		t.Fatalf("per-gateway overflow = (%d, %#v)", statusPerGW, bodyPerGW)
	}

	// Start hold #2 on gw-2 (fills global limit 2/2).
	var hold2Status int
	var hold2Body map[string]string
	wg.Add(1)
	go func() {
		defer wg.Done()
		hold2Status, hold2Body = sendPost("gw-2")
	}()
	if got := <-inFlightSync; got != "gw-2" {
		t.Fatalf("expected gw-2 in flight, got %q", got)
	}

	// Concurrent request on gw-3 hits global cap (2/2), returns ephemeral JSON immediately, and fires async wake for gw-3.
	statusGlobal, bodyGlobal := sendPost("gw-3")
	if statusGlobal != http.StatusOK || bodyGlobal["ephemeral_text"] != wakePendingEphemeralText {
		t.Fatalf("global overflow = (%d, %#v)", statusGlobal, bodyGlobal)
	}

	// Confirm gw-3 async wake fired even though global hold queue was full.
	foundGW3Async := false
	deadline := time.After(2 * time.Second)
	for !foundGW3Async {
		select {
		case gw := <-asyncTriggered:
			if gw == "gw-3" {
				foundGW3Async = true
			}
		case <-deadline:
			t.Fatal("expected async wake to fire for gw-3 when global hold queue was full")
		}
	}

	// Release held wakes and verify both held callbacks complete and deliver to edge.
	close(releaseWakes)
	wg.Wait()
	if hold1Status != http.StatusOK || hold1Body["status"] != "delivered" {
		t.Fatalf("hold1 = (%d, %#v)", hold1Status, hold1Body)
	}
	if hold2Status != http.StatusOK || hold2Body["status"] != "delivered" {
		t.Fatalf("hold2 = (%d, %#v)", hold2Status, hold2Body)
	}

	// Verify hold slots were released by completing a fresh wake on gw-3.
	statusAfter, bodyAfter := sendPost("gw-3")
	if statusAfter != http.StatusOK || bodyAfter["status"] != "delivered" {
		t.Fatalf("post-release gw-3 = (%d, %#v)", statusAfter, bodyAfter)
	}
}

func TestStandby503RetriesAndUISlashCommandBypassesSleepWake(t *testing.T) {
	pn := newPipeNetwork()
	httpClient := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	edge := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"ok": "edge"})
	}))
	api := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"response_type": "ephemeral", "text": "launch"})
	}))

	var wakeAttempts atomic.Int32
	sseDone := make(chan struct{})
	defer close(sseDone)

	controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/sleep/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-retry\",\"sleepState\":\"sleeping\",\"sleepEpoch\":3,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-sseDone:
			}
		case "/internal/sleep/gw-retry/wake":
			if wakeAttempts.Add(1) == 1 {
				w.Header().Set("X-Octogee-Leader-Required", "true")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, http.StatusOK, wakeResponse{
				GatewayID:  "gw-retry",
				SleepState: sleepStateAwake,
				SleepEpoch: 4,
				Origin:     edge.URL,
				WakeMode:   "snapshot",
			})
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(context.Background())
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		ctx: ctx,
		env: map[string]string{
			"K8S_NAMESPACE":             "octogee",
			"AGENT_CONTROL_ROUTER_KEY":  signingKey,
			"SLEEP_WAKE_CONTROLLER_URL": controller.URL,
			"SLEEP_WAKE_ALLOWED_CIDRS":  "127.0.0.0/8",
		},
		apiOrigin: api.URL,
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	defer func() {
		cancel()
		handler.(*callbackRouter).Close()
	}()

	waitUntil(t, 2*time.Second, "gw-retry synced", func() bool {
		_, ok := handler.(*callbackRouter).sleepWake.lookup("gw-retry")
		return ok
	})

	routerSrv := pn.serve(t, handler)

	// /ui slash command MUST route cleanly to octogee-api without invoking Wake().
	cmdResp, err := httpClient.Post(
		routerSrv.URL+"/internal/mattermost/commands/control-ui",
		"application/x-www-form-urlencoded",
		strings.NewReader("command=%2Fui"),
	)
	if err != nil {
		t.Fatalf("POST /ui: %v", err)
	}
	defer cmdResp.Body.Close()
	if cmdResp.StatusCode != http.StatusOK {
		t.Fatalf("/ui status = %d, want 200", cmdResp.StatusCode)
	}
	if wakeAttempts.Load() != 0 {
		t.Fatalf("/ui command must not invoke Wake(), got %d calls", wakeAttempts.Load())
	}

	// Sleeping interaction retries once past 503 standby and succeeds.
	intResp, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/gw-retry/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST interaction: %v", err)
	}
	defer intResp.Body.Close()
	if intResp.StatusCode != http.StatusOK {
		t.Fatalf("interaction status = %d, want 200", intResp.StatusCode)
	}
	if wakeAttempts.Load() != 2 {
		t.Fatalf("wakeAttempts = %d, want 2", wakeAttempts.Load())
	}
}

func TestWakeRateLimitedReturnsEphemeralAndNonWakeableReturns502(t *testing.T) {
	pn := newPipeNetwork()
	httpClient := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	var asyncCount atomic.Int32
	sseDone := make(chan struct{})
	defer close(sseDone)

	controller := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/sleep/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {\"cursor\":\"1\",\"gateways\":[{\"gatewayId\":\"gw-429\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000},{\"gatewayId\":\"gw-409\",\"sleepState\":\"sleeping\",\"sleepEpoch\":1,\"wakeMode\":\"snapshot\",\"origin\":\"\",\"lastStateChangeAt\":1000}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-sseDone:
			}
		case "/internal/sleep/gw-429/wake":
			var req wakeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Async {
				asyncCount.Add(1)
			}
			w.Header().Set("Retry-After", "2")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited", "code": "wake_rate_limited"})
		case "/internal/sleep/gw-409/wake":
			writeJSON(w, http.StatusConflict, map[string]string{"error": "draining", "code": "gateway_not_wakeable"})
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(context.Background())
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		ctx: ctx,
		env: map[string]string{
			"K8S_NAMESPACE":             "octogee",
			"AGENT_CONTROL_ROUTER_KEY":  signingKey,
			"SLEEP_WAKE_CONTROLLER_URL": controller.URL,
			"SLEEP_WAKE_ALLOWED_CIDRS":  "127.0.0.0/8",
		},
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	defer func() {
		cancel()
		handler.(*callbackRouter).Close()
	}()

	waitUntil(t, 2*time.Second, "gw-429 and gw-409 synced", func() bool {
		sw := handler.(*callbackRouter).sleepWake
		_, ok1 := sw.lookup("gw-429")
		_, ok2 := sw.lookup("gw-409")
		return ok1 && ok2
	})

	routerSrv := pn.serve(t, handler)

	resp429, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/gw-429/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST gw-429: %v", err)
	}
	defer resp429.Body.Close()
	var body429 map[string]string
	_ = json.NewDecoder(resp429.Body).Decode(&body429)
	if resp429.StatusCode != http.StatusOK || body429["ephemeral_text"] != wakePendingEphemeralText {
		t.Fatalf("429 response = (%d, %#v)", resp429.StatusCode, body429)
	}
	if asyncCount.Load() != 0 {
		t.Fatalf("429 should not trigger async wake retry, got %d", asyncCount.Load())
	}

	resp409, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/gw-409/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST gw-409: %v", err)
	}
	defer resp409.Body.Close()
	if resp409.StatusCode != http.StatusBadGateway {
		t.Fatalf("409 status = %d, want 502", resp409.StatusCode)
	}
}

func TestSleepWakeDisabledByDefaultAndEnvValidation(t *testing.T) {
	pn := newPipeNetwork()
	httpClient := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	edge := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("direct"))
	}))

	// Unset SLEEP_WAKE_CONTROLLER_URL leaves sleepWake nil (zero goroutines, identical behavior).
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "octogee",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
		},
		targetOrigin: func(string) string { return edge.URL },
		transport:    pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	if handler.(*callbackRouter).sleepWake != nil {
		t.Fatal("expected sleepWake to be nil when SLEEP_WAKE_CONTROLLER_URL is unset")
	}

	routerSrv := pn.serve(t, handler)
	resp, err := httpClient.Post(
		routerSrv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST walter: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(b) != "direct" {
		t.Fatalf("disabled-by-default response = (%d, %q)", resp.StatusCode, string(b))
	}

	// Config validation errors when SLEEP_WAKE_CONTROLLER_URL is set.
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{
			name: "invalid_controller_url",
			env: map[string]string{
				"AGENT_CONTROL_ROUTER_KEY":  signingKey,
				"SLEEP_WAKE_CONTROLLER_URL": "ftp://controller:8080",
			},
		},
		{
			name: "invalid_timeout_ms",
			env: map[string]string{
				"AGENT_CONTROL_ROUTER_KEY":  signingKey,
				"SLEEP_WAKE_CONTROLLER_URL": "http://127.0.0.1:8080",
				"CALLBACK_WAKE_TIMEOUT_MS":  "0",
			},
		},
		{
			name: "excessive_timeout_ms",
			env: map[string]string{
				"AGENT_CONTROL_ROUTER_KEY":  signingKey,
				"SLEEP_WAKE_CONTROLLER_URL": "http://127.0.0.1:8080",
				"CALLBACK_WAKE_TIMEOUT_MS":  "99999",
			},
		},
		{
			name: "invalid_cidr",
			env: map[string]string{
				"AGENT_CONTROL_ROUTER_KEY":  signingKey,
				"SLEEP_WAKE_CONTROLLER_URL": "http://127.0.0.1:8080",
				"SLEEP_WAKE_ALLOWED_CIDRS":  "not-a-cidr",
			},
		},
		{
			name: "invalid_max_global",
			env: map[string]string{
				"AGENT_CONTROL_ROUTER_KEY":            signingKey,
				"SLEEP_WAKE_CONTROLLER_URL":           "http://127.0.0.1:8080",
				"CALLBACK_WAKE_MAX_CONCURRENT_GLOBAL": "-1",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newMattermostCallbackRouterHandler(serverOptions{env: tc.env}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
