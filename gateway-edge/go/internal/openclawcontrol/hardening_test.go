package openclawcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type uidControlBroker struct {
	uid string
}

func (b *uidControlBroker) Redeem(ctx context.Context, ticket, sessionID, gatewayID, revisionID string) (*RedemptionResponse, error) {
	return &RedemptionResponse{
		UID:           b.uid,
		GatewayID:     gatewayID,
		WorkspaceSlug: "alice",
		RevisionID:    revisionID,
		ExpiresAt:     time.Now().Add(time.Hour).UnixMilli(),
	}, nil
}

func (b *uidControlBroker) Authorize(ctx context.Context, sessionID, gatewayID, revisionID string) (bool, error) {
	return true, nil
}

func TestAssetProxyFailsClosedOnInvalidProxyIdentityHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  string
	}{
		{name: "whitespace uid", uid: "   "},
		{name: "overlong uid", uid: strings.Repeat("u", 257)},
		{name: "header injection uid", uid: "u-1\r\nX-Injected: yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamHits atomic.Int32
			upLn := ws.NewPipeListener()
			defer upLn.Close()
			upSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}),
			}
			go func() { _ = upSrv.Serve(upLn) }()
			defer upSrv.Close()

			env := map[string]string{
				"OPENCLAW_CONTROL_IDENTITY": "per-user",
				"API_PUBLIC_URL":            "https://api.example.com",
			}
			surf, err := NewSurface(SurfaceOptions{
				GatewayID:    "gw-1",
				RevisionID:   "gw-1",
				GatewayClass: "isolated",
				AppOrigin:    "https://app.example.com",
				APIOrigin:    "https://api.example.com",
				UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Broker:       &uidControlBroker{uid: tc.uid},
				Client:       &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
				DialContext:  upLn.DialContext,
				Getenv:       func(k string) string { return env[k] },
			})
			if err != nil {
				t.Fatal(err)
			}

			h := surf.HTTPHandler(2)
			launchRec := httptest.NewRecorder()
			h.ServeHTTP(launchRec, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
			if launchRec.Code != http.StatusSeeOther {
				t.Fatalf("launch status = %d body=%s", launchRec.Code, launchRec.Body.String())
			}
			cookiePair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

			assetReq := httptest.NewRequest("GET", "/api/g/gw-1/openclaw/assets/app.js", nil)
			assetReq.Header.Set("Cookie", cookiePair)
			assetRec := httptest.NewRecorder()
			h.ServeHTTP(assetRec, assetReq)
			if assetRec.Code != http.StatusBadGateway {
				t.Fatalf("asset status = %d, want %d; body=%s", assetRec.Code, http.StatusBadGateway, assetRec.Body.String())
			}
			if upstreamHits.Load() != 0 {
				t.Fatalf("expected 0 upstream hits on invalid identity headers, got %d", upstreamHits.Load())
			}
		})
	}
}

func TestControlWSFailsClosedOnInvalidProxyIdentityHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  string
	}{
		{name: "whitespace uid", uid: "   "},
		{name: "overlong uid", uid: strings.Repeat("u", 257)},
		{name: "header injection uid", uid: "u-1\r\nX-Injected: yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamHits atomic.Int32
			upLn := ws.NewPipeListener()
			defer upLn.Close()
			upSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamHits.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
				}),
			}
			go func() { _ = upSrv.Serve(upLn) }()
			defer upSrv.Close()

			env := map[string]string{
				"OPENCLAW_CONTROL_IDENTITY": "per-user",
				"API_PUBLIC_URL":            "https://api.example.com",
			}
			surf, err := NewSurface(SurfaceOptions{
				GatewayID:    "gw-1",
				RevisionID:   "gw-1",
				GatewayClass: "isolated",
				AppOrigin:    "https://app.example.com",
				APIOrigin:    "https://api.example.com",
				UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Broker:       &uidControlBroker{uid: tc.uid},
				Client:       &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
				DialContext:  upLn.DialContext,
				Getenv:       func(k string) string { return env[k] },
			})
			if err != nil {
				t.Fatal(err)
			}

			launchRec := httptest.NewRecorder()
			surf.HTTPHandler(2).ServeHTTP(launchRec, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
			if launchRec.Code != http.StatusSeeOther {
				t.Fatalf("launch status = %d", launchRec.Code)
			}
			cookiePair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

			wsLn := ws.NewPipeListener()
			defer wsLn.Close()
			wsRouter := ws.NewUpgradeRouter()
			surf.AttachWSRoutes(wsRouter)
			wsSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !wsRouter.Dispatch(w, r) {
						http.NotFound(w, r)
					}
				}),
			}
			go func() { _ = wsSrv.Serve(wsLn) }()
			defer wsSrv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := ws.Dial(ctx, "ws://pipe.local/openclaw", ws.DialOptions{
				Headers: http.Header{
					"Origin": []string{"https://api.example.com"},
					"Cookie": []string{cookiePair},
				},
				DialContext: wsLn.DialContext,
			})
			if err != nil {
				t.Fatalf("dial dashboard ws: %v", err)
			}
			defer conn.Close()

			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, _, readErr := conn.ReadMessage()
			var ce *ws.CloseError
			if !errors.As(readErr, &ce) || ce.Code != ws.CloseInternalServerErr || ce.Reason != "proxy-identity-unavailable" {
				t.Fatalf("ws close = %v, want CloseError(1011, proxy-identity-unavailable)", readErr)
			}
			if upstreamHits.Load() != 0 {
				t.Fatalf("expected 0 upstream dials on invalid identity headers, got %d", upstreamHits.Load())
			}
		})
	}
}

func TestAssetProxyAndControlWSRespectConfiguredTrustHops(t *testing.T) {
	const xff = "198.51.100.1, 198.51.100.2, 198.51.100.3"
	for _, tc := range []struct {
		name        string
		optHops     int
		handlerHops int
		envHops     string
		wantXFF     string
	}{
		{name: "trust 1 hop", optHops: 1, handlerHops: 1, wantXFF: "198.51.100.3"},
		{name: "trust 3 hops", optHops: 3, handlerHops: 3, wantXFF: "198.51.100.1"},
		{name: "default 2 hops when omitted", optHops: 0, handlerHops: -1, wantXFF: "198.51.100.2"},
		{name: "trust 0 hops from env", optHops: 0, handlerHops: 0, envHops: "0", wantXFF: "10.0.0.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upLn := ws.NewPipeListener()
			defer upLn.Close()
			gotHTTPXFF := make(chan string, 1)
			gotWSXFF := make(chan string, 1)
			upSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/g/gw-1/openclaw/assets/") {
						gotHTTPXFF <- r.Header.Get("X-Forwarded-For")
						w.Header().Set("Content-Type", "application/javascript")
						_, _ = w.Write([]byte("ok"))
						return
					}
					gotWSXFF <- r.Header.Get("X-Forwarded-For")
					c, err := ws.Accept(w, r, ws.AcceptOptions{})
					if err != nil {
						return
					}
					defer c.Close()
					_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
					_, data, err := c.ReadMessage()
					if err != nil {
						return
					}
					var req struct{ ID string }
					_ = json.Unmarshal(data, &req)
					_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.read"]}}}`)
				}),
			}
			go func() { _ = upSrv.Serve(upLn) }()
			defer upSrv.Close()

			env := map[string]string{
				"OPENCLAW_CONTROL_IDENTITY": "per-user",
				"API_PUBLIC_URL":            "https://api.example.com",
				"OCTOGEE_TRUST_PROXY_HOPS":  tc.envHops,
			}
			surf, err := NewSurface(SurfaceOptions{
				GatewayID:    "gw-1",
				RevisionID:   "gw-1",
				GatewayClass: "isolated",
				AppOrigin:    "https://app.example.com",
				APIOrigin:    "https://api.example.com",
				UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Broker:       &fakeControlBroker{},
				Client:       &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
				DialContext:  upLn.DialContext,
				Getenv:       func(k string) string { return env[k] },
				TrustHops:    tc.optHops,
			})
			if err != nil {
				t.Fatal(err)
			}

			h := surf.HTTPHandler(tc.handlerHops)
			launchRec := httptest.NewRecorder()
			h.ServeHTTP(launchRec, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
			if launchRec.Code != http.StatusSeeOther {
				t.Fatalf("launch status = %d", launchRec.Code)
			}
			cookiePair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

			assetReq := httptest.NewRequest("GET", "/api/g/gw-1/openclaw/assets/app.js", nil)
			assetReq.RemoteAddr = "10.0.0.9:54321"
			assetReq.Header.Set("Cookie", cookiePair)
			assetReq.Header.Set("X-Forwarded-For", xff)
			assetRec := httptest.NewRecorder()
			h.ServeHTTP(assetRec, assetReq)
			if assetRec.Code != http.StatusOK {
				t.Fatalf("asset status = %d body=%s", assetRec.Code, assetRec.Body.String())
			}
			if got := <-gotHTTPXFF; got != tc.wantXFF {
				t.Fatalf("asset upstream X-Forwarded-For = %q, want %q", got, tc.wantXFF)
			}

			wsLn := ws.NewPipeListener()
			defer wsLn.Close()
			wsRouter := ws.NewUpgradeRouter()
			surf.AttachWSRoutes(wsRouter)
			wsSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					r.RemoteAddr = "10.0.0.9:54321"
					if !wsRouter.Dispatch(w, r) {
						http.NotFound(w, r)
					}
				}),
			}
			go func() { _ = wsSrv.Serve(wsLn) }()
			defer wsSrv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := ws.Dial(ctx, "ws://pipe.local/openclaw", ws.DialOptions{
				Headers: http.Header{
					"Origin":          []string{"https://api.example.com"},
					"Cookie":          []string{cookiePair},
					"X-Forwarded-For": []string{xff},
				},
				DialContext: wsLn.DialContext,
			})
			if err != nil {
				t.Fatalf("dial control ws: %v", err)
			}
			defer conn.Close()

			select {
			case got := <-gotWSXFF:
				if got != tc.wantXFF {
					t.Fatalf("ws upstream X-Forwarded-For = %q, want %q", got, tc.wantXFF)
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for upstream ws dial")
			}
		})
	}
}

func TestAssetProxyAndControlWSOriginFallbackSymmetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		identity     string
		apiOrigin    string
		apiPublicURL string
		wantOrigin   string
	}{
		{
			name:         "per-user falls back to API_PUBLIC_URL when APIOrigin is empty",
			identity:     "per-user",
			apiOrigin:    "",
			apiPublicURL: "https://fallback-api.example.com/",
			wantOrigin:   "https://fallback-api.example.com",
		},
		{
			name:         "shared-operator sets APIOrigin consistently on HTTP and WS",
			identity:     "",
			apiOrigin:    "https://api.example.com",
			apiPublicURL: "",
			wantOrigin:   "https://api.example.com",
		},
		{
			name:         "shared-operator falls back to API_PUBLIC_URL when APIOrigin is empty",
			identity:     "",
			apiOrigin:    "",
			apiPublicURL: "https://fallback-api.example.com/",
			wantOrigin:   "https://fallback-api.example.com",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upLn := ws.NewPipeListener()
			defer upLn.Close()
			gotHTTPOrigin := make(chan string, 1)
			gotWSOrigin := make(chan string, 1)
			gotWSUser := make(chan string, 1)
			upSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/g/gw-1/openclaw/assets/") {
						gotHTTPOrigin <- r.Header.Get("Origin")
						w.Header().Set("Content-Type", "application/javascript")
						_, _ = w.Write([]byte("ok"))
						return
					}
					gotWSOrigin <- r.Header.Get("Origin")
					gotWSUser <- r.Header.Get("X-Octogee-User")
					c, err := ws.Accept(w, r, ws.AcceptOptions{})
					if err != nil {
						return
					}
					defer c.Close()
					_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
					_, data, err := c.ReadMessage()
					if err != nil {
						return
					}
					var req struct{ ID string }
					_ = json.Unmarshal(data, &req)
					_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.read"]}}}`)
				}),
			}
			go func() { _ = upSrv.Serve(upLn) }()
			defer upSrv.Close()

			env := map[string]string{
				"OPENCLAW_CONTROL_IDENTITY": tc.identity,
				"OPENCLAW_GATEWAY_TOKEN":    "gw-secret-tok",
				"API_PUBLIC_URL":            tc.apiPublicURL,
			}
			surf, err := NewSurface(SurfaceOptions{
				GatewayID:        "gw-1",
				RevisionID:       "gw-1",
				GatewayClass:     "isolated",
				AppOrigin:        "https://app.example.com",
				APIOrigin:        tc.apiOrigin,
				UpstreamBase:     &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Broker:           &fakeControlBroker{},
				Client:           &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
				DialContext:      upLn.DialContext,
				Getenv:           func(k string) string { return env[k] },
				LoadGatewayToken: func(context.Context, string) (string, error) { return "gw-secret-tok", nil },
			})
			if err != nil {
				t.Fatal(err)
			}

			h := surf.HTTPHandler(2)
			launchRec := httptest.NewRecorder()
			h.ServeHTTP(launchRec, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
			if launchRec.Code != http.StatusSeeOther {
				t.Fatalf("launch status = %d", launchRec.Code)
			}
			cookiePair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

			assetReq := httptest.NewRequest("GET", "/api/g/gw-1/openclaw/assets/app.js", nil)
			assetReq.Header.Set("Cookie", cookiePair)
			assetRec := httptest.NewRecorder()
			h.ServeHTTP(assetRec, assetReq)
			if assetRec.Code != http.StatusOK {
				t.Fatalf("asset status = %d body=%s", assetRec.Code, assetRec.Body.String())
			}
			if got := <-gotHTTPOrigin; got != tc.wantOrigin {
				t.Fatalf("asset upstream Origin = %q, want %q", got, tc.wantOrigin)
			}

			wsLn := ws.NewPipeListener()
			defer wsLn.Close()
			wsRouter := ws.NewUpgradeRouter()
			surf.AttachWSRoutes(wsRouter)
			wsSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !wsRouter.Dispatch(w, r) {
						http.NotFound(w, r)
					}
				}),
			}
			go func() { _ = wsSrv.Serve(wsLn) }()
			defer wsSrv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := ws.Dial(ctx, "ws://pipe.local/openclaw", ws.DialOptions{
				Headers: http.Header{
					"Origin": []string{tc.wantOrigin},
					"Cookie": []string{cookiePair},
				},
				DialContext: wsLn.DialContext,
			})
			if err != nil {
				t.Fatalf("dial control ws: %v", err)
			}
			defer conn.Close()

			select {
			case got := <-gotWSOrigin:
				if got != tc.wantOrigin {
					t.Fatalf("ws upstream Origin = %q, want %q", got, tc.wantOrigin)
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for upstream ws dial")
			}
			wantUser := ""
			if tc.identity == "per-user" {
				wantUser = "u-1"
			}
			if gotUser := <-gotWSUser; gotUser != wantUser {
				t.Fatalf("ws upstream X-Octogee-User = %q, want %q", gotUser, wantUser)
			}
		})
	}
}
