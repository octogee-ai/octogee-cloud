package chatproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const upgradeTicket = "11111111-1111-4111-8111-111111111111"

type upgradeBroker struct {
	fakeBroker
	mu        sync.Mutex
	outcome   RedeemOutcome
	redeemErr error
	redeems   []string
	gatewayID func() (string, error)
}

func (b *upgradeBroker) RedeemOpenClawWS(_ context.Context, ticket, purpose string) (RedeemOutcome, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.redeems = append(b.redeems, ticket+"|"+purpose)
	return b.outcome, b.redeemErr
}

func (b *upgradeBroker) GetUserGatewayID(context.Context, string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.gatewayID == nil {
		return "gw-1", true, nil
	}
	id, err := b.gatewayID()
	return id, err == nil, err
}

func (b *upgradeBroker) redeemCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.redeems)
}

func redeemedFor(uid, gateway string) RedeemOutcome {
	return RedeemOutcome{Kind: "redeemed", Redeemed: &RedeemedOpenClawWS{UID: uid, GatewayID: gateway, ExpectedAgentID: "octogee-alice-coach"}}
}

type upgradeProxy struct {
	proxy     *ChatProxy
	upstreams int
	mu        sync.Mutex
	upLn      *ws.PipeListener
}

func newUpgradeProxy(t *testing.T, broker RuntimeBroker, allowedOrigins string, roster []rollroster.RosterEntry, upstreamErr error) *upgradeProxy {
	t.Helper()
	u := &upgradeProxy{upLn: ws.NewPipeListener()}
	t.Cleanup(func() { _ = u.upLn.Close() })
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	})}
	go func() { _ = upSrv.Serve(u.upLn) }()
	t.Cleanup(func() { _ = upSrv.Close() })
	var gate *rollroster.UpgradeGate
	if roster != nil {
		store := rollroster.NewStore(rollroster.StoreOptions{Subscribe: func(onDocs func([]rollroster.RosterEntry), _ func(error)) func() {
			onDocs(roster)
			return func() {}
		}})
		t.Cleanup(store.Stop)
		gate = rollroster.NewUpgradeGate(rollroster.GateOptions{Store: store, GatewayID: "gw-1", SelfRevisionID: "gw-1"})
	}
	u.proxy = NewChatProxy(ProxyConfig{
		GatewayID:            "gw-1",
		MMInternalURL:        "http://mm.internal",
		RuntimeBroker:        broker,
		UpgradeGate:          gate,
		GatewayWatchInterval: 10 * time.Millisecond,
		OpenOCUpstream: func(ctx context.Context, _ string) (*ws.Conn, bool, error) {
			u.mu.Lock()
			u.upstreams++
			u.mu.Unlock()
			if upstreamErr != nil {
				return nil, false, upstreamErr
			}
			c, _, err := ws.Dial(ctx, "ws://127.0.0.1:18789/", ws.DialOptions{DialContext: u.upLn.DialContext})
			return c, false, err
		},
		Getenv: func(k string) string {
			if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
				return allowedOrigins
			}
			return ""
		},
	})
	return u
}

func (u *upgradeProxy) upstreamCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.upstreams
}

func (u *upgradeProxy) refuse(path, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	if !u.proxy.HandleWSUpgrade(rec, req) {
		rec.WriteHeader(http.StatusTeapot)
	}
	return rec
}

func (u *upgradeProxy) dial(t *testing.T) *ws.Conn {
	t.Helper()
	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { u.proxy.HandleWSUpgrade(w, r) })}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	c, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/openclaw/ws/"+upgradeTicket, DialOpts(http.Header{"Origin": {"https://app.example.com"}}, ln))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestOpenClawSocketUpgradeRefusesBeforeOpeningAnUpstream(t *testing.T) {
	const ticketPath = "/api/g/gw-1/api/openclaw/ws/" + upgradeTicket
	const app = "https://app.example.com"
	for _, tc := range []struct {
		name           string
		allowed        string
		origin, path   string
		outcome        RedeemOutcome
		redeemErr      error
		roster         []rollroster.RosterEntry
		upstreamErr    error
		code           int
		redeemed       bool
		upstreamOpened bool
	}{
		{name: "no origin", allowed: app, path: ticketPath, code: 403},
		{name: "an origin outside the list", allowed: app, origin: "https://evil.example.com", path: ticketPath, code: 403},
		{name: "a look-alike origin", allowed: app, origin: "https://app.example.com.evil.com", path: ticketPath, code: 403},
		{name: "a remote origin without a configured list", origin: "http://evil.com", path: ticketPath, code: 403},
		{name: "a localhost subdomain spoof without a configured list", origin: "https://localhost.evil.com", path: ticketPath, code: 403},
		{name: "a malformed ticket", allowed: app, origin: app, path: "/api/g/gw-1/api/openclaw/ws/not-a-ticket", code: 401},
		{name: "an unknown, expired or unclaimed ticket", allowed: app, origin: app, path: ticketPath, outcome: RedeemOutcome{Kind: "unauthorized"}, code: 401, redeemed: true},
		{name: "an unavailable broker", allowed: app, origin: app, path: ticketPath, redeemErr: errors.New("broker down"), code: 500, redeemed: true},
		{name: "a ticket for another gateway", allowed: app, origin: app, path: ticketPath, outcome: redeemedFor("u-alice", "gw-2"), code: 403, redeemed: true},
		{name: "a moving owner", allowed: app, origin: app, path: ticketPath, outcome: redeemedFor("u-alice", "gw-1"), roster: []rollroster.RosterEntry{{UID: "u-alice", State: rollroster.StateQuiescing}}, code: 503, redeemed: true},
		{name: "an upstream handshake failure", allowed: app, origin: app, path: ticketPath, outcome: redeemedFor("u-alice", "gw-1"), upstreamErr: errors.New("handshake"), code: 502, redeemed: true, upstreamOpened: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker := &upgradeBroker{outcome: tc.outcome, redeemErr: tc.redeemErr}
			u := newUpgradeProxy(t, broker, tc.allowed, tc.roster, tc.upstreamErr)
			rec := u.refuse(tc.path, tc.origin)
			if rec.Code != tc.code || (broker.redeemCount() > 0) != tc.redeemed || (u.upstreamCount() > 0) != tc.upstreamOpened {
				t.Fatalf("%d redeems=%d upstreams=%d %s", rec.Code, broker.redeemCount(), u.upstreamCount(), rec.Body)
			}
		})
	}
}

func TestOpenClawSocketUpgradeAnswersARevisionUnavailableTicketWithARetryableRefusal(t *testing.T) {
	broker := &upgradeBroker{outcome: RedeemOutcome{Kind: "revision-unavailable", Reason: "customer-quiescing"}}
	u := newUpgradeProxy(t, broker, "https://app.example.com", nil, nil)
	rec := u.refuse("/api/g/gw-1/api/openclaw/ws/"+upgradeTicket, "https://app.example.com")
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "2" || !strings.Contains(rec.Body.String(), rollroster.WorkspaceMovingCode) || u.upstreamCount() != 0 {
		t.Fatalf("%d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
}

func TestOpenClawSocketUpgradeChecksTheConversationOwnersRosterForAnActivityMember(t *testing.T) {
	scope := activityScopeFixture()
	scope.OwnerUID = "u-owner"
	broker := &upgradeBroker{outcome: RedeemOutcome{Kind: "redeemed", Redeemed: &RedeemedOpenClawWS{UID: "u-member", GatewayID: "gw-1", ExpectedAgentID: scope.ExpectedAgentID, ActivityConversation: scope}}}
	u := newUpgradeProxy(t, broker, "https://app.example.com", []rollroster.RosterEntry{{UID: "u-member", State: rollroster.StateServing}, {UID: "u-owner", State: rollroster.StateMigrating}}, nil)
	if rec := u.refuse("/api/g/gw-1/api/openclaw/ws/"+upgradeTicket, "https://app.example.com"); rec.Code != 503 || u.upstreamCount() != 0 {
		t.Fatalf("%d upstreams=%d", rec.Code, u.upstreamCount())
	}
}

func TestOpenClawSocketRedeemsItsTicketOnceAndClosesWhenTheGatewayMoves(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moved func() (string, error)
	}{
		{"to another gateway", func() (string, error) { return "gw-2", nil }},
		{"off every gateway", func() (string, error) { return "", &BrokerError{Status: 403, Message: "not assigned"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker := &upgradeBroker{outcome: redeemedFor("u-alice", "gw-1")}
			u := newUpgradeProxy(t, broker, "https://app.example.com", nil, nil)
			client := u.dial(t)
			broker.mu.Lock()
			redeems := append([]string(nil), broker.redeems...)
			broker.mu.Unlock()
			if len(redeems) != 1 || redeems[0] != upgradeTicket+"|openclaw-ws" {
				t.Fatalf("redeems %v", redeems)
			}
			time.Sleep(30 * time.Millisecond)
			broker.mu.Lock()
			broker.gatewayID = tc.moved
			broker.mu.Unlock()
			_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, err := client.ReadMessage()
			var closed *ws.CloseError
			if !errors.As(err, &closed) || closed.Code != ws.CloseGoingAway || closed.Reason != "gatewayId-changed" {
				t.Fatalf("expected a going-away close, got %v", err)
			}
		})
	}
}
