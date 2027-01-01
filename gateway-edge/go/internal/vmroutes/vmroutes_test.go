package vmroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/egress"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/webauthn"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type memEgressStore struct {
	mu    sync.Mutex
	state *egress.VmEgressState
}

func (m *memEgressStore) Read(context.Context) (*egress.VmEgressState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == nil {
		return nil, nil
	}
	cp := *m.state
	return &cp, nil
}

func (m *memEgressStore) Write(_ context.Context, mode egress.Mode) (egress.VmEgressState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := egress.VmEgressState{Mode: mode, UpdatedAt: time.Now().UnixMilli()}
	m.state = &st
	return st, nil
}

func bootEgressFixture(t *testing.T) *egress.VmEgressService {
	t.Helper()
	sockLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = sockLn.Close() })
	svc := egress.NewVmEgressService(egress.ServiceOptions{
		Store:    &memEgressStore{state: &egress.VmEgressState{Mode: egress.ModeDesktop, UpdatedAt: 100}},
		ListenFn: func(string, string) (net.Listener, error) { return sockLn, nil },
	})
	if _, err := svc.Boot(context.Background(), egress.BootOptions{BaseDelay: 5 * time.Millisecond}); err != nil {
		t.Fatalf("boot egress: %v", err)
	}
	t.Cleanup(func() { svc.Stop() })
	return svc
}

func TestVMUserIdentityBeforeNativeAdminDenial(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"GATEWAY_ID": "gw-vm-1", "GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm"}
	for key, fixture := range map[string]string{"OCTOGEE_API_SA_TOKEN_PATH": "tenant", "OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH": "verify-user", "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": "pod-only"} {
		env[key] = filepath.Join(dir, key)
		if err := os.WriteFile(env[key], []byte(fixture), 0600); err != nil {
			t.Fatal(err)
		}
	}
	getenv := func(k string) string { return env[k] }
	var verified, attempts atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		var body struct {
			GatewayID string `json:"gatewayId"`
		}
		if r.Method != "POST" || r.URL.Path != "/internal/user-identity/verify" || r.Header.Get("x-k8s-sa-token") != "tenant" || r.Header.Get("x-octogee-vm-user-identity-token") != "verify-user" || r.Header.Get(auth.SidecarBrokerTokenHeader) != "" || json.NewDecoder(r.Body).Decode(&body) != nil || body.GatewayID != env["GATEWAY_ID"] {
			w.WriteHeader(403)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(401)
			return
		}
		verified.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"uid": "owner"})
	}))
	defer broker.Close()
	provider, err := auth.NewBrokeredUserIdentityProvider(auth.BrokeredUserIdentityOptions{GatewayID: env["GATEWAY_ID"], BrokerURL: broker.URL, Getenv: getenv})
	if err != nil {
		t.Fatal(err)
	}
	nativeChecks := 0
	router := NewVMEgressRouter(EgressRouterOptions{
		Service: bootEgressFixture(t), Getenv: getenv,
		AuthMW: func(next http.Handler) http.Handler { return auth.RequireAuthenticatedUID(provider, next) },
		ResolveAccess: func(ctx context.Context, id, hdr string) (NativeAdminAccessOutcome, error) {
			nativeChecks++
			if uid, ok := auth.UIDFromContext(ctx); !ok || uid != "owner" || verified.Load() != 1 || id != env["GATEWAY_ID"] || hdr != "Bearer fixture" {
				t.Fatal("native access checked before user verification")
			}
			return NativeAdminAccessOutcome{Kind: "forbidden"}, nil
		},
	})
	handler := router.Handler(func(*http.Request) string { return env["GATEWAY_ID"] })
	check := func(token string, status int, denial string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/egress", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status || strings.TrimSpace(rec.Body.String()) != denial {
			t.Fatalf("got %d %s", rec.Code, rec.Body.String())
		}
	}
	check("rejected", 401, `{"error":"Invalid token"}`)
	if nativeChecks != 0 || attempts.Load() != 1 || verified.Load() != 0 {
		t.Fatal("rejected user reached native authorization")
	}
	check("fixture", 403, `{"error":"forbidden"}`)
	if nativeChecks != 1 || attempts.Load() != 2 || verified.Load() != 1 {
		t.Fatal("expected exactly one verified user and native check")
	}
}

func TestVMEgressAndPasskeysHTTPRoutesAndWS(t *testing.T) {
	envMap := map[string]string{
		"GATEWAY_ID":           "gw-vm-1",
		"GATEWAY_CLASS":        "isolated",
		"GATEWAY_RUNTIME_KIND": "gce-vm",
	}
	getenv := func(k string) string { return envMap[k] }
	if !IsGatewayVM(getenv) {
		t.Fatalf("expected IsGatewayVM true")
	}

	svc := bootEgressFixture(t)

	passHost := webauthn.NewPasskeyLinkHost(webauthn.PasskeyLinkHostOptions{Timeout: time.Second})
	adminOK := func(_ context.Context, gwID, authHdr string) (NativeAdminAccessOutcome, error) {
		if gwID != "gw-vm-1" || !strings.HasPrefix(authHdr, "Bearer ") {
			return NativeAdminAccessOutcome{Kind: "unauthenticated"}, nil
		}
		return NativeAdminAccessOutcome{Kind: "allowed", GatewayID: gwID, WorkspaceSlug: "ws-1", CanControl: true}, nil
	}
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedUser(r.Context(), "uid-1", nil)))
		})
	}
	gwFn := func(r *http.Request) string { return r.Header.Get("X-Test-GW") }

	egRouter := NewVMEgressRouter(EgressRouterOptions{
		Service:       svc,
		Getenv:        getenv,
		ResolveAccess: adminOK,
		AuthMW:        authMW,
	})
	pkRouter := NewVMPasskeysRouter(PasskeysRouterOptions{
		Host:          passHost,
		Available:     func() bool { return IsGatewayVM(getenv) },
		Getenv:        getenv,
		ResolveAccess: adminOK,
		AuthMW:        authMW,
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/egress", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-Test-GW", "gw-vm-1")
	egRouter.Handler(gwFn).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"desktop"`) {
		t.Fatalf("GET /egress failed: %d %s", rec.Code, rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/egress/ticket", nil)
	req2.Header.Set("Authorization", "Bearer tok")
	req2.Header.Set("X-Test-GW", "gw-vm-1")
	egRouter.Handler(gwFn).ServeHTTP(rec2, req2)
	var egTicket struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &egTicket); err != nil || egTicket.Ticket == "" {
		t.Fatalf("POST /egress/ticket failed: %d %s", rec2.Code, rec2.Body.String())
	}

	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/passkeys/ticket", nil)
	req3.Header.Set("Authorization", "Bearer tok")
	req3.Header.Set("X-Test-GW", "gw-vm-1")
	pkRouter.Handler(gwFn).ServeHTTP(rec3, req3)
	var pkTicket struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &pkTicket); err != nil || pkTicket.Ticket == "" {
		t.Fatalf("POST /passkeys/ticket failed: %d %s", rec3.Code, rec3.Body.String())
	}

	upRouter := ws.NewUpgradeRouter()
	egRouter.RegisterWS(upRouter, func(string, bool) bool { return true })
	pkRouter.RegisterWS(upRouter, func(string, bool) bool { return true })

	wsLn := ws.NewPipeListener()
	defer wsLn.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upRouter.Dispatch(w, r)
	})}
	go srv.Serve(wsLn)
	defer srv.Close()

	egConn, _, err := ws.Dial(context.Background(), "ws://pipe.local"+EgressWSPrefix+egTicket.Ticket, ws.DialOptions{DialContext: wsLn.DialContext})
	if err != nil {
		t.Fatalf("dial egress ws: %v", err)
	}
	defer egConn.Close()
	for i := 0; i < 40 && svc.Status().Shell != egress.ShellConnected; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if svc.Status().Shell != egress.ShellConnected {
		t.Fatalf("expected egress shell connected")
	}

	pkConn, _, err := ws.Dial(context.Background(), "ws://pipe.local"+PasskeyWSPrefix+pkTicket.Ticket, ws.DialOptions{DialContext: wsLn.DialContext})
	if err != nil {
		t.Fatalf("dial passkeys ws: %v", err)
	}
	defer pkConn.Close()
	for i := 0; i < 40 && !passHost.Connected(); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if !passHost.Connected() {
		t.Fatalf("expected passkey host connected")
	}
}

func TestVMSessionsImportAndCDPCookies(t *testing.T) {
	if !IsForbiddenImportHost("app.octogee.com") || IsForbiddenImportHost("example.com") {
		t.Fatalf("forbidden import host mismatch")
	}

	cdpLn := ws.NewPipeListener()
	defer cdpLn.Close()
	var savedCookies []CdpCookie
	cdpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"type":"page","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/page/1"}]`))
		case "/devtools/page/1":
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					_, raw, err := c.ReadMessage()
					if err != nil {
						return
					}
					var msg struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if json.Unmarshal(raw, &msg) != nil {
						continue
					}
					switch msg.Method {
					case "Network.setCookies":
						b, _ := json.Marshal(msg.Params["cookies"])
						_ = json.Unmarshal(b, &savedCookies)
						res, _ := json.Marshal(map[string]any{"id": msg.ID, "result": map[string]any{}})
						_ = c.WriteText(string(res))
					case "Network.getAllCookies":
						res, _ := json.Marshal(map[string]any{"id": msg.ID, "result": map[string]any{"cookies": savedCookies}})
						_ = c.WriteText(string(res))
					}
				}
			}()
		}
	})}
	go cdpSrv.Serve(cdpLn)
	defer cdpSrv.Close()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: cdpLn.DialContext}}
	h := NewVMSessionsHandler(VMSessionsDeps{
		LocalGatewayID: func() string { return "gw-vm-1" },
		Available:      true,
		ResolveAccess: func(context.Context, string, string) (NativeAdminAccessOutcome, error) {
			return NativeAdminAccessOutcome{Kind: "allowed", GatewayID: "gw-vm-1", WorkspaceSlug: "ws-1", CanControl: true}, nil
		},
		ApplyCookies: func(ctx context.Context, cookies []CdpCookie) (CdpCookieOutcome, error) {
			return ApplyCookiesOverCdp(ctx, cookies, ApplyCookiesDeps{
				CdpURL:     "http://127.0.0.1:9222",
				HTTPClient: httpClient,
				Connect: func(cctx context.Context, wsURL string) (CdpCookieTransport, error) {
					c, _, err := ws.Dial(cctx, wsURL, ws.DialOptions{DialContext: cdpLn.DialContext})
					if err != nil {
						return nil, err
					}
					return &wsCookieTransport{conn: c}, nil
				},
			})
		},
		AuthMW: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedUser(r.Context(), "uid-1", nil)))
			})
		},
	}, func(r *http.Request) string { return r.Header.Get("X-Test-GW") })

	body := map[string]any{
		"domains": []string{"example.com"},
		"cookies": []map[string]any{
			{"name": "sid", "value": "val1", "domain": ".example.com", "path": "/", "secure": true, "httpOnly": true},
			{"name": "bad", "value": "val2", "domain": ".app.octogee.com", "path": "/", "secure": true, "httpOnly": true},
		},
	}
	rawBody, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sessions/import", bytes.NewReader(rawBody))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-Test-GW", "gw-vm-1")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("sessions import status %d: %s", rec.Code, rec.Body.String())
	}
	var result struct {
		Applied  int              `json:"applied"`
		Rejected []RejectedCookie `json:"rejected"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result.Applied != 1 || len(result.Rejected) != 1 || result.Rejected[0].Reason != "forbidden_origin" {
		t.Fatalf("unexpected import result: %+v", result)
	}
}

func TestInternalVMRouter(t *testing.T) {
	if _, err := ResolveVMControlURL(func(string) string { return "http://evil.example.com:8080" }); err == nil {
		t.Fatalf("expected non-loopback control url rejected")
	}
	u, err := ResolveVMControlURL(func(string) string { return "http://127.0.0.1:9999/" })
	if err != nil || u != "http://127.0.0.1:9999" {
		t.Fatalf("unexpected resolved control url: %q err=%v", u, err)
	}

	ctlLn := ws.NewPipeListener()
	defer ctlLn.Close()
	ctlSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(egress.ControlSecretHeader) != "desktop-secret-123456" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"path":"` + r.URL.Path + `"}`))
	})}
	go ctlSrv.Serve(ctlLn)
	defer ctlSrv.Close()

	h := NewInternalVMHandler(InternalVMRouterDeps{
		ControlURL:    "http://127.0.0.1:9999",
		Client:        &http.Client{Transport: &http.Transport{DialContext: ctlLn.DialContext}},
		ControlSecret: func() string { return "desktop-secret-123456" },
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/style", strings.NewReader(`{"style":"familiar","accent":"#112233"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"/style"`) {
		t.Fatalf("POST /style failed: %d %s", rec.Code, rec.Body.String())
	}

	recBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/desk/note", strings.NewReader(`{"note":"   "}`))
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != 400 {
		t.Fatalf("expected 400 invalid_note, got %d", recBad.Code)
	}
}

func TestNativeWorkspaceScopeProbe(t *testing.T) {
	ln := ws.NewPipeListener()
	defer ln.Close()
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "https://app.example.test" || r.Header.Get("X-Octogee-User") != "fixture-user" || r.Header.Get("X-Octogee-Proxy") != "1" || r.Header.Get("X-Forwarded-For") == "" || r.Header.Get("X-Forwarded-Proto") != "https" {
			http.Error(w, "missing native user context", http.StatusForbidden)
			return
		}
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"fixture"}}`); err != nil {
			return
		}
		_, msg, err := conn.ReadMessage()
		var request struct{ ID, Method string }
		if err != nil || json.Unmarshal(msg, &request) != nil || request.Method != "connect" {
			return
		}
		_ = conn.WriteText(`{"type":"res","id":"` + request.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"scopes":["operator.read"]}}}`)
		_, _, _ = conn.ReadMessage()
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	stateDir := t.TempDir()
	for _, marker := range []string{"workspace-identity-boot", "workspace-identity-ready"} {
		if err := os.WriteFile(filepath.Join(stateDir, marker), []byte("fixture-boot"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_ID": "fixture", "OPENCLAW_CONTROL_IDENTITY": "per-user", "OPENCLAW_GATEWAY_TOKEN": "fixture", "API_PUBLIC_URL": "https://app.example.test/", "OPENCLAW_DIR": stateDir}
	getenv := func(k string) string { return env[k] }
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	scopes, err := probeOpenClawUserScopes(ctx, "fixture-user", "fixture", getenv, ln.DialContext)
	if err != nil || !slices.Equal(scopes, []string{"operator.read"}) {
		t.Fatal("expected the user's exact scopes from the native socket", err)
	}
	for _, tc := range []struct{ k, v string }{
		{"GATEWAY_ID", "another"},
		{"GATEWAY_CLASS", "shared"},
		{"API_PUBLIC_URL", "https://app.example.test/path"},
		{"API_PUBLIC_URL", ""},
		{"OPENCLAW_CONTROL_IDENTITY", ""},
		{"OPENCLAW_CONTROL_IDENTITY", " per-user "},
	} {
		k, v := tc.k, tc.v
		original := env[k]
		env[k] = v
		dial := func(context.Context, string, string) (net.Conn, error) {
			t.Fatalf("contacted gateway with invalid %s", k)
			return nil, net.ErrClosed
		}
		if _, err := probeOpenClawUserScopes(ctx, "fixture-user", "fixture", getenv, dial); err == nil {
			t.Fatalf("missing %s guard", k)
		}
		env[k] = original
	}
}

func TestInternalVMRouterLimitsEachCallerSocketBeforeAuth(t *testing.T) {
	h := NewInternalVMHandler(InternalVMRouterDeps{
		InternalAuth: func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSONStatus(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			})
		},
	})
	call := func(remoteAddr string) int {
		req := httptest.NewRequest(http.MethodPost, "/desk/note", strings.NewReader(`{}`))
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := range 600 {
		if code := call("10.0.0.1:40000"); code != http.StatusUnauthorized {
			t.Fatalf("request %d from the first caller = %d, want 401", i+1, code)
		}
	}
	if code := call("10.0.0.1:40001"); code != http.StatusTooManyRequests {
		t.Fatalf("request 601 from the first caller = %d, want 429", code)
	}
	if code := call("10.0.0.2:40000"); code != http.StatusUnauthorized {
		t.Fatalf("first request from a second caller = %d, want 401", code)
	}
}
