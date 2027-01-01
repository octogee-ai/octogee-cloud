package voice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type migrationCall struct {
	h    http.Handler
	peer string
	auth string
}

func (c migrationCall) send(method, body string) (int, string) {
	req := httptest.NewRequest(method, VoiceMigrationPath, strings.NewReader(body))
	req.RemoteAddr = c.peer
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func migrationBody(op, phase string) string {
	return `{"slug":"alice","operationId":"` + op + `","phase":"` + phase + `"}`
}

func TestVoiceMigrationHandlerAcceptsOnlyLoopbackCallersWithTheGatewayToken(t *testing.T) {
	if _, err := NewVoiceMigrationHandler(" ", NewVoiceMigrationRegistry(time.Hour, nil)); err == nil {
		t.Fatal("built a handler without a gateway token")
	}
	reg := NewVoiceMigrationRegistry(time.Hour, nil)
	h, _ := NewVoiceMigrationHandler("gw-secret", reg)
	for _, tc := range []struct {
		name         string
		call         migrationCall
		method, body string
		code         int
	}{
		{"a remote peer", migrationCall{h, "10.0.0.5:1", "Bearer gw-secret"}, http.MethodPost, migrationBody("op", "hold"), 401},
		{"no token", migrationCall{h, "127.0.0.1:1", ""}, http.MethodPost, migrationBody("op", "hold"), 401},
		{"a wrong token", migrationCall{h, "127.0.0.1:1", "Bearer gw-secretx"}, http.MethodPost, migrationBody("op", "hold"), 401},
		{"a read", migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}, http.MethodGet, "", 405},
		{"an oversized body", migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}, http.MethodPost, `{"slug":"alice","pad":"` + strings.Repeat("x", 2048) + `"}`, 413},
		{"malformed JSON", migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}, http.MethodPost, `{`, 422},
		{"an unsafe slug", migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}, http.MethodPost, `{"slug":"../alice","operationId":"op","phase":"hold"}`, 422},
		{"no operation", migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}, http.MethodPost, `{"slug":"alice","operationId":"","phase":"hold"}`, 422},
		{"an unknown phase", migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}, http.MethodPost, `{"slug":"alice","operationId":"op","phase":"drop"}`, 422},
	} {
		if code, body := tc.call.send(tc.method, tc.body); code != tc.code {
			t.Errorf("%s: %d %s", tc.name, code, body)
		}
	}
	if reg.Begin("alice", func() {}) == nil {
		t.Fatal("a refused request held admission")
	}
	if code, body := (migrationCall{h, "[::1]:1", "Bearer gw-secret"}).send(http.MethodPost, migrationBody("op", "hold")); code != 200 || body != `{"activeCalls":1}` {
		t.Fatalf("loopback hold: %d %s", code, body)
	}
}

func TestVoiceMigrationHoldsAdmissionUntilItsOwnerOrAnExpiredLeaseResumes(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	reg := NewVoiceMigrationRegistry(time.Hour, clock)
	h, _ := NewVoiceMigrationHandler("gw-secret", reg)
	call := migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}

	releaseA := reg.Begin("alice", func() {})
	releaseB := reg.Begin("alice", func() {})
	releaseA()
	releaseA()
	if code, body := call.send(http.MethodPost, migrationBody("op-1", "hold")); code != 200 || body != `{"activeCalls":1}` {
		t.Fatalf("an old close erased a later call: %d %s", code, body)
	}
	if reg.Begin("alice", func() {}) != nil {
		t.Fatal("admitted a call during a hold")
	}
	if reg.Begin("bob", func() {}) == nil {
		t.Fatal("a hold on one workspace closed another")
	}
	for _, phase := range []string{"resume", "hold"} {
		if code, body := call.send(http.MethodPost, migrationBody("op-2", phase)); code != 409 || !strings.Contains(body, "voice_migration_owner_changed") {
			t.Fatalf("another operation %s during a live lease: %d %s", phase, code, body)
		}
	}
	if reg.Begin("alice", func() {}) != nil {
		t.Fatal("a refused resume reopened admission")
	}

	advance(holdTakeoverAfter + time.Second)
	if code, _ := call.send(http.MethodPost, migrationBody("op-2", "hold")); code != 200 {
		t.Fatalf("takeover of an expired hold: %d", code)
	}
	if reg.Begin("alice", func() {}) != nil {
		t.Fatal("a takeover reopened admission")
	}
	if code, _ := call.send(http.MethodPost, migrationBody("op-1", "resume")); code != 409 {
		t.Fatalf("a stale resume released the newer hold: %d", code)
	}
	releaseB()
	if code, body := call.send(http.MethodPost, migrationBody("op-2", "resume")); code != 200 || body != `{"activeCalls":0}` {
		t.Fatalf("owner resume: %d %s", code, body)
	}
	if reg.Begin("alice", func() {}) == nil {
		t.Fatal("admission stayed closed after resume")
	}

	if code, _ := call.send(http.MethodPost, migrationBody("op-3", "hold")); code != 200 {
		t.Fatal(code)
	}
	advance(holdTakeoverAfter + time.Second)
	if code, _ := call.send(http.MethodPost, migrationBody("op-4", "resume")); code != 200 {
		t.Fatalf("another operation could not release an expired hold: %d", code)
	}
}

func TestVoiceMigrationEndsLiveCallsOnlyAfterGraceUnlessResumed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewVoiceMigrationRegistry(60*time.Millisecond, nil)
		h, _ := NewVoiceMigrationHandler("gw-secret", reg)
		call := migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}
		ended := make(chan string, 4)
		reg.Begin("alice", func() { ended <- "resumed-call" })
		_, _ = call.send(http.MethodPost, migrationBody("op-1", "hold"))
		_, _ = call.send(http.MethodPost, migrationBody("op-1", "resume"))
		reg.Begin("bob", func() { ended <- "moved-call" })
		_, _ = (migrationCall{h, "127.0.0.1:1", "Bearer gw-secret"}).send(http.MethodPost, `{"slug":"bob","operationId":"op-2","phase":"hold"}`)
		select {
		case got := <-ended:
			if got != "moved-call" {
				t.Fatalf("ended %s", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a held call outlived the grace period")
		}
		select {
		case got := <-ended:
			t.Fatalf("ended %s", got)
		case <-time.After(150 * time.Millisecond):
		}
	})
}

type admissionBroker struct {
	mockVoiceBroker
	mu     sync.Mutex
	grants []string
}

func (b *admissionBroker) EndGrant(_ context.Context, grant, _ string) error {
	b.mu.Lock()
	b.grants = append(b.grants, grant)
	b.mu.Unlock()
	return b.mockVoiceBroker.EndGrant(context.Background(), grant, "")
}

const admissionTicket = "11111111-2222-3333-4444-555555555555"

func admissionRoute(t *testing.T, redeem func() (*RedeemedVoiceTicket, int, error), roster []rollroster.RosterEntry, reg *VoiceMigrationRegistry) (*ws.UpgradeRouter, *admissionBroker, *int) {
	t.Helper()
	broker := &admissionBroker{mockVoiceBroker: mockVoiceBroker{chID: strings.Repeat("c", 26), threadID: strings.Repeat("r", 26), ended: make(chan struct{}, 4)}}
	redeems := new(int)
	var gate *rollroster.UpgradeGate
	if roster != nil {
		store := rollroster.NewStore(rollroster.StoreOptions{Subscribe: func(onDocs func([]rollroster.RosterEntry), _ func(error)) func() {
			onDocs(roster)
			return func() {}
		}})
		t.Cleanup(store.Stop)
		gate = rollroster.NewUpgradeGate(rollroster.GateOptions{Store: store, GatewayID: "gw-alice", SelfRevisionID: "gw-alice"})
	}
	router := ws.NewUpgradeRouter()
	relay, _ := NewVoiceEventRelay("gw-secret", 30*time.Second, nil, nil)
	RegisterVoiceWSRoute(router, VoiceRouteConfig{
		AllowOrigin: func(string, bool) bool { return true },
		RedeemTicket: func(context.Context, string) (*RedeemedVoiceTicket, int, error) {
			*redeems++
			return redeem()
		},
		EventSourceFor:    func(agentID string) AgentEventSource { return relay.Source(agentID) },
		IsAgentReady:      func(string) bool { return true },
		UpgradeGate:       gate,
		MigrationRegistry: reg,
		ReadRelayStatus: func(context.Context, string) (*RelayStatus, error) {
			return &RelayStatus{Configured: true, Engines: &VoiceEngines{STT: "m", TTS: "m"}}, nil
		},
		CreateRelayClient: func(string) VoiceRelayClient { return &mockRelay{} },
		BrokerClient:      broker,
	})
	return router, broker, redeems
}

func validVoiceTicket() *RedeemedVoiceTicket {
	return &RedeemedVoiceTicket{
		UID: "uid-member", GatewayID: "gw-alice", ExpectedAgentID: "octogee-alice-coach", OwnerUID: "uid-owner", WorkspaceSlug: "alice",
		ChannelID: strings.Repeat("c", 26), ThreadRootPostID: strings.Repeat("r", 26), SessionKey: "sk-1",
		VoiceGrant: strings.Repeat("g", 43), VoiceGrantExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
	}
}

func voiceHandshake(router *ws.UpgradeRouter, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	rec := httptest.NewRecorder()
	if !router.Dispatch(rec, req) {
		rec.WriteHeader(http.StatusTeapot)
	}
	return rec
}

func (b *admissionBroker) endedGrants() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.grants...)
}

func TestVoiceHandshakeRefusesBeforeUpgradeAndRevokesARedeemedGrantItRefuses(t *testing.T) {
	ticket := func(edit func(*RedeemedVoiceTicket)) func() (*RedeemedVoiceTicket, int, error) {
		return func() (*RedeemedVoiceTicket, int, error) {
			v := validVoiceTicket()
			if edit != nil {
				edit(v)
			}
			return v, http.StatusOK, nil
		}
	}
	path := "/api/voice/ws/" + admissionTicket
	for _, tc := range []struct {
		name      string
		path      string
		redeem    func() (*RedeemedVoiceTicket, int, error)
		roster    []rollroster.RosterEntry
		code      int
		errorCode string
		redeemed  bool
		revoked   bool
	}{
		{name: "no ticket", path: "/api/voice/ws/not-a-ticket", redeem: ticket(nil), code: 418},
		{name: "an unauthorized ticket", path: path, redeem: func() (*RedeemedVoiceTicket, int, error) { return nil, http.StatusUnauthorized, nil }, code: 401, errorCode: "VOICE_UNAUTHORIZED", redeemed: true},
		{name: "an unavailable broker", path: path, redeem: func() (*RedeemedVoiceTicket, int, error) { return nil, 0, errors.New("down") }, code: 503, errorCode: "VOICE_REDEEM_FAILED", redeemed: true},
		{name: "a refused redemption", path: path, redeem: func() (*RedeemedVoiceTicket, int, error) { return validVoiceTicket(), http.StatusConflict, nil }, code: 409, errorCode: "VOICE_UNAVAILABLE", redeemed: true},
		{name: "no session", path: path, redeem: ticket(func(v *RedeemedVoiceTicket) { v.SessionKey = "" }), code: 401, errorCode: "VOICE_GRANT_MISSING", redeemed: true},
		{name: "a malformed grant", path: path, redeem: ticket(func(v *RedeemedVoiceTicket) { v.VoiceGrant = "short" }), code: 401, errorCode: "VOICE_GRANT_MISSING", redeemed: true},
		{name: "an expired grant", path: path, redeem: ticket(func(v *RedeemedVoiceTicket) { v.VoiceGrantExpiresAt = time.Now().Add(-time.Second).UnixMilli() }), code: 401, errorCode: "VOICE_GRANT_MISSING", redeemed: true},
		{name: "a workspace owner who is moving", path: path, redeem: ticket(nil), roster: []rollroster.RosterEntry{{UID: "uid-member", State: rollroster.StateServing}, {UID: "uid-owner", State: rollroster.StateQuiescing}}, code: 503, errorCode: "VOICE_ROSTER_REFUSED", redeemed: true, revoked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, broker, redeems := admissionRoute(t, tc.redeem, tc.roster, nil)
			rec := voiceHandshake(router, tc.path)
			if rec.Code != tc.code || rec.Header().Get("x-octogee-ws-error") != tc.errorCode || (*redeems > 0) != tc.redeemed {
				t.Fatalf("%d %q redeems=%d", rec.Code, rec.Header().Get("x-octogee-ws-error"), *redeems)
			}
			if tc.revoked {
				select {
				case <-broker.ended:
				case <-time.After(2 * time.Second):
					t.Fatal("the refused grant was not revoked")
				}
				if got := broker.endedGrants(); len(got) != 1 || got[0] != strings.Repeat("g", 43) {
					t.Fatalf("revoked %v", got)
				}
			}
		})
	}
}

func TestVoiceConnectionDuringAMigrationHoldIsRefusedAndItsGrantRevoked(t *testing.T) {
	reg := NewVoiceMigrationRegistry(time.Hour, nil)
	if _, err := reg.Hold("alice", "op-1"); err != nil {
		t.Fatal(err)
	}
	router, broker, _ := admissionRoute(t, func() (*RedeemedVoiceTicket, int, error) { return validVoiceTicket(), http.StatusOK, nil }, nil, reg)
	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { router.Dispatch(w, r) })}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := ws.Dial(ctx, "ws://edge/api/voice/ws/"+admissionTicket, ws.DialOptions{DialContext: ln.DialContext})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(msg), `"recoverable":false`) || !strings.Contains(string(msg), "moving") {
		t.Fatalf("%s %v", msg, err)
	}
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("the socket stayed open")
	}
	select {
	case <-broker.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the grant was not revoked")
	}
}

func TestVoiceRefusesASecondSessionStartWhileAuthorizationIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := newFallbackBroker()
		broker.binding = make(chan struct{}, 2)
		broker.hold = make(chan struct{})
		run := startFallbackRunWith(t, broker, false, true, func(*ws.Conn, string, string) {}, sessionStart(""))
		select {
		case <-broker.binding:
		case <-time.After(3 * time.Second):
			t.Fatal("the grant was never bound")
		}
		go func() { _ = run.client.WriteText(sessionStart("")) }()
		time.Sleep(50 * time.Millisecond)
		close(broker.hold)
		run.waitFor(t, isReadyWithEngine("platform-stt"))
		run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "error" && ev["recoverable"] != false })
		broker.mu.Lock()
		defer broker.mu.Unlock()
		if len(broker.bound) != 1 {
			t.Fatalf("bound %v", broker.bound)
		}
	})
}
