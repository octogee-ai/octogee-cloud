package chatproxy

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestPrefixAndTicketStore(t *testing.T) {
	if StripGatewayPrefix("/api/g/gw-walter/api/v4/users/me") != "/api/v4/users/me" {
		t.Fatalf("unexpected prefix strip")
	}
	if !OwnsHTTPPath("/healthz", "/healthz") || OwnsHTTPPath("/api/v4/users/me", "/api/v4/users/me") {
		t.Fatalf("unexpected HTTP path ownership")
	}
	now := time.Unix(1700000000, 0)
	store := NewWSTicketStore[string](30*time.Second, func() time.Time { return now })
	ticket, _ := store.Issue("sess-1")
	if _, ok := WSTicketFromPath("/ws/"+ticket, "/ws/"); !ok {
		t.Fatalf("expected valid UUID ticket")
	}
	got, ok := store.Redeem(ticket)
	if !ok || got != "sess-1" {
		t.Fatalf("expected ticket redemption")
	}
	if _, ok := store.Redeem(ticket); ok {
		t.Fatalf("expected single-use ticket")
	}
	ticket2, _ := store.Issue("sess-2")
	now = now.Add(31 * time.Second)
	if _, ok := store.Redeem(ticket2); ok {
		t.Fatalf("expected expired ticket rejected")
	}
}

func TestMMWSBridgePreAuthGateAndAckInjection(t *testing.T) {
	browserLn := ws.NewPipeListener()
	defer browserLn.Close()
	upLn := ws.NewPipeListener()
	defer upLn.Close()

	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			defer c.Close()
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteText(string(data))
			_ = c.WriteText(`{"event":"posted","data":{"post":"{\"id\":\"post1234567890123456789012\",\"user_id\":\"mm-u1\",\"channel_id\":\"ch123456789012345678901234\"}"}}`)
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw-1",
		MMInternalURL: "http://mm.internal",
		MMResolver: func(ctx context.Context, mmToken string) (string, error) {
			if mmToken == "mm-tok-1" {
				return "mm-u1", nil
			}
			return "", nil
		},
		OpenMMUpstream: func(ctx context.Context, url string) (*ws.Conn, error) {
			c, _, err := ws.Dial(ctx, url, ws.DialOptions{DialContext: upLn.DialContext})
			return c, err
		},
		Getenv: func(k string) string {
			if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
				return "https://app.example.com"
			}
			return ""
		},
	})

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !proxy.HandleWSUpgrade(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(browserLn) }()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"Origin": []string{"https://app.example.com"}}
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/v4/websocket", DialOpts(hdr, browserLn))
	if err != nil {
		t.Fatalf("dial mm proxy: %v", err)
	}
	defer client.Close()

	if err := client.WriteText(`{"seq":1,"action":"authentication_challenge","data":{"token":"mm-tok-1"}}`); err != nil {
		t.Fatal(err)
	}
	var messages []string
	for i := 0; i < 3; i++ {
		_, data, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read msg %d: %v", i, err)
		}
		messages = append(messages, string(data))
	}
	if !strings.Contains(messages[1], `"octogee_ack"`) || !strings.Contains(messages[2], `"posted"`) {
		t.Fatalf("expected ack followed by posted, got %v", messages)
	}
}

func TestOpenClawWSProxyFilterAndInboundGate(t *testing.T) {
	browserLn := ws.NewPipeListener()
	defer browserLn.Close()
	upLn := ws.NewPipeListener()
	defer upLn.Close()

	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-other-coach:main","runId":"r-other"}}`)
			_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-alice-coach:main","runId":"r-alice"}}`)
			_, data, err := c.ReadMessage()
			if err == nil {
				_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-alice-coach:main","echo":` + strconv.Quote(string(data)) + `}}`)
			}
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	store := rollroster.NewStore(rollroster.StoreOptions{
		Subscribe: func(onDocs func([]rollroster.RosterEntry), onError func(error)) func() {
			onDocs([]rollroster.RosterEntry{{UID: "u-alice", State: rollroster.StateServing, Epoch: 1}})
			return func() {}
		},
	})
	defer store.Stop()
	gate := rollroster.NewUpgradeGate(rollroster.GateOptions{
		Store:          store,
		GatewayID:      "gw-1",
		SelfRevisionID: "gw-1",
	})

	broker := &fakeBroker{
		redeemed: &RedeemedOpenClawWS{
			UID:             "u-alice",
			GatewayID:       "gw-1",
			GatewayURL:      "http://127.0.0.1:18789",
			ExpectedAgentID: "octogee-alice-coach",
		},
	}
	m := metrics.NewEdgeMetrics()
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw-1",
		MMInternalURL: "http://mm.internal",
		RuntimeBroker: broker,
		UpgradeGate:   gate,
		Metrics:       m,
		OpenOCUpstream: func(ctx context.Context, gatewayID string) (*ws.Conn, bool, error) {
			c, _, err := ws.Dial(ctx, "ws://127.0.0.1:18789/", ws.DialOptions{DialContext: upLn.DialContext})
			return c, false, err
		},
		Getenv: func(k string) string {
			if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
				return "https://app.example.com"
			}
			return ""
		},
	})

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !proxy.HandleWSUpgrade(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(browserLn) }()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"Origin": []string{"https://app.example.com"}}
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/openclaw/ws/11111111-1111-4111-8111-111111111111", DialOpts(hdr, browserLn))
	if err != nil {
		t.Fatalf("dial openclaw ws: %v", err)
	}
	defer client.Close()

	_, data, err := client.ReadMessage()
	if err != nil || !strings.Contains(string(data), "r-alice") || strings.Contains(string(data), "r-other") {
		t.Fatalf("expected only alice frame, got %q err=%v", data, err)
	}
	_ = client.WriteText(`{"type":"req","id":"1","method":"exec.eval","params":{}}`)
	_ = client.WriteText(`{"type":"req","id":"2","method":"chat.abort","params":{"runId":"r-alice"}}`)
	_, data, err = client.ReadMessage()
	if err != nil || !strings.Contains(string(data), "r-alice") {
		t.Fatalf("expected chat.abort forwarded after observing runId, got %q err=%v", data, err)
	}
}

func TestMattermostInteractionHandlerAndHTTPProxy(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write(b)
			return rec.Result(), nil
		}),
	}
	now := time.Unix(1700000000, 0)
	h, err := NewMattermostInteractionHandler(InteractionProxyConfig{
		GatewayID:       "gw-1",
		RouterPublicKey: pubPEM,
		TargetOrigin:    "http://127.0.0.1:18789",
		Now:             func() time.Time { return now },
		Client:          client,
	})
	if err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"trigger":"btn"}`)
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	sig, err := auth.SignAgentControlRouterRequest(body, "gw-1", ts, privPEM)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/internal/openclaw/mattermost/interactions/acc1", strings.NewReader(string(body)))
	req.Header.Set("x-octogee-agent-control-gateway", "gw-1")
	req.Header.Set("x-octogee-agent-control-timestamp", ts)
	req.Header.Set("x-octogee-agent-control-signature", sig)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != 200 || rec.Body.String() != string(body) {
		t.Fatalf("unexpected interaction proxy result: code=%d body=%s", rec.Code, rec.Body.String())
	}

	mmProxy, err := NewMattermostHTTPProxy("http://mm.internal", func(ctx context.Context, r *http.Request) (string, error) {
		return "swapped-mm-token", nil
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer swapped-mm-token" {
			t.Fatalf("expected swapped MM token, got %q", r.Header.Get("Authorization"))
		}
		res := httptest.NewRecorder()
		res.WriteHeader(http.StatusOK)
		_, _ = res.Write([]byte(`{"ok":true}`))
		return res.Result(), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	mmProxy.ServeHTTP(rec2, httptest.NewRequest("GET", "/api/v4/users/me", nil))
	if rec2.Code != 200 {
		t.Fatalf("expected 200 from MM proxy, got %d", rec2.Code)
	}
	_ = json.Valid
}

func TestMattermostInteractionHandlerRefusalsAndBounds(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	otherPubDER, _ := x509.MarshalPKIXPublicKey(otherPub)
	otherPubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: otherPubDER}))
	now := time.Unix(1_800_000_000, 0)
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	body := []byte(`{"action":"approve"}`)
	sig, err := auth.SignAgentControlRouterRequest(body, "walter", ts, privPEM)
	if err != nil {
		t.Fatal(err)
	}

	var upstreamHits int
	var forwardedSig string
	newHandler := func(key, gwID string, maxBytes int) http.HandlerFunc {
		h, err := NewMattermostInteractionHandler(InteractionProxyConfig{
			GatewayID:        gwID,
			RouterPublicKey:  key,
			TargetOrigin:     "http://127.0.0.1:18789",
			MaxResponseBytes: maxBytes,
			Now:              func() time.Time { return now },
			Client: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					upstreamHits++
					forwardedSig = r.Header.Get("x-octogee-agent-control-signature")
					rec := httptest.NewRecorder()
					rec.WriteHeader(http.StatusOK)
					if maxBytes == 16 {
						_, _ = rec.Write([]byte(strings.Repeat("x", 32)))
					} else {
						_, _ = rec.Write([]byte(`{"ok":true}`))
					}
					return rec.Result(), nil
				}),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	okReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw/mattermost/interactions/default", strings.NewReader(string(body)))
	okReq.Header.Set("x-octogee-agent-control-gateway", "walter")
	okReq.Header.Set("x-octogee-agent-control-timestamp", ts)
	okReq.Header.Set("x-octogee-agent-control-signature", sig)
	okRec := httptest.NewRecorder()
	newHandler(pubPEM, "walter", 64*1024)(okRec, okReq)
	if okRec.Code != http.StatusOK || upstreamHits != 1 || forwardedSig != "" {
		t.Fatalf("expected 200 without signature forwarding, got code=%d hits=%d sig=%q", okRec.Code, upstreamHits, forwardedSig)
	}

	upstreamHits = 0
	mac := hmac.New(sha256.New, []byte("legacy-secret"))
	sum := sha256.Sum256(body)
	_, _ = mac.Write([]byte("v1\nwalter\n" + ts + "\n" + hex.EncodeToString(sum[:])))
	hmacSig := hex.EncodeToString(mac.Sum(nil))
	for _, tc := range []struct {
		name     string
		key      string
		gw       string
		sendBody string
		sendSig  string
	}{
		{"wrong key", otherPubPEM, "walter", string(body), sig},
		{"wrong gateway", pubPEM, "other", string(body), sig},
		{"tampered body", pubPEM, "walter", `{"action":"deny"}`, sig},
		{"legacy hmac", pubPEM, "walter", string(body), hmacSig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/internal/openclaw/mattermost/interactions/default", strings.NewReader(tc.sendBody))
			req.Header.Set("x-octogee-agent-control-gateway", "walter")
			req.Header.Set("x-octogee-agent-control-timestamp", ts)
			req.Header.Set("x-octogee-agent-control-signature", tc.sendSig)
			rec := httptest.NewRecorder()
			newHandler(tc.key, tc.gw, 64*1024)(rec, req)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"unauthorized"`) || upstreamHits != 0 {
				t.Fatalf("got code=%d body=%s hits=%d", rec.Code, rec.Body.String(), upstreamHits)
			}
		})
	}

	oversizeReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw/mattermost/interactions/default", strings.NewReader(string(body)))
	oversizeReq.Header.Set("x-octogee-agent-control-gateway", "walter")
	oversizeReq.Header.Set("x-octogee-agent-control-timestamp", ts)
	oversizeReq.Header.Set("x-octogee-agent-control-signature", sig)
	oversizeRec := httptest.NewRecorder()
	newHandler(pubPEM, "walter", 16)(oversizeRec, oversizeReq)
	if oversizeRec.Code != http.StatusBadGateway {
		t.Fatalf("oversized upstream response: got %d, want 502", oversizeRec.Code)
	}

	proxy := NewChatProxy(ProxyConfig{GatewayID: "gw-1", MMInternalURL: "http://mm.internal"})
	uninitRec := httptest.NewRecorder()
	if !proxy.HandleHTTP(uninitRec, httptest.NewRequest(http.MethodPost, "/internal/openclaw/mattermost/interactions/default", strings.NewReader("{}"))) {
		t.Fatal("expected HandleHTTP to claim interaction path")
	}
	if uninitRec.Code != http.StatusServiceUnavailable || !strings.Contains(uninitRec.Body.String(), `"service_unavailable"`) {
		t.Fatalf("uninitialized interaction handler: got %d %s", uninitRec.Code, uninitRec.Body.String())
	}
	for _, retired := range []string{"/metrics", "/api/auth/mattermost", "/api/v4/users/me", "/internal/openclaw/agent-control/callback", "/api/openclaw/approval/callback"} {
		rec := httptest.NewRecorder()
		if proxy.HandleHTTP(rec, httptest.NewRequest(http.MethodPost, retired, nil)) {
			t.Fatalf("retired path %s claimed by HandleHTTP", retired)
		}
	}
}

func DialOpts(hdr http.Header, ln *ws.PipeListener) ws.DialOptions {
	return ws.DialOptions{Headers: hdr, DialContext: ln.DialContext}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type fakeBroker struct {
	redeemed *RedeemedOpenClawWS
}

func (f *fakeBroker) RedeemOpenClawWS(ctx context.Context, ticketID, purpose string) (RedeemOutcome, error) {
	return RedeemOutcome{Kind: "redeemed", Redeemed: f.redeemed}, nil
}

func (f *fakeBroker) GetUserGatewayID(ctx context.Context, uid string) (string, bool, error) {
	return f.redeemed.GatewayID, true, nil
}

func (f *fakeBroker) ResolveOctogeeUIDByMMUser(ctx context.Context, mmUserID string) (string, bool, error) {
	return "u-alice", true, nil
}

func (f *fakeBroker) GetActivityConversation(ctx context.Context, uid, channelID, threadRootPostID string) (*ActivityConversation, error) {
	return nil, nil
}
