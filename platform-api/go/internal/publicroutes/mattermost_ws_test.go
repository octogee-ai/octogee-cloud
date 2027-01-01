package publicroutes

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const (
	wsOrigin   = "https://app.example.com"
	wsUpstream = "http://mattermost.internal:8065"
	wsHello    = `{"event":"hello"}`
)

type wsHijackRecorder struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	br       *bufio.Reader
	hijacked bool
}

func (h *wsHijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return h.conn, bufio.NewReadWriter(h.br, bufio.NewWriter(h.conn)), nil
}

func pipeDialHandler(t *testing.T, handler http.Handler) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	return func(context.Context, string, string) (net.Conn, error) {
		clientRaw, serverRaw := net.Pipe()
		t.Cleanup(func() {
			_ = clientRaw.Close()
			_ = serverRaw.Close()
		})
		go func() {
			br := bufio.NewReader(serverRaw)
			req, err := http.ReadRequest(br)
			if err != nil {
				_ = serverRaw.Close()
				return
			}
			rec := &wsHijackRecorder{ResponseRecorder: httptest.NewRecorder(), conn: serverRaw, br: br}
			handler.ServeHTTP(rec, req)
			if !rec.hijacked {
				_ = rec.Result().Write(serverRaw)
				_ = serverRaw.Close()
			}
		}()
		return clientRaw, nil
	}
}

// fakeMattermost is the WebSocket server behind the proxy. It records what reaches it.
type fakeMattermost struct {
	onOpen func(*ws.Conn)                            // runs once per connection, before the first read
	reply  func(conn *ws.Conn, op byte, data string) // nil answers every frame with hello
	silent bool                                      // reads everything and answers nothing, not even a ping

	closed chan error // why each connection ended

	serving sync.WaitGroup
	mu      sync.Mutex
	dials   int
	headers http.Header
	path    string
	frames  []string
}

func (m *fakeMattermost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.serving.Add(1)
	defer m.serving.Done()
	conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
	if err != nil {
		return
	}
	defer conn.Close()
	m.mu.Lock()
	m.headers, m.path = r.Header, r.URL.Path
	m.mu.Unlock()
	if m.onOpen != nil {
		m.onOpen(conn)
	}
	if m.silent {
		_, _ = io.Copy(io.Discard, w.(*wsHijackRecorder).conn)
		return
	}
	for {
		op, data, err := conn.ReadMessage()
		if err != nil {
			m.closed <- err
			return
		}
		m.mu.Lock()
		m.frames = append(m.frames, string(data))
		m.mu.Unlock()
		if m.reply == nil {
			_ = conn.WriteText([]byte(wsHello))
		} else {
			m.reply(conn, op, string(data))
		}
	}
}

func (m *fakeMattermost) dialCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dials
}

func (m *fakeMattermost) wantDials(t *testing.T, want int) {
	t.Helper()
	if got := m.dialCount(); got != want {
		t.Fatalf("upstream dials = %d, want %d", got, want)
	}
}

// newWSProxy puts a proxy in front of m. adjust changes its configuration first.
func newWSProxy(t *testing.T, m *fakeMattermost, adjust func(*MattermostWSDeps)) *MattermostWSProxy {
	t.Helper()
	m.closed = make(chan error, 64)
	dial := pipeDialHandler(t, m)
	deps := MattermostWSDeps{
		MMInternalURL:  wsUpstream,
		AllowedOrigins: []string{wsOrigin},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			m.mu.Lock()
			m.dials++
			m.mu.Unlock()
			return dial(ctx, network, addr)
		},
	}
	if adjust != nil {
		adjust(&deps)
	}
	proxy := NewMattermostWSProxy(deps)
	t.Cleanup(proxy.Close)
	return proxy
}

// wantRelayed closes the proxy, waits for the upstream to read everything and compares what it read.
func wantRelayed(t *testing.T, proxy *MattermostWSProxy, m *fakeMattermost, want ...string) {
	t.Helper()
	waitProxyClose(t, proxy)
	m.serving.Wait()
	if !slices.Equal(m.frames, want) {
		t.Fatalf("frames relayed upstream = %q, want %q", m.frames, want)
	}
}

func wsHeaders(bearer string) http.Header {
	headers := http.Header{"Origin": {wsOrigin}}
	if bearer != "" {
		headers.Set("Authorization", "Bearer "+bearer)
	}
	return headers
}

func tryDialWS(t *testing.T, handler http.Handler, headers http.Header) (*ws.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, err := ws.Dial(ctx, "ws://api.local"+MattermostWSPath, ws.DialOptions{Headers: headers, Dial: pipeDialHandler(t, handler)})
	if err == nil {
		t.Cleanup(func() { _ = conn.Close() })
	}
	return conn, err
}

// dialWS opens a browser connection whose reads give up after five seconds.
func dialWS(t *testing.T, handler http.Handler, headers http.Header) *ws.Conn {
	t.Helper()
	conn, err := tryDialWS(t, handler, headers)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	return conn
}

func challengeFrame(token string) string {
	return `{"seq":1,"action":"authentication_challenge","data":{"token":"` + token + `"}}`
}

func sendText(t *testing.T, conn *ws.Conn, frame string) {
	t.Helper()
	if err := conn.WriteText([]byte(frame)); err != nil {
		t.Fatalf("write %q: %v", frame, err)
	}
}

func wantText(t *testing.T, conn *ws.Conn, want string) {
	t.Helper()
	if op, data, err := conn.ReadMessage(); err != nil || op != ws.OpText || string(data) != want {
		t.Fatalf("read (%d, %q, %v), want text %q", op, data, err, want)
	}
}

// wantClose reads until the connection ends and compares the close. An empty reason accepts any.
func wantClose(t *testing.T, conn *ws.Conn, code int, reason string) {
	t.Helper()
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			wantCloseError(t, err, code, reason)
			return
		}
	}
}

func wantCloseError(t *testing.T, err error, code int, reason string) {
	t.Helper()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != code || reason != "" && ce.Reason != reason {
		t.Fatalf("closed with %v, want CloseError(%d, %q)", err, code, reason)
	}
}

func wsUpgradeResponse(handler http.Handler, method string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, MattermostWSPath, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	for k, vals := range headers {
		req.Header[k] = vals
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// wsUpgradeAdmitted is the status of an upgrade that passed every check: a recorder cannot be hijacked.
const wsUpgradeAdmitted = http.StatusBadRequest

func wsUpgradeStatus(handler http.Handler, method string, headers http.Header) int {
	return wsUpgradeResponse(handler, method, headers).Code
}

func waitProxyClose(t *testing.T, proxy *MattermostWSProxy) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		proxy.Close()
		close(done)
	}()
	waitChan(t, done, "active bridges to exit")
}

func waitChan(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

// verifyTokens accepts the bearer tokens it is given and maps each to a user.
func verifyTokens(uids map[string]string) middleware.TokenVerifier {
	return func(_ context.Context, token string) (middleware.AuthUser, error) {
		if uid, ok := uids[token]; ok {
			return middleware.AuthUser{UID: uid}, nil
		}
		return middleware.AuthUser{}, errors.New("unknown bearer token")
	}
}

// verifyChallenges accepts the Mattermost tokens it is given and maps each to a user.
func verifyChallenges(uids map[string]string) func(context.Context, string) (string, error) {
	return func(_ context.Context, token string) (string, error) {
		if uid, ok := uids[token]; ok {
			return uid, nil
		}
		return "", errors.New("unknown challenge token")
	}
}

// linkedStore holds one active user per Mattermost account.
func linkedStore(mmUserIDs map[string]string) *fakePublicStore {
	store := newFakePublicStore()
	for uid, mmUserID := range mmUserIDs {
		store.users[uid] = linkedUser(uid, mmUserID)
	}
	return store
}

func linkedUser(uid, mmUserID string) *platformstate.PlatformUserRecord {
	return &platformstate.PlatformUserRecord{UID: uid, MattermostUserID: &mmUserID}
}

// signedInAsAlice signs "alice-oidc" in at the upgrade and accepts "alice-pat" as her challenge.
func signedInAsAlice(deps *MattermostWSDeps) {
	deps.Store = linkedStore(map[string]string{"u-alice": "mmalice1000000000000000001"})
	deps.VerifyToken = verifyTokens(map[string]string{"alice-oidc": "u-alice"})
	deps.VerifyAuthChallengeUser = verifyChallenges(map[string]string{"alice-pat": "u-alice"})
}

func TestMattermostWSOriginValidation(t *testing.T) {
	env := map[string]string{"PUBLIC_APP_ORIGINS": "https://app.example.com, https://alt.example.com"}
	local := map[string]string{"PUBLIC_APP_ORIGINS": env["PUBLIC_APP_ORIGINS"], "OCTOGEE_ALLOW_LOCAL_ORIGINS": "true"}
	for _, tc := range []struct {
		name, origin string
		env          map[string]string
		admitted     bool
	}{
		{"first configured origin", "https://app.example.com", env, true},
		{"second configured origin", "https://alt.example.com", env, true},
		{"missing origin", "", env, false},
		{"another origin", "https://evil.example.com", env, false},
		{"configured origin as a prefix", "https://app.example.com.evil.com", env, false},
		{"configured host over http", "http://app.example.com", env, false},
		{"localhost without opt-in", "http://localhost:4322", env, false},
		{"localhost with opt-in", "http://localhost:4322", local, true},
		{"localhost as a prefix with opt-in", "http://localhost.evil.com:4322", local, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newWSProxy(t, &fakeMattermost{}, func(deps *MattermostWSDeps) {
				deps.AllowedOrigins, deps.Getenv = nil, func(k string) string { return tc.env[k] }
			})
			headers := http.Header{}
			if tc.origin != "" {
				headers.Set("Origin", tc.origin)
			}
			if tc.admitted {
				_ = dialWS(t, proxy, headers).WriteClose(1000, "done")
			} else if got := wsUpgradeStatus(proxy, http.MethodGet, headers); got != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", got)
			}
		})
	}
}

// Every row breaks one thing in a request that is otherwise admitted, so each check answers alone.
func TestMattermostWSUpgradeDecision(t *testing.T) {
	required := func(deps *MattermostWSDeps) { deps.RequireUpgradeAuth = true }
	yesOrNoOnly := func(deps *MattermostWSDeps) {
		deps.Store, deps.VerifyAuthChallengeUser = nil, nil
		deps.VerifyAuthChallenge = func(context.Context, string) error { return nil }
	}
	signedInAs := func(user middleware.AuthUser, err error) func(*MattermostWSDeps) {
		return func(deps *MattermostWSDeps) {
			deps.VerifyToken = func(context.Context, string) (middleware.AuthUser, error) { return user, err }
		}
	}
	for _, tc := range []struct {
		name          string
		method        string
		authorization string
		adjust        func(*MattermostWSDeps)
		want          int
	}{
		{name: "valid bearer", authorization: "Bearer alice-oidc", want: wsUpgradeAdmitted},
		{name: "lowercase scheme", authorization: "bearer alice-oidc", want: wsUpgradeAdmitted},
		{name: "valid bearer where one is required", authorization: "Bearer alice-oidc", adjust: required, want: wsUpgradeAdmitted},
		{name: "no bearer where none is required", want: wsUpgradeAdmitted},
		{name: "no bearer where one is required", adjust: required, want: http.StatusUnauthorized},
		{name: "POST", method: http.MethodPost, authorization: "Bearer alice-oidc", want: http.StatusMethodNotAllowed},
		{name: "no Mattermost URL", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) { deps.MMInternalURL = "" }, want: http.StatusBadGateway},
		{name: "another scheme", authorization: "Basic alice-oidc", want: http.StatusUnauthorized},
		{name: "scheme without a token", authorization: "Bearer", want: http.StatusUnauthorized},
		{name: "revoked bearer", authorization: "Bearer revoked-oidc", want: http.StatusUnauthorized},
		{name: "identity service unavailable", authorization: "Bearer alice-oidc", adjust: signedInAs(middleware.AuthUser{}, middleware.ErrIdentityService), want: http.StatusServiceUnavailable},
		{name: "blank user", authorization: "Bearer alice-oidc", adjust: signedInAs(middleware.AuthUser{UID: " "}, nil), want: http.StatusUnauthorized},
		{name: "no user record", authorization: "Bearer alice-oidc", adjust: signedInAs(middleware.AuthUser{UID: "u-unknown"}, nil), want: http.StatusForbidden},
		{name: "suspended user", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) {
			deps.Store.(*fakePublicStore).users["u-alice"].AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"}
		}, want: http.StatusForbidden},
		{name: "user without a Mattermost account", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) {
			deps.Store.(*fakePublicStore).users["u-alice"].MattermostUserID = nil
		}, want: wsUpgradeAdmitted},
		{name: "user lookup fails", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) {
			deps.Store = &hookChallengeStore{getUser: func(context.Context, string) (*platformstate.PlatformUserRecord, error) {
				return nil, errors.New("store down")
			}}
		}, want: http.StatusServiceUnavailable},
		{name: "no user store", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) { deps.Store = nil }, want: http.StatusServiceUnavailable},
		{name: "no challenge user verifier", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) {
			deps.VerifyAuthChallengeUser = nil
		}, want: http.StatusServiceUnavailable},
		{name: "only a yes-or-no challenge verifier", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) {
			deps.VerifyAuthChallengeUser, deps.VerifyAuthChallenge = nil, func(context.Context, string) error { return nil }
		}, want: http.StatusServiceUnavailable},
		{name: "only a yes-or-no challenge verifier, no bearer", adjust: yesOrNoOnly, want: wsUpgradeAdmitted},
		{name: "only a yes-or-no challenge verifier, revoked bearer", authorization: "Bearer revoked-oidc", adjust: yesOrNoOnly, want: http.StatusUnauthorized},
		// Without a bearer these three stop at the configuration check, before the header is read.
		{name: "required without a token verifier", adjust: func(deps *MattermostWSDeps) {
			deps.RequireUpgradeAuth, deps.VerifyToken = true, nil
		}, want: http.StatusServiceUnavailable},
		{name: "required without a token verifier, with a bearer", authorization: "Bearer alice-oidc", adjust: func(deps *MattermostWSDeps) {
			deps.RequireUpgradeAuth, deps.VerifyToken = true, nil
		}, want: http.StatusServiceUnavailable},
		{name: "required without a user store", adjust: func(deps *MattermostWSDeps) {
			deps.RequireUpgradeAuth, deps.Store = true, nil
		}, want: http.StatusServiceUnavailable},
		{name: "required without a challenge user verifier", adjust: func(deps *MattermostWSDeps) {
			deps.RequireUpgradeAuth, deps.VerifyAuthChallengeUser = true, nil
		}, want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &fakeMattermost{}
			proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
				signedInAsAlice(deps)
				if tc.adjust != nil {
					tc.adjust(deps)
				}
			})
			headers := wsHeaders("")
			if tc.authorization != "" {
				headers.Set("Authorization", tc.authorization)
			}
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			if got := wsUpgradeStatus(proxy, method, headers); got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
			upstream.wantDials(t, 0)
		})
	}
}

func TestMattermostWSBidirectionalRelayAuthChallengeAndPingPong(t *testing.T) {
	upstream := &fakeMattermost{reply: func(conn *ws.Conn, op byte, data string) {
		switch {
		case strings.Contains(data, `"authentication_challenge"`):
			_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":1}`))
			_ = conn.WriteText([]byte(wsHello))
		case strings.Contains(data, `"action":"ping"`):
			_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":2}`))
		case op == ws.OpBinary:
			_ = conn.WriteBinary([]byte("echo:" + data))
		}
	}}
	proxy := newWSProxy(t, upstream, nil)
	client := dialWS(t, proxy, wsHeaders(""))
	ponged := make(chan struct{})
	client.SetOnPong(func() { close(ponged) })

	sendText(t, client, challengeFrame("mmtok-secret"))
	wantText(t, client, `{"status":"OK","seq_reply":1}`)
	wantText(t, client, wsHello)

	// The pong arrives while the next reply is read.
	pinged := make(chan error, 1)
	go func() {
		if err := client.WritePing([]byte("keepalive")); err != nil {
			pinged <- err
			return
		}
		pinged <- client.WriteText([]byte(`{"seq":2,"action":"ping"}`))
	}()
	wantText(t, client, `{"status":"OK","seq_reply":2}`)
	if err := <-pinged; err != nil {
		t.Fatal(err)
	}
	waitChan(t, ponged, "the pong")

	if err := client.WriteBinary([]byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if op, data, err := client.ReadMessage(); err != nil || op != ws.OpBinary || !bytes.Equal(data, []byte("echo:\x01\x02\x03")) {
		t.Fatalf("binary echo = (%d, %x, %v)", op, data, err)
	}
	_ = client.WriteClose(1000, "done")
	wantRelayed(t, proxy, upstream, challengeFrame("mmtok-secret"), `{"seq":2,"action":"ping"}`, "\x01\x02\x03")
	if upstream.path != MattermostWSPath || upstream.headers.Get("Origin") != "" {
		t.Fatalf("upstream got path %q and origin %q, want %q and none", upstream.path, upstream.headers.Get("Origin"), MattermostWSPath)
	}
}

func TestMattermostWSPropagatesDownstreamAndUpstreamClose(t *testing.T) {
	t.Run("downstream close propagates to upstream", func(t *testing.T) {
		upstream := &fakeMattermost{}
		proxy := newWSProxy(t, upstream, nil)
		if err := dialWS(t, proxy, wsHeaders("")).WriteClose(1000, "bye"); err != nil {
			t.Fatal(err)
		}
		wantCloseError(t, <-upstream.closed, 1000, "bye")
		waitProxyClose(t, proxy)
	})
	t.Run("upstream close propagates to downstream", func(t *testing.T) {
		upstream := &fakeMattermost{reply: func(conn *ws.Conn, _ byte, _ string) { _ = conn.WriteClose(1008, "invalid token") }}
		proxy := newWSProxy(t, upstream, nil)
		client := dialWS(t, proxy, wsHeaders(""))
		sendText(t, client, challengeFrame("bad"))
		wantClose(t, client, 1008, "invalid token")
		waitProxyClose(t, proxy)
	})
}

// Codes that may not appear in a close frame, or that no side may send, become "going away".
func TestRelayCloseCode(t *testing.T) {
	for code, want := range map[int]int{
		0: 1001, 999: 1001, 1000: 1000, 1003: 1003, 1004: 1001, 1005: 1001, 1006: 1001, 1007: 1007,
		1008: 1008, 1014: 1014, 1015: 1001, 1016: 1016, 4999: 4999, 5000: 1001,
	} {
		if got := relayCloseCode(code); got != want {
			t.Errorf("relayCloseCode(%d) = %d, want %d", code, got, want)
		}
	}
}

func TestMattermostWSUpstreamDialFailureClosesClientCleanly(t *testing.T) {
	for name, timeout := range map[string]time.Duration{"default dial timeout": 0, "own dial timeout": 2 * time.Second} {
		t.Run(name, func(t *testing.T) {
			proxy := newWSProxy(t, &fakeMattermost{}, func(deps *MattermostWSDeps) {
				deps.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") }
				deps.UpstreamDialTimeout = timeout
			})
			wantClose(t, dialWS(t, proxy, wsHeaders("")), 1001, "upstream_dial_failed")
			waitProxyClose(t, proxy)
		})
	}
}

func TestMattermostWSShutdownClosesConnectionsWithoutLeaks(t *testing.T) {
	opened := make(chan struct{})
	upstream := &fakeMattermost{onOpen: func(*ws.Conn) { close(opened) }}
	shutdownCtx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) { deps.ShutdownCtx = shutdownCtx })
	client := dialWS(t, proxy, wsHeaders(""))
	waitChan(t, opened, "the upstream connection")
	shutdown()

	wantClose(t, client, 1001, "")
	err := <-upstream.closed
	var ne net.Error
	if !errors.As(err, &ne) && !errors.Is(err, net.ErrClosed) {
		wantCloseError(t, err, 1001, "")
	}
	waitProxyClose(t, proxy)
	if got := wsUpgradeStatus(proxy, http.MethodGet, wsHeaders("")); got != http.StatusServiceUnavailable {
		t.Fatalf("post-shutdown status = %d, want 503", got)
	}
}

func TestMattermostWSShutdownDoesNotWaitForAClientThatStoppedReading(t *testing.T) {
	t.Parallel()
	writing := make(chan struct{})
	upstream := &fakeMattermost{onOpen: func(conn *ws.Conn) {
		close(writing)
		for range 16 {
			if err := conn.WriteText([]byte(strings.Repeat("x", 4096))); err != nil {
				return
			}
		}
	}}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		deps.PingInterval, deps.ReadIdleTimeout = 50*time.Millisecond, 250*time.Millisecond
	})
	dialWS(t, proxy, wsHeaders(""))
	<-writing
	// Nothing reads the browser side, so a relayed write is soon holding the write lock.
	time.Sleep(30 * time.Millisecond)
	waitProxyClose(t, proxy)
}

// Alice sends each challenge on a connection that the upgrade already signed in as hers.
func TestMattermostWSChallengeMustMatchTheUpgradeIdentity(t *testing.T) {
	mm := map[string]string{"u-alice": "mmalice1234567890123456789", "u-bob": "mmbob123456789012345678901"}
	upstream := &fakeMattermost{}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		signedInAsAlice(deps)
		store := linkedStore(mm)
		deps.Store = store
		deps.VerifyAuthChallengeUser = NewMattermostWSChallengeUserVerifier(wsUpstream, NewMMCredsCache(nil), store,
			mmUsersMeClient(map[string]string{"alice-pat": mm["u-alice"], "bob-pat": mm["u-bob"]}, nil))
	})
	for _, token := range []string{"revoked-pat", "bob-pat"} {
		client := dialWS(t, proxy, wsHeaders("alice-oidc"))
		sendText(t, client, challengeFrame(token))
		wantClose(t, client, wsClosePolicyViolation, "unauthorized")
	}
	client := dialWS(t, proxy, wsHeaders("alice-oidc"))
	sendText(t, client, challengeFrame("alice-pat"))
	wantText(t, client, wsHello)
	_ = client.WriteClose(1000, "done")
	wantRelayed(t, proxy, upstream, challengeFrame("alice-pat"))
}

func TestMattermostWSChecksTheFirstChallengeBeforeDialingUpstream(t *testing.T) {
	upstream := &fakeMattermost{}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		deps.VerifyAuthChallenge = func(_ context.Context, token string) error {
			if token == "valid-mm-pat" {
				return nil
			}
			return errors.New("revoked or unknown token")
		}
	})
	rejected := dialWS(t, proxy, wsHeaders(""))
	sendText(t, rejected, challengeFrame("revoked-pat"))
	wantClose(t, rejected, wsClosePolicyViolation, "unauthorized")
	upstream.wantDials(t, 0)

	// The proxy has verified only the challenge, so the browser's own credentials must not reach Mattermost.
	headers := wsHeaders("bob-mismatched-header-pat")
	headers.Set("Cookie", "MMAUTHTOKEN=bob-mismatched-cookie-pat")
	client := dialWS(t, proxy, headers)
	sendText(t, client, challengeFrame("valid-mm-pat"))
	wantText(t, client, wsHello)
	upstream.wantDials(t, 1)
	_ = client.WriteClose(1000, "done")
	wantRelayed(t, proxy, upstream, challengeFrame("valid-mm-pat"))
	if auth, cookie := upstream.headers.Get("Authorization"), upstream.headers.Get("Cookie"); auth != "" || cookie != "" {
		t.Fatalf("unverified credentials reached upstream: auth=%q cookie=%q", auth, cookie)
	}
}

func TestParseStrictMattermostClientFrame(t *testing.T) {
	const challenge = `{"action":"authentication_challenge","data":`
	for _, tc := range []struct {
		name, frame string
		binary      bool
		token       string
		isChallenge bool
		refused     bool
	}{
		{name: "challenge", frame: challenge + `{"token":"alice-pat"}}`, token: "alice-pat", isChallenge: true},
		{name: "challenge with other fields", frame: `{"seq":1,"data":{"v":{"a":[1]},"token":"alice-pat"},"action":"authentication_challenge"}`, token: "alice-pat", isChallenge: true},
		{name: "padded challenge action in another case", frame: `{"action":" Authentication_Challenge ","data":{"token":"alice-pat"}}`, token: "alice-pat", isChallenge: true},
		{name: "ping", frame: `{"seq":2,"action":"ping"}`},
		{name: "nested data on another action", frame: `{"seq":3,"action":"user_typing","data":{"channel_id":"ch-1","parent_id":""}}`},
		{name: "no action", frame: `{}`},
		{name: "surrounding whitespace", frame: " {\"action\":\"ping\"}\n"},

		{name: "binary", frame: `{"action":"ping"}`, binary: true, refused: true},
		{name: "empty", frame: "", refused: true},
		{name: "only whitespace", frame: " \n\t", refused: true},
		{name: "array", frame: `[{"action":"ping"}]`, refused: true},
		{name: "string", frame: `"ping"`, refused: true},
		{name: "null", frame: `null`, refused: true},
		{name: "unterminated object", frame: `{"action":"ping"`, refused: true},
		{name: "trailing bytes", frame: challenge + `{"token":"victim-pat"}}` + "\ngarbage", refused: true},
		{name: "second object", frame: `{"action":"ping"}` + challenge + `{"token":"victim-pat"}}`, refused: true},
		{name: "action is not a string", frame: `{"action":1}`, refused: true},
		{name: "action in another case", frame: `{"Action":"ping"}`, refused: true},
		{name: "action twice in different cases", frame: `{"action":"ping","Action":"authentication_challenge","data":{"token":"victim-pat"}}`, refused: true},
		{name: "action twice", frame: `{"action":"ping","action":"authentication_challenge","data":{"token":"victim-pat"}}`, refused: true},
		{name: "data in another case", frame: `{"action":"authentication_challenge","Data":{"token":"alice-pat"}}`, refused: true},

		{name: "challenge without data", frame: `{"action":"authentication_challenge"}`, isChallenge: true, refused: true},
		{name: "challenge with null data", frame: challenge + `null}`, isChallenge: true, refused: true},
		{name: "challenge with array data", frame: challenge + `["alice-pat"]}`, isChallenge: true, refused: true},
		{name: "challenge without a token", frame: challenge + `{"other":"alice-pat"}}`, isChallenge: true, refused: true},
		{name: "token in another case", frame: challenge + `{"Token":"alice-pat"}}`, isChallenge: true, refused: true},
		{name: "token twice in different cases", frame: challenge + `{"token":"suspended-pat","Token":"alice-pat"}}`, isChallenge: true, refused: true},
		{name: "token twice", frame: challenge + `{"token":"suspended-pat","token":"alice-pat"}}`, isChallenge: true, refused: true},
		{name: "token is not a string", frame: challenge + `{"token":1}}`, isChallenge: true, refused: true},
		{name: "empty token", frame: challenge + `{"token":""}}`, isChallenge: true, refused: true},
		{name: "padded token", frame: challenge + `{"token":" alice-pat "}}`, isChallenge: true, refused: true},
		{name: "control character in the token", frame: challenge + `{"token":"alice\u0000pat"}}`, isChallenge: true, refused: true},
		{name: "delete character in the token", frame: challenge + `{"token":"alice\u007fpat"}}`, isChallenge: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := ws.OpText
			if tc.binary {
				op = ws.OpBinary
			}
			token, isChallenge, err := parseStrictMattermostClientFrame(op, []byte(tc.frame))
			if token != tc.token || isChallenge != tc.isChallenge || (err != nil) != tc.refused {
				t.Fatalf("parsed (%q, %v, %v), want (%q, %v, refused=%v)", token, isChallenge, err, tc.token, tc.isChallenge, tc.refused)
			}
		})
	}
}

// The parser's cases are above; here both readers of browser frames must use it and stop what it refuses.
func TestMattermostWSNeverRelaysARefusedFrame(t *testing.T) {
	// Mattermost also accepts MessagePack: {"action":"authentication_challenge","data":{"token":"bob-pat"}}.
	msgpack := "\x82\xa6action\xb8authentication_challenge\xa4data\x81\xa5token\xa7bob-pat"
	frames := map[string]string{
		"binary":           msgpack,
		"trailing bytes":   challengeFrame("alice-pat") + "\ngarbage",
		"ambiguous token":  `{"action":"authentication_challenge","data":{"token":"suspended-pat","token":"alice-pat"}}`,
		"misspelled token": `{"action":"authentication_challenge","data":{"Token":"alice-pat"}}`,
	}
	for _, tc := range []struct {
		name, bearer, reason string
		dials                int
	}{
		{"signed in at the upgrade", "alice-oidc", "invalid_frame", 1},
		{"first frame before sign-in", "", "authentication_required", 0},
	} {
		for kind, frame := range frames {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				upstream := &fakeMattermost{}
				proxy := newWSProxy(t, upstream, signedInAsAlice)
				client := dialWS(t, proxy, wsHeaders(tc.bearer))
				write := client.WriteText
				if kind == "binary" {
					write = client.WriteBinary
				}
				if err := write([]byte(frame)); err != nil {
					t.Fatal(err)
				}
				wantClose(t, client, wsClosePolicyViolation, tc.reason)
				wantRelayed(t, proxy, upstream)
				upstream.wantDials(t, tc.dials)
			})
		}
	}
	t.Run("first frame is not a challenge", func(t *testing.T) {
		upstream := &fakeMattermost{}
		proxy := newWSProxy(t, upstream, signedInAsAlice)
		client := dialWS(t, proxy, wsHeaders(""))
		sendText(t, client, `{"seq":1,"action":"ping"}`)
		wantClose(t, client, wsClosePolicyViolation, "authentication_required")
		upstream.wantDials(t, 0)
	})
	t.Run("accepted frames still pass", func(t *testing.T) {
		upstream := &fakeMattermost{}
		proxy := newWSProxy(t, upstream, signedInAsAlice)
		client := dialWS(t, proxy, wsHeaders("alice-oidc"))
		frames := []string{`{"seq":2,"action":"ping"}`, `{"seq":3,"action":"user_typing","data":{"channel_id":"ch-1","parent_id":""}}`}
		for _, frame := range frames {
			sendText(t, client, frame)
			wantText(t, client, wsHello)
		}
		_ = client.WriteClose(1000, "done")
		wantRelayed(t, proxy, upstream, frames...)
	})
}

func TestMattermostWSTimeoutDuringTheFirstChallengeDoesNotDialUpstream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		verify := newGate(t)
		upstream := &fakeMattermost{}
		proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
			deps.PreAuthDeadline = 40 * time.Millisecond
			deps.VerifyAuthChallenge = func(context.Context, string) error {
				verify.hold()
				return nil
			}
		})
		client := dialWS(t, proxy, wsHeaders(""))
		sendText(t, client, challengeFrame("slow-valid-pat"))
		verify.wait(t)
		wantClose(t, client, wsClosePolicyViolation, "auth_timeout")
		verify.open()
		waitProxyClose(t, proxy)
		upstream.wantDials(t, 0)
	})
}

func TestMattermostWSCachedChallengeRevalidatesTokenLivenessAndAssociation(t *testing.T) {
	const mm1, mm2, mm3 = "mmalice1000000000000000001", "mmalice2000000000000000002", "mmalice3000000000000000003"
	revoked := map[string]bool{}
	store := linkedStore(map[string]string{"u-alice": mm1})
	store.users["u-bob"] = &platformstate.PlatformUserRecord{UID: "u-bob"}
	link := func(uid, mmUserID string) { store.users[uid].MattermostUserID = &mmUserID }
	cache := NewMMCredsCache(nil)
	verifyUser := NewMattermostWSChallengeUserVerifier(wsUpstream, cache, store,
		mmUsersMeClient(map[string]string{"alice-pat-1": mm1, "alice-pat-2": mm2}, func(token string) bool { return revoked[token] }))
	upstream := &fakeMattermost{}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		signedInAsAlice(deps)
		deps.Store, deps.VerifyAuthChallengeUser = store, verifyUser
	})
	warm := func(mmUserID string) {
		t.Helper()
		link("u-alice", mmUserID)
		if uid, err := verifyUser(t.Context(), "alice-pat-2"); err != nil || uid != "u-alice" {
			t.Fatalf("verify = (%q, %v), want u-alice", uid, err)
		}
		wantCached(t, cache, "u-alice", "alice-pat-2", mmUserID)
	}

	first := dialWS(t, proxy, wsHeaders(""))
	sendText(t, first, challengeFrame("alice-pat-1"))
	wantText(t, first, wsHello)
	_ = first.WriteClose(1000, "done")
	wantCached(t, cache, "u-alice", "alice-pat-1", mm1)
	upstream.wantDials(t, 1)

	// Mattermost revokes the token while the platform account stays active.
	revoked["alice-pat-1"] = true
	second := dialWS(t, proxy, wsHeaders(""))
	sendText(t, second, challengeFrame("alice-pat-1"))
	wantClose(t, second, wsClosePolicyViolation, "unauthorized")
	upstream.wantDials(t, 1)
	wantTokenNotCached(t, cache, "alice-pat-1")

	// The cached Mattermost account no longer belongs to any platform account.
	warm(mm2)
	link("u-alice", mm3)
	if uid, err := verifyUser(t.Context(), "alice-pat-2"); err == nil {
		t.Fatalf("reassigned Mattermost account still verifies %q", uid)
	}
	wantTokenNotCached(t, cache, "alice-pat-2")

	// It now belongs to Bob, so it must not pass on Alice's connection.
	warm(mm2)
	link("u-alice", mm3)
	link("u-bob", mm2)
	third := dialWS(t, proxy, wsHeaders("alice-oidc"))
	sendText(t, third, challengeFrame("alice-pat-2"))
	wantClose(t, third, wsClosePolicyViolation, "unauthorized")
	wantRelayed(t, proxy, upstream, challengeFrame("alice-pat-1"))
}

func TestMattermostWSPreservesExactWhitespaceUIDs(t *testing.T) {
	const plain, spaced = "user-1", " user-1 "
	mm := map[string]string{plain: "mmplain1000000000000000001", spaced: "mmspaced000000000000000002"}
	tokens := map[string]string{plain: "tok-plain", spaced: "tok-spaced"}
	store, cache := linkedStore(mm), NewMMCredsCache(nil)
	verifyUser := NewMattermostWSChallengeUserVerifier(wsUpstream, cache, store, mmUsersMeClient(map[string]string{"tok-plain": mm[plain], "tok-spaced": mm[spaced]}, nil))
	// The second pass answers from the cache.
	for range 2 {
		for uid, token := range tokens {
			if got, err := verifyUser(t.Context(), token); err != nil || got != uid {
				t.Fatalf("verify(%s) = (%q, %v), want %q", token, got, err, uid)
			}
		}
	}
	for uid, token := range tokens {
		wantCached(t, cache, uid, token, mm[uid])
	}

	upstream := &fakeMattermost{}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		deps.Store, deps.VerifyAuthChallengeUser = store, verifyUser
		deps.VerifyToken = verifyTokens(map[string]string{"oidc-plain": plain, "oidc-spaced": spaced})
	})
	for bearer, token := range map[string]string{"oidc-plain": "tok-spaced", "oidc-spaced": "tok-plain"} {
		client := dialWS(t, proxy, wsHeaders(bearer))
		sendText(t, client, challengeFrame(token))
		wantClose(t, client, wsClosePolicyViolation, "unauthorized")
	}
	client := dialWS(t, proxy, wsHeaders("oidc-spaced"))
	sendText(t, client, challengeFrame("tok-spaced"))
	wantText(t, client, wsHello)
	_ = client.WriteClose(1000, "done")
	wantRelayed(t, proxy, upstream, challengeFrame("tok-spaced"))
}

func TestMattermostWSRejectedChallengeDoesNotMutateOtherUsersCache(t *testing.T) {
	mm := map[string]string{"u-alice": "mmalice1000000000000000001", "u-bob": "mmbob000000000000000000002"}
	store, cache := linkedStore(mm), NewMMCredsCache(nil)
	cache.Set("u-bob", "bob-cached-pat", mm["u-bob"])
	rejectSecond := false
	upstream := &fakeMattermost{}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		signedInAsAlice(deps)
		deps.Store = store
		deps.VerifyAuthChallengeUser = NewMattermostWSChallengeUserVerifier(wsUpstream, cache, store,
			mmUsersMeClient(map[string]string{"alice-uncached-pat": mm["u-alice"], "bob-uncached-pat": mm["u-bob"]}, nil))
		deps.VerifyAuthChallenge = func(context.Context, string) error {
			if rejectSecond {
				return errors.New("second verifier refused")
			}
			return nil
		}
	})

	crossUser := dialWS(t, proxy, wsHeaders("alice-oidc"))
	sendText(t, crossUser, challengeFrame("bob-uncached-pat"))
	wantClose(t, crossUser, wsClosePolicyViolation, "unauthorized")
	wantCached(t, cache, "u-bob", "bob-cached-pat", mm["u-bob"])
	wantTokenNotCached(t, cache, "bob-uncached-pat")

	rejectSecond = true
	refused := dialWS(t, proxy, wsHeaders("alice-oidc"))
	sendText(t, refused, challengeFrame("alice-uncached-pat"))
	wantClose(t, refused, wsClosePolicyViolation, "unauthorized")
	wantNotCached(t, cache, "u-alice")
	wantRelayed(t, proxy, upstream)
}

func TestMattermostWSCacheHitHonoursAnInvalidationDuringTheSecondVerifier(t *testing.T) {
	mm := map[string]string{"u-alice": "mmalice1000000000000000001"}
	store, cache, second := linkedStore(mm), NewMMCredsCache(nil), newGate(t)
	cache.Set("u-alice", "alice-cached-pat", mm["u-alice"])
	upstream := &fakeMattermost{}
	proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
		deps.VerifyAuthChallengeUser = NewMattermostWSChallengeUserVerifier(wsUpstream, cache, store, mmUsersMeClient(map[string]string{"alice-cached-pat": mm["u-alice"]}, nil))
		deps.VerifyAuthChallenge = func(context.Context, string) error {
			second.hold()
			return nil
		}
	})
	client := dialWS(t, proxy, wsHeaders(""))
	sendText(t, client, challengeFrame("alice-cached-pat"))
	second.wait(t)
	cache.Invalidate("u-alice")
	second.open()
	wantClose(t, client, wsClosePolicyViolation, "unauthorized")
	waitProxyClose(t, proxy)
	upstream.wantDials(t, 0)
}

func TestMattermostWSChallengeVerifierBindsConnectionIdentity(t *testing.T) {
	mm := map[string]string{"u-alice": "mmalice1000000000000000001", "u-bob": "mmbob000000000000000000002"}
	cache := NewMMCredsCache(nil)
	for name, verifier := range map[string]func(context.Context, string) error{
		"platform verifier":  NewMattermostWSChallengeVerifier(wsUpstream, cache, linkedStore(mm), mmUsersMeClient(map[string]string{"alice-pat": mm["u-alice"], "bob-pat": mm["u-bob"]}, nil)),
		"yes-or-no verifier": func(context.Context, string) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			upstream := &fakeMattermost{}
			proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) { deps.VerifyAuthChallenge = verifier })
			client := dialWS(t, proxy, wsHeaders(""))
			sendText(t, client, challengeFrame("alice-pat"))
			wantText(t, client, wsHello)
			sendText(t, client, challengeFrame("bob-pat"))
			wantClose(t, client, wsClosePolicyViolation, "unauthorized")
			wantRelayed(t, proxy, upstream, challengeFrame("alice-pat"))
			wantNotCached(t, cache, "u-bob")
		})
	}
}

type hookChallengeStore struct {
	getUser func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	findMM  func(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
}

func (s *hookChallengeStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	if s.getUser == nil {
		return nil, nil
	}
	return s.getUser(ctx, uid)
}

func (s *hookChallengeStore) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return s.findMM(ctx, mmUserID)
}

// gate holds one caller in the middle of a step until the test opens it.
type gate struct {
	reached, release chan struct{}
	once             sync.Once
}

func newGate(t *testing.T) *gate {
	g := &gate{reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *gate) hold()             { close(g.reached); <-g.release }
func (g *gate) open()             { g.once.Do(func() { close(g.release) }) }
func (g *gate) wait(t *testing.T) { t.Helper(); waitChan(t, g.reached, "the held step") }

func wantCached(t *testing.T, cache *MMCredsCache, uid, token, mmUserID string) {
	t.Helper()
	if gotToken, gotMM, ok := cache.Get(uid); !ok || gotToken != token || gotMM != mmUserID {
		t.Fatalf("cached for %q = (%q, %q, %v), want (%q, %q)", uid, gotToken, gotMM, ok, token, mmUserID)
	}
	if gotUID, gotMM, ok := cache.LookupByToken(token); !ok || gotUID != uid || gotMM != mmUserID {
		t.Fatalf("cached for token %q = (%q, %q, %v), want (%q, %q)", token, gotUID, gotMM, ok, uid, mmUserID)
	}
}

func wantNotCached(t *testing.T, cache *MMCredsCache, uid string) {
	t.Helper()
	if token, _, ok := cache.Get(uid); ok {
		t.Fatalf("token %q is cached for %q", token, uid)
	}
}

func wantTokenNotCached(t *testing.T, cache *MMCredsCache, token string) {
	t.Helper()
	if uid, _, ok := cache.LookupByToken(token); ok {
		t.Fatalf("token %q is cached for %q", token, uid)
	}
}

type wsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f wsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func mmUsersMeClient(tokens map[string]string, isRevoked func(string) bool) *http.Client {
	return &http.Client{
		Transport: wsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.URL.Path == "/api/v4/users/me" {
				tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				if id, ok := tokens[tok]; ok && (isRevoked == nil || !isRevoked(tok)) {
					rec.Header().Set("Content-Type", "application/json")
					_, _ = rec.WriteString(`{"id":"` + id + `","delete_at":0}`)
					return rec.Result(), nil
				}
			}
			rec.WriteHeader(http.StatusUnauthorized)
			return rec.Result(), nil
		}),
	}
}

func TestNewMattermostWSChallengeVerifier(t *testing.T) {
	store := linkedStore(map[string]string{"u-active": "mmuser12345678901234567890"})
	cache := NewMMCredsCache(nil)
	verify := NewMattermostWSChallengeVerifier(wsUpstream, cache, store, mmUsersMeClient(map[string]string{"valid-pat": "mmuser12345678901234567890"}, nil))
	if err := verify(t.Context(), "bad-pat"); err == nil {
		t.Fatal("unknown token accepted")
	}
	if err := verify(t.Context(), "valid-pat"); err != nil {
		t.Fatal(err)
	}
	wantCached(t, cache, "u-active", "valid-pat", "mmuser12345678901234567890")

	store.users["u-active"].AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"}
	if err := verify(t.Context(), "valid-pat"); err == nil {
		t.Fatal("suspended user accepted from the cache")
	}
	wantTokenNotCached(t, cache, "valid-pat")
}

// Each subtest holds a check at one step, changes the cache or the token, and lets the check finish.
func TestMattermostWSChallengeCacheRaces(t *testing.T) {
	const mm1, mm2 = "mmuser10000000000000000001", "mmuser20000000000000000002"
	start := func(t *testing.T, cache *MMCredsCache, store MattermostChallengeStore, client *http.Client, token string) (func(string) error, <-chan error) {
		verifyUser := NewMattermostWSChallengeUserVerifier(wsUpstream, cache, store, client)
		verify := func(token string) error { _, err := verifyUser(t.Context(), token); return err }
		done := make(chan error, 1)
		go func() { done <- verify(token) }()
		return verify, done
	}
	find := func(user *platformstate.PlatformUserRecord, held *gate) func(context.Context, string) (*platformstate.PlatformUserRecord, error) {
		return func(context.Context, string) (*platformstate.PlatformUserRecord, error) {
			if held != nil {
				held.hold()
			}
			return user, nil
		}
	}
	tokens := mmUsersMeClient(map[string]string{"tok-1": mm1, "tok-2": mm2}, nil)

	t.Run("a stale user lookup keeps a newer token", func(t *testing.T) {
		cache, lookup := NewMMCredsCache(nil), newGate(t)
		cache.Set("u-alice", "tok-1", mm1)
		store := &hookChallengeStore{
			getUser: find(linkedUser("u-alice", mm2), lookup),
			findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
				if mmUserID == mm2 {
					return linkedUser("u-alice", mm2), nil
				}
				return nil, nil
			},
		}
		_, done := start(t, cache, store, tokens, "tok-1")
		lookup.wait(t)
		cache.Set("u-alice", "tok-2", mm2)
		lookup.open()
		if err := <-done; err == nil {
			t.Fatal("stale token verified")
		}
		wantCached(t, cache, "u-alice", "tok-2", mm2)
	})

	t.Run("an invalidation during the account lookup wins", func(t *testing.T) {
		cache, lookup := NewMMCredsCache(nil), newGate(t)
		_, done := start(t, cache, &hookChallengeStore{findMM: find(linkedUser("u-alice", mm1), lookup)}, tokens, "tok-1")
		lookup.wait(t)
		cache.Delete("u-alice")
		lookup.open()
		if err := <-done; err == nil {
			t.Fatal("verified after its account was invalidated")
		}
		wantNotCached(t, cache, "u-alice")
		wantTokenNotCached(t, cache, "tok-1")
	})

	t.Run("a revocation seen by another check wins", func(t *testing.T) {
		cache, lookup := NewMMCredsCache(nil), newGate(t)
		revoked := make(chan struct{})
		client := mmUsersMeClient(map[string]string{"tok-1": mm1}, func(string) bool {
			select {
			case <-revoked:
				return true
			default:
				return false
			}
		})
		verify, done := start(t, cache, &hookChallengeStore{findMM: find(linkedUser("u-alice", mm1), lookup)}, client, "tok-1")
		lookup.wait(t)
		cache.Set("u-alice", "tok-1", mm1)
		close(revoked)
		if err := verify("tok-1"); err == nil {
			t.Fatal("revoked token verified")
		}
		wantNotCached(t, cache, "u-alice")
		lookup.open()
		if err := <-done; err == nil {
			t.Fatal("held check verified a token revoked meanwhile")
		}
		wantNotCached(t, cache, "u-alice")
	})

	for name, warm := range map[string]bool{"an invalidation during the Mattermost lookup wins on a miss": false, "an invalidation during the Mattermost lookup wins on a hit": true} {
		t.Run(name, func(t *testing.T) {
			cache, lookup := NewMMCredsCache(nil), newGate(t)
			if warm {
				cache.Set("u-alice", "tok-1", mm1)
			}
			client := &http.Client{Transport: wsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				lookup.hold()
				return tokens.Transport.RoundTrip(r)
			})}
			alice := linkedUser("u-alice", mm1)
			_, done := start(t, cache, &hookChallengeStore{getUser: find(alice, nil), findMM: find(alice, nil)}, client, "tok-1")
			lookup.wait(t)
			cache.Delete("u-alice")
			if warm {
				// A later fill must not hide the invalidation from the check already under way.
				cache.Set("u-alice", "tok-1", mm1)
			}
			lookup.open()
			if err := <-done; err == nil {
				t.Fatal("verified after its account was invalidated")
			}
			if !warm {
				wantNotCached(t, cache, "u-alice")
			}
		})
	}

	t.Run("an invalidation during the repair of a changed account wins", func(t *testing.T) {
		cache, lookup := NewMMCredsCache(nil), newGate(t)
		cache.Set("u-alice", "tok-2", mm1)
		alice := linkedUser("u-alice", mm2)
		_, done := start(t, cache, &hookChallengeStore{getUser: find(alice, nil), findMM: find(alice, lookup)}, tokens, "tok-2")
		lookup.wait(t)
		cache.Invalidate("u-alice")
		lookup.open()
		if err := <-done; err == nil {
			t.Fatal("verified after its account was invalidated")
		}
		wantNotCached(t, cache, "u-alice")
	})

	t.Run("a revocation on an empty cache stops only its own token", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		lookups := map[string]*gate{mm1: newGate(t), mm2: newGate(t)}
		revoked := make(chan struct{})
		client := mmUsersMeClient(map[string]string{"tok-1": mm1, "tok-2": mm2}, func(token string) bool {
			select {
			case <-revoked:
				return token == "tok-1"
			default:
				return false
			}
		})
		store := &hookChallengeStore{findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
			lookups[mmUserID].hold()
			return linkedUser(map[string]string{mm1: "u-alice", mm2: "u-bob"}[mmUserID], mmUserID), nil
		}}
		verify, first := start(t, cache, store, client, "tok-1")
		_, second := start(t, cache, store, client, "tok-2")
		lookups[mm1].wait(t)
		lookups[mm2].wait(t)
		close(revoked)
		if err := verify("tok-1"); err == nil {
			t.Fatal("revoked token verified")
		}
		lookups[mm1].open()
		lookups[mm2].open()
		if err := <-first; err == nil {
			t.Fatal("held check verified a token revoked meanwhile")
		}
		wantNotCached(t, cache, "u-alice")
		if err := <-second; err != nil {
			t.Fatal("unrelated token refused:", err)
		}
		wantCached(t, cache, "u-bob", "tok-2", mm2)
	})
}

func TestMattermostWSChallengeEvictsCredentialsOfAnUnusableAccount(t *testing.T) {
	const mm1, mm2 = "mmuser10000000000000000001", "mmuser20000000000000000002"
	suspended := linkedUser("u-alice", mm1)
	suspended.AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"}
	for name, user := range map[string]*platformstate.PlatformUserRecord{"suspended": suspended, "linked to another Mattermost account": linkedUser("u-alice", mm2)} {
		t.Run(name, func(t *testing.T) {
			cache := NewMMCredsCache(nil)
			cache.Set("u-alice", "tok-cached-old", mm1)
			before := cache.InvalidationSeq()
			store := &hookChallengeStore{findMM: func(context.Context, string) (*platformstate.PlatformUserRecord, error) { return user, nil }}
			verifyUser := NewMattermostWSChallengeUserVerifier(wsUpstream, cache, store, mmUsersMeClient(map[string]string{"tok-1": mm1}, nil))
			if _, err := verifyUser(t.Context(), "tok-1"); err == nil {
				t.Fatal("unusable account verified")
			}
			wantNotCached(t, cache, "u-alice")
			if !cache.IsInvalidatedSince("u-alice", before) {
				t.Fatal("the refusal did not record an invalidation")
			}
		})
	}
}

func TestMattermostWSChallengeRepairsAChangedMattermostAccount(t *testing.T) {
	const oldMM, newMM = "mmaliceold0000000000000001", "mmalicenew0000000000000002"
	cache := NewMMCredsCache(nil)
	cache.Set("u-alice", "alice-pat", oldMM)
	before := cache.InvalidationSeq()
	verifyUser := NewMattermostWSChallengeUserVerifier(wsUpstream, cache, linkedStore(map[string]string{"u-alice": newMM}), mmUsersMeClient(map[string]string{"alice-pat": newMM}, nil))
	if uid, err := verifyUser(t.Context(), "alice-pat"); err != nil || uid != "u-alice" {
		t.Fatalf("first attempt = (%q, %v), want u-alice", uid, err)
	}
	wantCached(t, cache, "u-alice", "alice-pat", newMM)
	if cache.SetIfUnchanged("u-alice", "alice-pat", oldMM, before) {
		t.Fatal("a reader from before the repair restored the old account")
	}
}

func TestMMCredsCacheRemembersInvalidationsPastItsSize(t *testing.T) {
	cache := NewMMCredsCache(nil)
	before := cache.InvalidationSeq()
	cache.Delete("u-target")
	for i := range mmCredsCacheMax + 16 {
		cache.Delete("u-other-" + time.Duration(i).String())
	}
	if cache.SetIfUnchanged("u-target", "tok-1", "mm-1", before) {
		t.Fatal("a stale fill passed once its user's invalidation was dropped")
	}
	wantNotCached(t, cache, "u-target")

	cache = NewMMCredsCache(nil)
	before = cache.InvalidationSeq()
	cache.InvalidateToken("tok-target")
	for i := range mmCredsCacheMax + 16 {
		cache.InvalidateToken("tok-other-" + time.Duration(i).String())
	}
	if cache.SetIfUnchanged("u-alice", "tok-target", "mm-1", before) || !cache.IsTokenInvalidatedSince("tok-target", before) {
		t.Fatal("a stale fill passed once its token's invalidation was dropped")
	}
}
