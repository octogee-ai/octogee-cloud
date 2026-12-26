package publicroutes

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

type recordedWSFrame struct {
	op   byte
	data []byte
}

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
	return pipeDialHandlerWithRemoteAddr(t, handler, "")
}

func pipeDialHandlerWithRemoteAddr(t *testing.T, handler http.Handler, remoteAddr string) func(context.Context, string, string) (net.Conn, error) {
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
			if remoteAddr != "" {
				req.RemoteAddr = remoteAddr
			}
			rec := &wsHijackRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				conn:             serverRaw,
				br:               br,
			}
			handler.ServeHTTP(rec, req)
			if !rec.hijacked {
				resp := rec.Result()
				_ = resp.Write(serverRaw)
				_ = serverRaw.Close()
			}
		}()
		return clientRaw, nil
	}
}

func dialWSHandler(t *testing.T, handler http.Handler, headers http.Header) (*ws.Conn, error) {
	return dialWSHandlerWithRemoteAddr(t, handler, "", headers)
}

func dialWSHandlerWithRemoteAddr(t *testing.T, handler http.Handler, remoteAddr string, headers http.Header) (*ws.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ws.Dial(ctx, "ws://api.local"+MattermostWSPath, ws.DialOptions{
		Headers: headers,
		Dial:    pipeDialHandlerWithRemoteAddr(t, handler, remoteAddr),
	})
}

func wsUpgradeResponseWithRemoteAddr(handler http.Handler, method, remoteAddr string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, MattermostWSPath, nil)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "YWFhYWFhYWFhYWFhYWFhYQ==")
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func wsUpgradeStatus(handler http.Handler, method string, headers http.Header) int {
	return wsUpgradeResponseWithRemoteAddr(handler, method, "", headers).Code
}

func waitProxyClose(t *testing.T, proxy *MattermostWSProxy) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		proxy.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy.Close() timed out waiting for active bridges to exit")
	}
}

func TestMattermostWSOriginValidation(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	env := map[string]string{
		"PUBLIC_APP_ORIGINS": "https://app.example.com, https://alt.example.com",
	}
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL: "http://mattermost.internal:8065",
		Getenv:        func(k string) string { return env[k] },
		DialContext:   pipeDialHandler(t, upstream),
	})
	t.Cleanup(proxy.Close)

	for _, tc := range []struct {
		name   string
		origin string
		want   int
	}{
		{"missing origin", "", http.StatusForbidden},
		{"disallowed origin", "https://evil.example.com", http.StatusForbidden},
		{"prefix-spoofed origin", "https://app.example.com.evil.com", http.StatusForbidden},
		{"localhost without local opt-in", "http://localhost:4322", http.StatusForbidden},
		{"http non-localhost", "http://app.example.com", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdr := http.Header{}
			if tc.origin != "" {
				hdr.Set("Origin", tc.origin)
			}
			if got := wsUpgradeStatus(proxy, http.MethodGet, hdr); got != tc.want {
				t.Fatalf("origin=%q status=%d, want %d", tc.origin, got, tc.want)
			}
		})
	}

	if got := wsUpgradeStatus(proxy, http.MethodPost, http.Header{"Origin": {"https://app.example.com"}}); got != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d, want %d", got, http.StatusMethodNotAllowed)
	}

	for _, okOrigin := range []string{"https://app.example.com", "https://alt.example.com"} {
		conn, err := dialWSHandler(t, proxy, http.Header{"Origin": {okOrigin}})
		if err != nil {
			t.Fatalf("expected origin %q to upgrade: %v", okOrigin, err)
		}
		_ = conn.WriteClose(1000, "done")
	}

	env["OCTOGEE_ALLOW_LOCAL_ORIGINS"] = "true"
	localProxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL: "http://mattermost.internal:8065",
		Getenv:        func(k string) string { return env[k] },
		DialContext:   pipeDialHandler(t, upstream),
	})
	t.Cleanup(localProxy.Close)

	conn, err := dialWSHandler(t, localProxy, http.Header{"Origin": {"http://localhost:4322"}})
	if err != nil {
		t.Fatalf("expected localhost origin to upgrade when OCTOGEE_ALLOW_LOCAL_ORIGINS=true: %v", err)
	}
	_ = conn.WriteClose(1000, "done")

	if got := wsUpgradeStatus(localProxy, http.MethodGet, http.Header{"Origin": {"http://localhost.evil.com:4322"}}); got != http.StatusForbidden {
		t.Fatalf("spoofed localhost origin status=%d, want 403", got)
	}
}

func TestMattermostWSMisconfiguredUpstreamReturns502(t *testing.T) {
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "",
		AllowedOrigins: []string{"https://app.example.com"},
	})
	t.Cleanup(proxy.Close)

	if got := wsUpgradeStatus(proxy, http.MethodGet, http.Header{"Origin": {"https://app.example.com"}}); got != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", got)
	}
}

func TestMattermostWSBidirectionalRelayAuthChallengeAndPingPong(t *testing.T) {
	var (
		mu             sync.Mutex
		upstreamOrigin string
		upstreamPath   string
		upstreamFrames []recordedWSFrame
	)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamOrigin = r.Header.Get("Origin")
		upstreamPath = r.URL.Path
		mu.Unlock()

		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()

		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			mu.Lock()
			upstreamFrames = append(upstreamFrames, recordedWSFrame{op: op, data: append([]byte(nil), data...)})
			mu.Unlock()

			text := string(data)
			switch {
			case op == ws.OpText && strings.Contains(text, `"authentication_challenge"`):
				_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":1}`))
				_ = conn.WriteText([]byte(`{"event":"hello","data":{"connection_id":"conn-1"}}`))
			case op == ws.OpText && strings.Contains(text, `"action":"ping"`):
				_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":2}`))
			case op == ws.OpBinary:
				_ = conn.WriteBinary(append([]byte("echo:"), data...))
			}
		}
	})

	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
	})
	t.Cleanup(proxy.Close)

	client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))

	ponged := make(chan struct{}, 1)
	client.SetOnPong(func() {
		select {
		case ponged <- struct{}{}:
		default:
		}
	})

	type clientRead struct {
		op   byte
		data []byte
		err  error
	}
	clientCh := make(chan clientRead, 16)
	go func() {
		defer close(clientCh)
		for {
			op, data, rerr := client.ReadMessage()
			clientCh <- clientRead{op: op, data: data, err: rerr}
			if rerr != nil {
				return
			}
		}
	}()
	nextClientFrame := func(label string) clientRead {
		t.Helper()
		select {
		case f, ok := <-clientCh:
			if !ok {
				t.Fatalf("%s: client channel closed early", label)
			}
			return f
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out", label)
			return clientRead{}
		}
	}

	challenge := `{"seq":1,"action":"authentication_challenge","data":{"token":"mmtok-secret"}}`
	if err := client.WriteText([]byte(challenge)); err != nil {
		t.Fatalf("write challenge: %v", err)
	}

	msg1 := nextClientFrame("msg1")
	if msg1.err != nil || msg1.op != ws.OpText || string(msg1.data) != `{"status":"OK","seq_reply":1}` {
		t.Fatalf("msg1=(%d,%q,%v)", msg1.op, msg1.data, msg1.err)
	}
	msg2 := nextClientFrame("msg2")
	if msg2.err != nil || msg2.op != ws.OpText || !strings.Contains(string(msg2.data), `"event":"hello"`) {
		t.Fatalf("msg2=(%d,%q,%v)", msg2.op, msg2.data, msg2.err)
	}

	if err := client.WritePing([]byte("keepalive")); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	select {
	case <-ponged:
	case <-time.After(2 * time.Second):
		t.Fatal("expected RFC 6455 Pong response")
	}

	if err := client.WriteText([]byte(`{"seq":2,"action":"ping"}`)); err != nil {
		t.Fatalf("write json ping: %v", err)
	}
	msg3 := nextClientFrame("msg3")
	if msg3.err != nil || msg3.op != ws.OpText || string(msg3.data) != `{"status":"OK","seq_reply":2}` {
		t.Fatalf("msg3=(%d,%q,%v)", msg3.op, msg3.data, msg3.err)
	}

	if err := client.WriteBinary([]byte{0x01, 0x02, 0x03}); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	binResp := nextClientFrame("binResp")
	if binResp.err != nil || binResp.op != ws.OpBinary || !bytes.Equal(binResp.data, []byte("echo:\x01\x02\x03")) {
		t.Fatalf("binResp=(%d,%x,%v)", binResp.op, binResp.data, binResp.err)
	}

	_ = client.WriteClose(1000, "done")

	mu.Lock()
	defer mu.Unlock()
	if upstreamPath != MattermostWSPath {
		t.Fatalf("upstream path=%q, want %q", upstreamPath, MattermostWSPath)
	}
	if upstreamOrigin != "" {
		t.Fatalf("upstream Origin=%q, want empty (origin validated at edge)", upstreamOrigin)
	}
	if len(upstreamFrames) != 3 || string(upstreamFrames[0].data) != challenge {
		t.Fatalf("unexpected upstream frames: %+v", upstreamFrames)
	}
}

func TestMattermostWSPropagatesDownstreamAndUpstreamClose(t *testing.T) {
	t.Run("downstream close propagates to upstream", func(t *testing.T) {
		upClosed := make(chan error, 1)
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			_, _, err = conn.ReadMessage()
			upClosed <- err
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:  "http://mattermost.internal:8065",
			AllowedOrigins: []string{"https://app.example.com"},
			DialContext:    pipeDialHandler(t, upstream),
		})

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if err := client.WriteClose(1000, "bye"); err != nil {
			t.Fatalf("WriteClose: %v", err)
		}

		select {
		case err := <-upClosed:
			var ce *ws.CloseError
			if !errors.As(err, &ce) || ce.Code != 1000 || ce.Reason != "bye" {
				t.Fatalf("upstream got err=%v, want CloseError(1000, bye)", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for upstream close")
		}

		waitProxyClose(t, proxy)
	})

	t.Run("upstream close propagates to downstream", func(t *testing.T) {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			_, _, err = conn.ReadMessage()
			if err == nil {
				_ = conn.WriteClose(1008, "invalid token")
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:  "http://mattermost.internal:8065",
			AllowedOrigins: []string{"https://app.example.com"},
			DialContext:    pipeDialHandler(t, upstream),
		})

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))

		if err := client.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"bad"}}`)); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, _, err = client.ReadMessage()
		var ce *ws.CloseError
		if !errors.As(err, &ce) || ce.Code != 1008 || ce.Reason != "invalid token" {
			t.Fatalf("client got err=%v, want CloseError(1008, invalid token)", err)
		}

		waitProxyClose(t, proxy)
	})
}

func TestMattermostWSUpstreamDialFailureClosesClientCleanly(t *testing.T) {
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		},
		UpstreamDialTimeout: 2 * time.Second,
	})

	client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))

	_, _, err = client.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1001 || ce.Reason != "upstream_dial_failed" {
		t.Fatalf("client got err=%v, want CloseError(1001, upstream_dial_failed)", err)
	}
	waitProxyClose(t, proxy)
}

func TestMattermostWSShutdownClosesConnectionsWithoutLeaks(t *testing.T) {
	upConnected := make(chan struct{})
	upClosed := make(chan error, 1)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		close(upConnected)
		_, _, err = conn.ReadMessage()
		upClosed <- err
	})

	shutdownCtx, cancelShutdown := context.WithCancel(context.Background())
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		ShutdownCtx:    shutdownCtx,
	})

	client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))

	select {
	case <-upConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upstream connection")
	}

	cancelShutdown()

	_, _, err = client.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1001 {
		t.Fatalf("client got err=%v, want CloseError(1001)", err)
	}

	select {
	case err := <-upClosed:
		var uce *ws.CloseError
		if !errors.As(err, &uce) || uce.Code != 1001 {
			var ne net.Error
			if !errors.As(err, &ne) && !errors.Is(err, net.ErrClosed) {
				t.Fatalf("upstream got unexpected err=%v, want CloseError(1001)", err)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upstream shutdown close")
	}

	waitProxyClose(t, proxy)

	if got := wsUpgradeStatus(proxy, http.MethodGet, http.Header{"Origin": {"https://app.example.com"}}); got != http.StatusServiceUnavailable {
		t.Fatalf("post-shutdown status=%d, want 503", got)
	}
}

func TestMattermostWSPerIPConnectionCapAndRelease(t *testing.T) {
	var upstreamDials atomic.Int32
	upConnected := make(chan struct{}, 10)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	baseDial := pipeDialHandler(t, upstream)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		MaxConnsPerIP:  2,
		MaxTotalConns:  10,
		UpgradeLimiter: middleware.NewRateLimiter(100, time.Minute, nil, nil),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
	})
	t.Cleanup(proxy.Close)

	trustedProxyAddr := "10.0.0.1:44321"
	ipAHeaders := http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"198.51.100.10, 10.0.0.2"},
	}

	c1, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, ipAHeaders)
	if err != nil {
		t.Fatalf("conn 1 failed: %v", err)
	}
	defer c1.Close()
	<-upConnected

	c2, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, ipAHeaders)
	if err != nil {
		t.Fatalf("conn 2 failed: %v", err)
	}
	defer c2.Close()
	<-upConnected

	// Third connection from the same client IP via trusted proxy must get 429 before dialing upstream.
	rec := wsUpgradeResponseWithRemoteAddr(proxy, http.MethodGet, trustedProxyAddr, ipAHeaders)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd conn from same IP status=%d, want 429", rec.Code)
	}
	// Spoofing XFF from an untrusted direct public RemoteAddr for the same IP must still map to 198.51.100.10 and get 429.
	spoofRec := wsUpgradeResponseWithRemoteAddr(proxy, http.MethodGet, "198.51.100.10:55555", http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"203.0.113.99"},
	})
	if spoofRec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed XFF from untrusted remote status=%d, want 429", spoofRec.Code)
	}
	if got := upstreamDials.Load(); got != 2 {
		t.Fatalf("upstreamDials=%d, want 2 (rejected upgrades must not dial upstream)", got)
	}

	// Different client IP must still be allowed.
	ipBHeaders := http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"203.0.113.5, 10.0.0.2"},
	}
	cB, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, ipBHeaders)
	if err != nil {
		t.Fatalf("conn from different IP failed: %v", err)
	}
	defer cB.Close()
	<-upConnected

	// Closing one connection for IP A must release its slot so a new connection succeeds.
	_ = c1.WriteClose(1000, "done")
	deadline := time.Now().Add(2 * time.Second)
	var c3 *ws.Conn
	for {
		c3, err = dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, ipAHeaders)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected IP A slot to release after close; last err=%v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer c3.Close()
	<-upConnected
}

func TestMattermostWSGlobalConnectionCapAndRelease(t *testing.T) {
	var upstreamDials atomic.Int32
	upConnected := make(chan struct{}, 10)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	baseDial := pipeDialHandler(t, upstream)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		MaxConnsPerIP:  5,
		MaxTotalConns:  2,
		UpgradeLimiter: middleware.NewRateLimiter(100, time.Minute, nil, nil),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
	})
	t.Cleanup(proxy.Close)

	trustedProxyAddr := "10.0.0.1:44321"
	c1, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"198.51.100.1, 10.0.0.2"},
	})
	if err != nil {
		t.Fatalf("conn 1 failed: %v", err)
	}
	defer c1.Close()
	<-upConnected

	c2, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"198.51.100.2, 10.0.0.2"},
	})
	if err != nil {
		t.Fatalf("conn 2 failed: %v", err)
	}
	defer c2.Close()
	<-upConnected

	// Third connection from a brand new IP must be rejected with 503 before dialing upstream.
	rec := wsUpgradeResponseWithRemoteAddr(proxy, http.MethodGet, trustedProxyAddr, http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"198.51.100.3, 10.0.0.2"},
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over global cap status=%d, want 503", rec.Code)
	}
	if got := upstreamDials.Load(); got != 2 {
		t.Fatalf("upstreamDials=%d, want 2 (rejected upgrades must not dial upstream)", got)
	}

	// Closing one connection frees global capacity.
	_ = c1.WriteClose(1000, "done")
	deadline := time.Now().Add(2 * time.Second)
	var c3 *ws.Conn
	for {
		c3, err = dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, http.Header{
			"Origin":          {"https://app.example.com"},
			"X-Forwarded-For": {"198.51.100.3, 10.0.0.2"},
		})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected global slot to release after close; last err=%v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer c3.Close()
	<-upConnected
}

func TestMattermostWSUpgradeRateLimit(t *testing.T) {
	var upstreamDials atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	baseDial := pipeDialHandler(t, upstream)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		MaxConnsPerIP:  10,
		MaxTotalConns:  20,
		UpgradeLimiter: middleware.NewRateLimiter(2, time.Minute, nil, nil, clock),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
	})
	t.Cleanup(proxy.Close)

	trustedProxyAddr := "10.0.0.1:44321"
	ipAHeaders := http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"198.51.100.20, 10.0.0.2"},
	}

	for i := 0; i < 2; i++ {
		c, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, ipAHeaders)
		if err != nil {
			t.Fatalf("upgrade %d failed: %v", i+1, err)
		}
		_ = c.WriteClose(1000, "done")
	}

	rec := wsUpgradeResponseWithRemoteAddr(proxy, http.MethodGet, trustedProxyAddr, ipAHeaders)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd upgrade status=%d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429 response")
	}
	if got := upstreamDials.Load(); got != 2 {
		t.Fatalf("upstreamDials=%d, want 2 (rate-limited upgrade must not dial upstream)", got)
	}

	// Different IP is unaffected.
	cOther, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, http.Header{
		"Origin":          {"https://app.example.com"},
		"X-Forwarded-For": {"198.51.100.21, 10.0.0.2"},
	})
	if err != nil {
		t.Fatalf("other IP upgrade failed: %v", err)
	}
	_ = cOther.WriteClose(1000, "done")

	// Advancing clock past window allows IP A again.
	clockMu.Lock()
	now = now.Add(61 * time.Second)
	clockMu.Unlock()

	cAfter, err := dialWSHandlerWithRemoteAddr(t, proxy, trustedProxyAddr, ipAHeaders)
	if err != nil {
		t.Fatalf("upgrade after window reset failed: %v", err)
	}
	_ = cAfter.WriteClose(1000, "done")
}

func TestMattermostWSAuthDeadlineAndPingPongLiveness(t *testing.T) {
	t.Run("unauthenticated idle client closed at initial auth deadline", func(t *testing.T) {
		upClosed := make(chan struct{}, 1)
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer func() {
				_ = conn.Close()
				upClosed <- struct{}{}
			}()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:      "http://mattermost.internal:8065",
			AllowedOrigins:     []string{"https://app.example.com"},
			InitialAuthTimeout: 100 * time.Millisecond,
			ReadIdleTimeout:    2 * time.Second,
			DialContext:        pipeDialHandler(t, upstream),
		})
		t.Cleanup(proxy.Close)

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

		_, _, err = client.ReadMessage()
		var ce *ws.CloseError
		if !errors.As(err, &ce) || ce.Code != 1008 {
			t.Fatalf("expected CloseError(1008) on unauthenticated timeout, got %v", err)
		}
		select {
		case <-upClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected upstream connection to close on auth timeout")
		}
	})

	t.Run("unauthenticated client sending dummy frames still closed at initial auth deadline", func(t *testing.T) {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:      "http://mattermost.internal:8065",
			AllowedOrigins:     []string{"https://app.example.com"},
			InitialAuthTimeout: 120 * time.Millisecond,
			ReadIdleTimeout:    2 * time.Second,
			DialContext:        pipeDialHandler(t, upstream),
		})
		t.Cleanup(proxy.Close)

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

		stopSend := make(chan struct{})
		go func() {
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopSend:
					return
				case <-ticker.C:
					if err := client.WriteText([]byte(`{"seq":1,"action":"ping"}`)); err != nil {
						return
					}
				}
			}
		}()
		defer close(stopSend)

		_, _, err = client.ReadMessage()
		var ce *ws.CloseError
		if !errors.As(err, &ce) || ce.Code != 1008 {
			t.Fatalf("expected CloseError(1008) when upstream never sends hello, got %v", err)
		}
	})

	t.Run("authenticated client stays alive via RFC 6455 ping/pong past read idle timeout", func(t *testing.T) {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				op, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if op == ws.OpText && strings.Contains(string(data), `"authentication_challenge"`) {
					_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":1}`))
					_ = conn.WriteText([]byte(`{"event":"hello","data":{"connection_id":"conn-live"}}`))
				} else if op == ws.OpText && strings.Contains(string(data), `"action":"ping"`) {
					_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":2}`))
				}
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:      "http://mattermost.internal:8065",
			AllowedOrigins:     []string{"https://app.example.com"},
			InitialAuthTimeout: 500 * time.Millisecond,
			ReadIdleTimeout:    160 * time.Millisecond,
			PingInterval:       45 * time.Millisecond,
			DialContext:        pipeDialHandler(t, upstream),
		})
		t.Cleanup(proxy.Close)

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer client.Close()

		type readRes struct {
			data string
			err  error
		}
		reads := make(chan readRes, 16)
		go func() {
			defer close(reads)
			for {
				_, data, rerr := client.ReadMessage()
				reads <- readRes{data: string(data), err: rerr}
				if rerr != nil {
					return
				}
			}
		}()

		if err := client.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"tok"}}`)); err != nil {
			t.Fatalf("write auth: %v", err)
		}
		// Read status OK and hello.
		for i := 0; i < 2; i++ {
			select {
			case r := <-reads:
				if r.err != nil {
					t.Fatalf("auth read %d failed: %v", i, r.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for auth frame %d", i)
			}
		}

		// Stay application-idle for > 2x ReadIdleTimeout while ws.Conn automatically answers OpPing with OpPong.
		time.Sleep(360 * time.Millisecond)

		if err := client.WriteText([]byte(`{"seq":2,"action":"ping"}`)); err != nil {
			t.Fatalf("write post-idle ping failed: %v", err)
		}
		select {
		case r := <-reads:
			if r.err != nil || r.data != `{"status":"OK","seq_reply":2}` {
				t.Fatalf("post-idle response=(%q, %v), want seq_reply:2", r.data, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for post-idle reply")
		}
		_ = client.WriteClose(1000, "done")
	})

	t.Run("authenticated client via MMAUTHTOKEN cookie stays alive without auth challenge", func(t *testing.T) {
		var (
			mu             sync.Mutex
			upstreamCookie string
		)
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			upstreamCookie = r.Header.Get("Cookie")
			mu.Unlock()
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			if c, err := r.Cookie("MMAUTHTOKEN"); err == nil && c.Value == "cookie-secret" {
				_ = conn.WriteText([]byte(`{"event":"hello","data":{"connection_id":"cookie-conn"}}`))
			}
			for {
				op, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if op == ws.OpText && strings.Contains(string(data), `"action":"ping"`) {
					_ = conn.WriteText([]byte(`{"status":"OK","seq_reply":1}`))
				}
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:      "http://mattermost.internal:8065",
			AllowedOrigins:     []string{"https://app.example.com"},
			InitialAuthTimeout: 150 * time.Millisecond,
			ReadIdleTimeout:    160 * time.Millisecond,
			PingInterval:       45 * time.Millisecond,
			DialContext:        pipeDialHandler(t, upstream),
		})
		t.Cleanup(proxy.Close)

		client, err := dialWSHandler(t, proxy, http.Header{
			"Origin": {"https://app.example.com"},
			"Cookie": {"MMAUTHTOKEN=cookie-secret; other=should-not-forward"},
		})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer client.Close()

		type readRes struct {
			data string
			err  error
		}
		reads := make(chan readRes, 16)
		go func() {
			defer close(reads)
			for {
				_, data, rerr := client.ReadMessage()
				reads <- readRes{data: string(data), err: rerr}
				if rerr != nil {
					return
				}
			}
		}()

		select {
		case r := <-reads:
			if r.err != nil || !strings.Contains(r.data, `"event":"hello"`) {
				t.Fatalf("expected hello frame, got (%q, %v)", r.data, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for cookie-authed hello")
		}

		// Stay alive past both InitialAuthTimeout and ReadIdleTimeout via ping/pong.
		time.Sleep(320 * time.Millisecond)

		if err := client.WriteText([]byte(`{"seq":1,"action":"ping"}`)); err != nil {
			t.Fatalf("write ping: %v", err)
		}
		select {
		case r := <-reads:
			if r.err != nil || r.data != `{"status":"OK","seq_reply":1}` {
				t.Fatalf("unexpected reply=(%q, %v)", r.data, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ping reply")
		}
		_ = client.WriteClose(1000, "done")

		mu.Lock()
		gotCookie := upstreamCookie
		mu.Unlock()
		if gotCookie != "MMAUTHTOKEN=cookie-secret" {
			t.Fatalf("upstream Cookie=%q, want %q", gotCookie, "MMAUTHTOKEN=cookie-secret")
		}
	})

	t.Run("dead authenticated client closed after read idle timeout", func(t *testing.T) {
		upClosed := make(chan struct{}, 1)
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer func() {
				_ = conn.Close()
				upClosed <- struct{}{}
			}()
			for {
				op, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if op == ws.OpText && strings.Contains(string(data), `"authentication_challenge"`) {
					_ = conn.WriteText([]byte(`{"event":"hello","data":{"connection_id":"dead-conn"}}`))
				}
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:      "http://mattermost.internal:8065",
			AllowedOrigins:     []string{"https://app.example.com"},
			InitialAuthTimeout: 500 * time.Millisecond,
			ReadIdleTimeout:    150 * time.Millisecond,
			PingInterval:       45 * time.Millisecond,
			DialContext:        pipeDialHandler(t, upstream),
		})
		t.Cleanup(proxy.Close)

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

		if err := client.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"tok"}}`)); err != nil {
			t.Fatalf("write auth: %v", err)
		}
		if _, data, err := client.ReadMessage(); err != nil || !strings.Contains(string(data), `"event":"hello"`) {
			t.Fatalf("expected hello, got (%q, %v)", data, err)
		}

		// Client now stops reading completely (never answers pings or sends frames).
		select {
		case <-upClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected dead authenticated client bridge to close after ReadIdleTimeout")
		}
		waitProxyClose(t, proxy)
	})
}
