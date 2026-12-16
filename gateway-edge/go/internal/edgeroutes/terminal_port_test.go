package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const terminalChannel = "abcdefghijklmnopqrstuvwxyz"

type terminalHarness struct {
	t         *testing.T
	mu        sync.Mutex
	access    func() (vmroutes.NativeAdminAccessOutcome, error)
	channel   func() (*TerminalConversation, error)
	accessed  atomic.Int32
	dials     atomic.Int32
	scopes    map[string]bool
	upstream  chan string
	router    *TerminalRouter
	wsRouter  *ws.UpgradeRouter
	browserLn *ws.PipeListener
}

func newTerminalHarness(t *testing.T) *terminalHarness {
	t.Helper()
	h := &terminalHarness{t: t, scopes: map[string]bool{"operator.admin": true}, upstream: make(chan string, 8)}
	h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
		return vmroutes.NativeAdminAccessOutcome{Kind: "allowed", GatewayID: "gw-alice", WorkspaceSlug: "alice", CanControl: true}, nil
	}
	h.channel = func() (*TerminalConversation, error) {
		return &TerminalConversation{AgentID: "octogee-alice-coach", SessionKey: "agent:octogee-alice-coach:mattermost:channel:" + terminalChannel}, nil
	}
	upLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = upLn.Close() })
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			h.upstream <- string(data)
		}
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	t.Cleanup(func() { _ = upSrv.Close() })

	h.router = NewTerminalRouter(TerminalConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		Available:      true,
		AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
		ResolveAccess: func(_ context.Context, gatewayID, authorization string) (vmroutes.NativeAdminAccessOutcome, error) {
			h.accessed.Add(1)
			if gatewayID != "gw-alice" || authorization != "Bearer tok" {
				return vmroutes.NativeAdminAccessOutcome{Kind: "unauthenticated"}, nil
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.access()
		},
		ResolveChannel: func(_ context.Context, uid, gatewayID, channelID string) (*TerminalConversation, error) {
			if uid != "uid-1" || gatewayID != "gw-alice" || channelID != terminalChannel {
				return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden}
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.channel()
		},
		OpenUpstream: func(ctx context.Context, _ *TerminalSession) (*TerminalUpstream, error) {
			h.dials.Add(1)
			c, _, err := ws.Dial(ctx, "ws://upstream/", ws.DialOptions{DialContext: upLn.DialContext})
			if err != nil {
				return nil, err
			}
			return &TerminalUpstream{Conn: c, Scopes: h.scopes}, nil
		},
		AuthorizationInterval: time.Hour,
	})
	h.wsRouter = ws.NewUpgradeRouter()
	h.router.RegisterWS(h.wsRouter, func(origin string, hasOrigin bool) bool { return !hasOrigin || origin == "https://app.octogee.test" })
	h.browserLn = ws.NewPipeListener()
	t.Cleanup(func() { _ = h.browserLn.Close() })
	edge := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.wsRouter.Dispatch(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = edge.Serve(h.browserLn) }()
	t.Cleanup(func() { _ = edge.Close() })
	return h
}

func (h *terminalHarness) set(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn()
}

func (h *terminalHarness) ticketCall(gateway, authorization, body string) (int, map[string]any, http.Header) {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ticket", strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	req = WithGatewayID(req, gateway)
	rec := httptest.NewRecorder()
	h.router.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Header()
}

func (h *terminalHarness) ticket() string {
	h.t.Helper()
	code, out, _ := h.ticketCall("gw-alice", "Bearer tok", `{"channelId":"`+terminalChannel+`"}`)
	ticket, _ := out["ticket"].(string)
	if code != 200 || ticket == "" {
		h.t.Fatalf("ticket: %d %v", code, out)
	}
	return ticket
}

func (h *terminalHarness) dial(path, origin string) (*ws.Conn, int, error) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := ws.DialOptions{DialContext: h.browserLn.DialContext}
	if origin != "" {
		opts.Headers = http.Header{"Origin": {origin}}
	}
	c, resp, err := ws.Dial(ctx, "ws://edge"+path, opts)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if c != nil {
		h.t.Cleanup(func() { _ = c.Close() })
	}
	return c, status, err
}

func TestTerminalTicketRefusesCallersBeforeIssuingATicket(t *testing.T) {
	valid := `{"channelId":"` + terminalChannel + `"}`
	for _, tc := range []struct {
		name, gateway, authorization, body string
		setup                              func(*terminalHarness)
		code                               int
		errCode                            string
		brokerAsked                        bool
	}{
		{name: "another gateway's path", gateway: "gw-other", authorization: "Bearer tok", body: valid, code: 404, errCode: "terminal_unavailable"},
		{name: "a gateway without a terminal", gateway: "gw-alice", authorization: "Bearer tok", body: valid, setup: func(h *terminalHarness) { h.router.cfg.Available = false }, code: 404, errCode: "terminal_unavailable"},
		{name: "no bearer", gateway: "gw-alice", body: valid, code: 401, brokerAsked: true},
		{name: "a member without native admin scope", gateway: "gw-alice", authorization: "Bearer tok", body: valid, setup: func(h *terminalHarness) {
			h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
				return vmroutes.NativeAdminAccessOutcome{Kind: "forbidden"}, nil
			}
		}, code: 403, errCode: "forbidden", brokerAsked: true},
		{name: "no owned gateway", gateway: "gw-alice", authorization: "Bearer tok", body: valid, setup: func(h *terminalHarness) {
			h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
				return vmroutes.NativeAdminAccessOutcome{Kind: "not_found"}, nil
			}
		}, code: 404, errCode: "terminal_unavailable", brokerAsked: true},
		{name: "the broker cannot answer", gateway: "gw-alice", authorization: "Bearer tok", body: valid, setup: func(h *terminalHarness) {
			h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
				return vmroutes.NativeAdminAccessOutcome{}, errors.New("down")
			}
		}, code: 503, errCode: "access_unavailable", brokerAsked: true},
		{name: "a client-supplied reply root", gateway: "gw-alice", authorization: "Bearer tok", body: `{"channelId":"` + terminalChannel + `","rootId":"abcdefghijklmnopqrstuvwxy1"}`, code: 400, errCode: "invalid_conversation", brokerAsked: true},
		{name: "a client-supplied terminal owner", gateway: "gw-alice", authorization: "Bearer tok", body: `{"channelId":"` + terminalChannel + `","uid":"uid-2"}`, code: 400, errCode: "invalid_conversation", brokerAsked: true},
		{name: "a malformed channel", gateway: "gw-alice", authorization: "Bearer tok", body: `{"channelId":"../general"}`, code: 400, errCode: "invalid_conversation", brokerAsked: true},
		{name: "a channel the caller cannot reach", gateway: "gw-alice", authorization: "Bearer tok", body: valid, setup: func(h *terminalHarness) {
			h.channel = func() (*TerminalConversation, error) {
				return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden}
			}
		}, code: 403, errCode: "conversation_unavailable", brokerAsked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTerminalHarness(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			code, out, _ := h.ticketCall(tc.gateway, tc.authorization, tc.body)
			if code != tc.code || (tc.errCode != "" && out["error"] != tc.errCode) || out["ticket"] != nil {
				t.Fatalf("%d %v", code, out)
			}
			if (h.accessed.Load() > 0) != tc.brokerAsked {
				t.Fatalf("broker asked %d times", h.accessed.Load())
			}
		})
	}
}

func TestTerminalTicketIsSingleUseAndBoundToItsCallerAndConversation(t *testing.T) {
	h := newTerminalHarness(t)
	_, _, header := h.ticketCall("gw-alice", "Bearer tok", `{"channelId":"`+terminalChannel+`"}`)
	if header.Get("Cache-Control") != "no-store" {
		t.Fatalf("ticket cacheable: %q", header.Get("Cache-Control"))
	}
	ticket := h.ticket()
	c, _, err := h.dial(TerminalWSPrefix+ticket, "")
	if err != nil {
		t.Fatalf("first redemption: %v", err)
	}
	_ = c.Close()
	if _, status, err := h.dial(TerminalWSPrefix+ticket, ""); err == nil || status != http.StatusUnauthorized {
		t.Fatalf("second redemption: %d %v", status, err)
	}

	for _, tc := range []struct {
		name   string
		change func(*terminalHarness)
		status int
	}{
		{"native admin access is revoked", func(h *terminalHarness) {
			h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
				return vmroutes.NativeAdminAccessOutcome{Kind: "forbidden"}, nil
			}
		}, http.StatusUnauthorized},
		{"the workspace behind the gateway changes", func(h *terminalHarness) {
			h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
				return vmroutes.NativeAdminAccessOutcome{Kind: "allowed", GatewayID: "gw-alice", WorkspaceSlug: "mallory"}, nil
			}
		}, http.StatusUnauthorized},
		{"the conversation moves to another session", func(h *terminalHarness) {
			h.channel = func() (*TerminalConversation, error) {
				return &TerminalConversation{AgentID: "octogee-alice-coach", SessionKey: "agent:octogee-alice-coach:other"}, nil
			}
		}, http.StatusUnauthorized},
		{"the caller loses the conversation", func(h *terminalHarness) {
			h.channel = func() (*TerminalConversation, error) {
				return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden}
			}
		}, http.StatusUnauthorized},
		{"the authorization broker is down", func(h *terminalHarness) {
			h.access = func() (vmroutes.NativeAdminAccessOutcome, error) {
				return vmroutes.NativeAdminAccessOutcome{}, errors.New("down")
			}
		}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTerminalHarness(t)
			ticket := h.ticket()
			h.set(func() { tc.change(h) })
			if _, status, err := h.dial(TerminalWSPrefix+ticket, ""); err == nil || status != tc.status || h.dials.Load() != 0 {
				t.Fatalf("%d %v dials=%d", status, err, h.dials.Load())
			}
		})
	}
}

func TestTerminalSocketRefusesUnknownTicketsAndForeignOrigins(t *testing.T) {
	h := newTerminalHarness(t)
	if _, status, err := h.dial(TerminalWSPrefix+"00000000-0000-4000-8000-000000000000", ""); err == nil || status != http.StatusUnauthorized {
		t.Errorf("unknown ticket: %d %v", status, err)
	}
	for _, path := range []string{
		TerminalWSPrefix,
		TerminalWSPrefix + "not-a-ticket",
		TerminalWSPrefix + h.ticket() + "/extra",
	} {
		if _, status, err := h.dial(path, ""); err == nil || status < 400 || status >= 500 {
			t.Errorf("%s: %d %v", path, status, err)
		}
	}
	if _, status, err := h.dial(TerminalWSPrefix+h.ticket(), "https://evil.example"); err == nil || status != http.StatusForbidden {
		t.Errorf("foreign origin: %d %v", status, err)
	}
	if h.dials.Load() != 0 {
		t.Fatalf("dialed OpenClaw for a refused socket: %d", h.dials.Load())
	}
}

func TestTerminalRelayCarriesOnlyTheTerminalFamily(t *testing.T) {
	for _, raw := range []string{
		`not json`, `[]`, `"terminal.open"`,
		`{"type":"res","id":"1","method":"terminal.open","params":{}}`,
		`{"type":"req","method":"terminal.open","params":{}}`,
		`{"type":"req","id":"1","params":{}}`,
		`{"type":"req","id":"1","method":"terminal.open","params":[]}`,
		`{"type":"req","id":"1","method":"exec.run","params":{}}`,
		`{"type":"req","id":"1","method":"config.patch","params":{}}`,
	} {
		if DecideTerminalRequest(raw, "octogee-alice-coach").Allowed {
			t.Errorf("allowed %s", raw)
		}
	}
	for raw, want := range map[string]bool{
		`{"type":"res","id":"1","ok":true}`:                            true,
		`{"type":"event","event":"terminal.data","payload":{}}`:        true,
		`{"type":"event","event":"terminal.exit","payload":{}}`:        true,
		`{"type":"res","ok":true}`:                                     false,
		`{"type":"event","event":"chat","payload":{"text":"private"}}`: false,
		`{"type":"event","event":"agent","payload":{}}`:                false,
		`{"type":"event","event":"presence","payload":{}}`:             false,
		`{"type":"req","id":"1","method":"terminal.open","params":{}}`: false,
		`not json`: false,
	} {
		if TerminalServerFrameAllowed(raw) != want {
			t.Errorf("%s: want %v", raw, want)
		}
	}

	h := newTerminalHarness(t)
	c, _, err := h.dial(TerminalWSPrefix+h.ticket(), "https://app.octogee.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WriteText(`{"type":"req","id":"x1","method":"exec.run","params":{"command":"id"}}`); err != nil {
		t.Fatal(err)
	}
	_, msg, err := c.ReadMessage()
	if err != nil || !strings.Contains(string(msg), `"POLICY_DENIED"`) || !strings.Contains(string(msg), `"x1"`) {
		t.Fatalf("policy denial: %s %v", msg, err)
	}
	if err := c.WriteText(`{"type":"req","id":"x2","method":"terminal.open","params":{"cols":80,"rows":24}}`); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-h.upstream:
		if strings.Contains(got, "exec.run") || !strings.Contains(got, `"x2"`) {
			t.Fatalf("upstream received %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("terminal.open never reached OpenClaw")
	}
}

func TestTerminalRelayRefusesAnOpenClawConnectionWithoutAdminScope(t *testing.T) {
	h := newTerminalHarness(t)
	h.scopes = map[string]bool{"operator.read": true}
	c, _, err := h.dial(TerminalWSPrefix+h.ticket(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = c.WriteText(`{"type":"req","id":"1","method":"terminal.open","params":{"cols":80,"rows":24}}`)
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("socket stayed open without the admin scope")
	}
	select {
	case got := <-h.upstream:
		t.Fatalf("relayed %s without the admin scope", got)
	default:
	}
}
