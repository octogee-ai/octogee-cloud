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

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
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
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ws.Dial(ctx, "ws://api.local"+MattermostWSPath, ws.DialOptions{
		Headers: headers,
		Dial:    pipeDialHandler(t, handler),
	})
}

func wsUpgradeStatus(handler http.Handler, method string, headers http.Header) int {
	req := httptest.NewRequest(method, MattermostWSPath, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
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

func TestMattermostWSConnectionCapAndStalledPeerCloseNoDeadlock(t *testing.T) {
	t.Run("enforces MaxConnections with 503 and releases slot on close", func(t *testing.T) {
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
			MMInternalURL:  "http://mattermost.internal:8065",
			AllowedOrigins: []string{"https://app.example.com"},
			DialContext:    pipeDialHandler(t, upstream),
			MaxConnections: 1,
		})
		t.Cleanup(proxy.Close)

		c1, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial c1: %v", err)
		}
		if got := wsUpgradeStatus(proxy, http.MethodGet, http.Header{"Origin": {"https://app.example.com"}}); got != http.StatusServiceUnavailable {
			t.Fatalf("over-limit status=%d, want 503", got)
		}
		_ = c1.WriteClose(1000, "done")
		_ = c1.Close()

		// Wait briefly for the slot to be released and verify a new client succeeds.
		deadline := time.Now().Add(2 * time.Second)
		for {
			c2, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
			if err == nil {
				_ = c2.WriteClose(1000, "done")
				_ = c2.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected connection slot to be freed after close: %v", err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	t.Run("shutdown does not deadlock when client stops reading", func(t *testing.T) {
		writing := make(chan struct{})
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			// Push frames continuously into the unbuffered net.Pipe so browser write blocks.
			close(writing)
			for i := 0; i < 16; i++ {
				if err := conn.WriteText([]byte(strings.Repeat("x", 4096))); err != nil {
					return
				}
			}
		})
		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:   "http://mattermost.internal:8065",
			AllowedOrigins:  []string{"https://app.example.com"},
			DialContext:     pipeDialHandler(t, upstream),
			PingInterval:    50 * time.Millisecond,
			ReadIdleTimeout: 250 * time.Millisecond,
		})
		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		<-writing
		time.Sleep(30 * time.Millisecond)

		// Must complete promptly without deadlocking on stalled browser writeMu.
		waitProxyClose(t, proxy)
	})

	t.Run("clamps pingInterval below readIdleTimeout so quiet responsive peer stays connected", func(t *testing.T) {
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
				if op == ws.OpText {
					_ = conn.WriteText(append([]byte("pong-ok:"), data...))
				}
			}
		})

		// Omit PingInterval (defaults to 30s) while setting a short ReadIdleTimeout (120ms):
		// proxy must clamp pingInterval < readIdleTimeout so keepalive pings fire in time.
		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:   "http://mattermost.internal:8065",
			AllowedOrigins:  []string{"https://app.example.com"},
			DialContext:     pipeDialHandler(t, upstream),
			ReadIdleTimeout: 120 * time.Millisecond,
		})
		t.Cleanup(proxy.Close)

		if proxy.pingInterval >= proxy.readIdleTimeout {
			t.Fatalf("pingInterval (%v) must be < readIdleTimeout (%v)", proxy.pingInterval, proxy.readIdleTimeout)
		}

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })

		// Keep reading in the background so the client automatically answers proxy pings with pongs.
		type frame struct {
			op   byte
			data []byte
			err  error
		}
		frames := make(chan frame, 4)
		go func() {
			for {
				op, data, err := client.ReadMessage()
				frames <- frame{op, data, err}
				if err != nil {
					return
				}
			}
		}()

		// Stay quiet for > 2.5x ReadIdleTimeout; pings/pongs must keep the bridge alive.
		time.Sleep(320 * time.Millisecond)

		if err := client.WriteText([]byte("still-here")); err != nil {
			t.Fatalf("WriteText after quiet idle interval failed: %v", err)
		}
		select {
		case got := <-frames:
			if got.err != nil || got.op != ws.OpText || string(got.data) != "pong-ok:still-here" {
				t.Fatalf("unexpected frame after quiet idle interval: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for echo after quiet idle interval")
		}
	})
}

func TestMattermostWSPreAuthDeadlineClosesUnauthenticatedClient(t *testing.T) {
	var upstreamDials atomic.Int32
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:   "http://mattermost.internal:8065",
		AllowedOrigins:  []string{"https://app.example.com"},
		PreAuthDeadline: 60 * time.Millisecond,
		VerifyAuthChallenge: func(context.Context, string) error {
			return nil
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return nil, errors.New("should not dial before auth")
		},
	})
	t.Cleanup(proxy.Close)

	client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

	_, _, err = client.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1008 {
		t.Fatalf("expected CloseError(1008) on pre-auth timeout, got %v", err)
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials before auth, got %d", upstreamDials.Load())
	}
}

func TestMattermostWSIdleTimeoutAndPingPongKeepalive(t *testing.T) {
	t.Run("closes idle connection when pong stops arriving", func(t *testing.T) {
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
			MMInternalURL:  "http://mattermost.internal:8065",
			AllowedOrigins: []string{"https://app.example.com"},
			DialContext:    pipeDialHandler(t, upstream),
			IdleTimeout:    90 * time.Millisecond,
			PingInterval:   30 * time.Millisecond,
			WriteTimeout:   50 * time.Millisecond,
		})
		t.Cleanup(proxy.Close)

		// Establish connection and never call client.ReadMessage() so client does not reply with Pong.
		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })

		// Send initial frame to pass pre-auth phase.
		if err := client.WriteText([]byte(`{"seq":1,"action":"ping"}`)); err != nil {
			t.Fatalf("write failed: %v", err)
		}

		// Wait past IdleTimeout without reading/ponging; proxy must close idle connection cleanly.
		time.Sleep(180 * time.Millisecond)
		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		if _, _, err := client.ReadMessage(); err == nil {
			t.Fatal("expected idle connection to be closed after IdleTimeout")
		}
		waitProxyClose(t, proxy)
	})

	t.Run("ping/pong keepalive keeps silent authenticated connection alive", func(t *testing.T) {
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
			MMInternalURL:  "http://mattermost.internal:8065",
			AllowedOrigins: []string{"https://app.example.com"},
			DialContext:    pipeDialHandler(t, upstream),
			IdleTimeout:    120 * time.Millisecond,
			PingInterval:   30 * time.Millisecond,
			WriteTimeout:   100 * time.Millisecond,
		})
		t.Cleanup(proxy.Close)

		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

		readErrCh := make(chan error, 1)
		go func() {
			for {
				_, _, rerr := client.ReadMessage()
				if rerr != nil {
					readErrCh <- rerr
					return
				}
			}
		}()

		// Hold connection past 2x IdleTimeout with ReadMessage loop auto-responding to Pings.
		time.Sleep(240 * time.Millisecond)
		select {
		case err := <-readErrCh:
			t.Fatalf("connection closed unexpectedly despite ping/pong keepalive: %v", err)
		default:
		}
		_ = client.WriteClose(1000, "done")
		waitProxyClose(t, proxy)
	})
}

func TestMattermostWSPerIPConnectionCap(t *testing.T) {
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
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		MaxConnsPerIP:  2,
	})
	t.Cleanup(proxy.Close)

	withRemoteIP := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "203.0.113.10:1234"
		proxy.ServeHTTP(w, r)
	})

	c1, err := dialWSHandler(t, withRemoteIP, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial 1 failed: %v", err)
	}
	defer c1.Close()

	c2, err := dialWSHandler(t, withRemoteIP, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial 2 failed: %v", err)
	}
	defer c2.Close()

	// 3rd concurrent connection from same IP must fail with 429.
	if got := wsUpgradeStatus(withRemoteIP, http.MethodGet, http.Header{"Origin": {"https://app.example.com"}}); got != http.StatusTooManyRequests {
		t.Fatalf("3rd concurrent WS status=%d, want 429", got)
	}

	_ = c1.WriteClose(1000, "closing")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := wsUpgradeStatus(withRemoteIP, http.MethodGet, http.Header{"Origin": {"https://app.example.com"}}); got == http.StatusBadRequest {
			// BadRequest here means it passed the concurrency check (wsUpgradeStatus has no WS upgrade headers).
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("slot was not released after closing c1")
}

func TestMattermostWSAuthChecksBeforeRelay(t *testing.T) {
	var upstreamDials atomic.Int32
	var relayed []string
	var relayedMu sync.Mutex
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamDials.Add(1)
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			relayedMu.Lock()
			relayed = append(relayed, string(data))
			relayedMu.Unlock()
			_ = conn.WriteText([]byte(`{"event":"hello"}`))
		}
	})

	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:   "http://mattermost.internal:8065",
		AllowedOrigins:  []string{"https://app.example.com"},
		DialContext:     pipeDialHandler(t, upstream),
		PreAuthDeadline: 500 * time.Millisecond,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "valid-oidc" {
				return middleware.AuthUser{UID: "u1"}, nil
			}
			return middleware.AuthUser{}, errors.New("revoked oidc")
		},
		VerifyAuthChallenge: func(_ context.Context, tok string) error {
			if tok == "valid-mm-pat" {
				return nil
			}
			return errors.New("revoked or unknown mm token")
		},
	})
	t.Cleanup(proxy.Close)

	// 1. Revoked OIDC Bearer on upgrade fails 401 before WS upgrade or upstream dial.
	if got := wsUpgradeStatus(proxy, http.MethodGet, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer revoked-oidc"},
	}); got != http.StatusUnauthorized {
		t.Fatalf("revoked OIDC upgrade status=%d, want 401", got)
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("upstream dialed on revoked OIDC upgrade: %d", upstreamDials.Load())
	}

	// 2. Invalid/revoked challenge token is rejected 1008 before upstream dial or relay.
	cBad, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	_ = cBad.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := cBad.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"revoked-pat"}}`)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, _, err = cBad.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1008 {
		t.Fatalf("expected CloseError(1008) on invalid challenge, got %v", err)
	}
	_ = cBad.Close()
	if upstreamDials.Load() != 0 {
		t.Fatalf("upstream dialed on invalid challenge: %d", upstreamDials.Load())
	}

	// 3. Valid challenge token dials upstream and relays the challenge + responses.
	cGood, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = cGood.Close() })
	_ = cGood.SetReadDeadline(time.Now().Add(2 * time.Second))
	challenge := `{"seq":1,"action":"authentication_challenge","data":{"token":"valid-mm-pat"}}`
	if err := cGood.WriteText([]byte(challenge)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	op, data, err := cGood.ReadMessage()
	if err != nil || op != ws.OpText || string(data) != `{"event":"hello"}` {
		t.Fatalf("expected hello frame, got (%d, %q, %v)", op, data, err)
	}
	if upstreamDials.Load() != 1 {
		t.Fatalf("upstream dials=%d, want 1", upstreamDials.Load())
	}
	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 1 || relayed[0] != challenge {
		t.Fatalf("relayed=%v, want [%q]", relayed, challenge)
	}
}

func TestNewMattermostWSChallengeVerifier(t *testing.T) {
	mmUserID := "mmuser12345678901234567890"
	mmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/users/me" && r.Header.Get("Authorization") == "Bearer valid-pat" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + mmUserID + `","delete_at":0}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer mmSrv.Close()

	store := newFakePublicStore()
	store.users["u-active"] = &platformstate.PlatformUserRecord{
		UID:              "u-active",
		MattermostUserID: &mmUserID,
	}
	cache := NewMMCredsCache(nil)
	verify := NewMattermostWSChallengeVerifier(mmSrv.URL, cache, store, mmSrv.Client())

	// Unknown token rejected.
	if err := verify(t.Context(), "bad-pat"); err == nil {
		t.Fatal("expected bad-pat to be rejected")
	}

	// Valid cross-pod cache miss succeeds and warms cache.
	if err := verify(t.Context(), "valid-pat"); err != nil {
		t.Fatalf("expected valid-pat to succeed, got %v", err)
	}
	if uid, _, ok := cache.LookupByToken("valid-pat"); !ok || uid != "u-active" {
		t.Fatalf("expected cache hit for u-active, got (%q, %v)", uid, ok)
	}

	// Suspended user rejected even when token is cached, and evicted from cache.
	store.users["u-active"].AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"}
	if err := verify(t.Context(), "valid-pat"); err == nil {
		t.Fatal("expected suspended user to be rejected")
	}
	if _, _, ok := cache.LookupByToken("valid-pat"); ok {
		t.Fatal("expected suspended user token to be evicted from cache")
	}
}

func TestMattermostWSUpgradeAuthedIdleSurvivesPreAuthDeadline(t *testing.T) {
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
			_ = conn.WriteText(append([]byte("echo:"), data...))
			_ = op
		}
	})

	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:   "http://mattermost.internal:8065",
		AllowedOrigins:  []string{"https://app.example.com"},
		DialContext:     pipeDialHandler(t, upstream),
		PreAuthDeadline: 40 * time.Millisecond,
		IdleTimeout:     300 * time.Millisecond,
		PingInterval:    20 * time.Millisecond,
		WriteTimeout:    100 * time.Millisecond,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "valid-oidc" {
				return middleware.AuthUser{UID: "u-oidc"}, nil
			}
			return middleware.AuthUser{}, errors.New("bad oidc")
		},
	})
	t.Cleanup(proxy.Close)

	client, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer valid-oidc"},
	})
	if err != nil {
		t.Fatalf("upgrade-authed dial failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

	type frame struct {
		data []byte
		err  error
	}
	recvCh := make(chan frame, 4)
	go func() {
		for {
			_, data, rerr := client.ReadMessage()
			recvCh <- frame{data: data, err: rerr}
			if rerr != nil {
				return
			}
		}
	}()

	// Stay idle without sending any client frame for >3x PreAuthDeadline.
	time.Sleep(130 * time.Millisecond)

	if err := client.WriteText([]byte("hello-after-preauth")); err != nil {
		t.Fatalf("write after PreAuthDeadline failed: %v", err)
	}
	select {
	case f := <-recvCh:
		if f.err != nil || string(f.data) != "echo:hello-after-preauth" {
			t.Fatalf("expected echo after PreAuthDeadline, got (%q, %v)", f.data, f.err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream echo")
	}
}

type wsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f wsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMattermostWSUpgradeAuthLifecycleAndChallengeVerification(t *testing.T) {
	aliceMM := "mmalice1234567890123456789"
	bobMM := "mmbob123456789012345678901"
	suspendedMM := "mmsuspended123456789012345"

	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{
		UID:              "u-alice",
		MattermostUserID: &aliceMM,
	}
	store.users["u-bob"] = &platformstate.PlatformUserRecord{
		UID:              "u-bob",
		MattermostUserID: &bobMM,
	}
	store.users["u-suspended"] = &platformstate.PlatformUserRecord{
		UID:              "u-suspended",
		MattermostUserID: &suspendedMM,
		AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"},
	}

	mmClient := &http.Client{
		Transport: wsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.URL.Path == "/api/v4/users/me" {
				switch r.Header.Get("Authorization") {
				case "Bearer alice-mm-pat":
					rec.Header().Set("Content-Type", "application/json")
					_, _ = rec.WriteString(`{"id":"` + aliceMM + `","delete_at":0}`)
					return rec.Result(), nil
				case "Bearer bob-mm-pat":
					rec.Header().Set("Content-Type", "application/json")
					_, _ = rec.WriteString(`{"id":"` + bobMM + `","delete_at":0}`)
					return rec.Result(), nil
				case "Bearer suspended-mm-pat":
					rec.Header().Set("Content-Type", "application/json")
					_, _ = rec.WriteString(`{"id":"` + suspendedMM + `","delete_at":0}`)
					return rec.Result(), nil
				}
			}
			rec.WriteHeader(http.StatusUnauthorized)
			return rec.Result(), nil
		}),
	}

	var upstreamDials atomic.Int32
	var relayedMu sync.Mutex
	var relayed []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamDials.Add(1)
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			relayedMu.Lock()
			relayed = append(relayed, string(data))
			relayedMu.Unlock()
			_ = conn.WriteText([]byte(`{"event":"hello"}`))
		}
	})

	cache := NewMMCredsCache(nil)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:   "http://mattermost.internal:8065",
		AllowedOrigins:  []string{"https://app.example.com"},
		DialContext:     pipeDialHandler(t, upstream),
		PreAuthDeadline: 500 * time.Millisecond,
		Store:           store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			switch tok {
			case "alice-oidc":
				return middleware.AuthUser{UID: "u-alice"}, nil
			case "suspended-oidc":
				return middleware.AuthUser{UID: "u-suspended"}, nil
			default:
				return middleware.AuthUser{}, errors.New("invalid oidc")
			}
		},
		VerifyAuthChallengeUser: NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient),
	})
	t.Cleanup(proxy.Close)

	// 0. Nil Store with challenge verification active fails closed (503) on upgrade bearer.
	nilStoreProxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		VerifyToken: func(_ context.Context, _ string) (middleware.AuthUser, error) {
			return middleware.AuthUser{UID: "u-alice"}, nil
		},
		VerifyAuthChallengeUser: NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient),
	})
	t.Cleanup(nilStoreProxy.Close)
	if got := wsUpgradeStatus(nilStoreProxy, http.MethodGet, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	}); got != http.StatusServiceUnavailable {
		t.Fatalf("nil store with challenge verifier status=%d, want 503", got)
	}

	// 1. Valid upgrade bearer for a suspended user is rejected 403 before WS upgrade or upstream dial.
	if got := wsUpgradeStatus(proxy, http.MethodGet, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer suspended-oidc"},
	}); got != http.StatusForbidden {
		t.Fatalf("suspended upgrade bearer status=%d, want 403", got)
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials for suspended upgrade bearer, got %d", upstreamDials.Load())
	}

	// 2. Valid upgrade bearer + rejected/invalid authentication_challenge token closes 1008 and never relays frame.
	cBad, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial alice-oidc failed: %v", err)
	}
	_ = cBad.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := cBad.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"revoked-pat"}}`)); err != nil {
		t.Fatalf("write bad challenge failed: %v", err)
	}
	_, _, err = cBad.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1008 {
		t.Fatalf("expected CloseError(1008) on invalid challenge after upgrade auth, got %v", err)
	}
	_ = cBad.Close()

	// 3. Valid upgrade bearer for Alice + valid Mattermost PAT for Bob (identity mismatch) closes 1008 and never relays frame.
	cMismatch, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial alice-oidc (mismatch) failed: %v", err)
	}
	_ = cMismatch.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := cMismatch.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"bob-mm-pat"}}`)); err != nil {
		t.Fatalf("write mismatched challenge failed: %v", err)
	}
	_, _, err = cMismatch.ReadMessage()
	ce = nil
	if !errors.As(err, &ce) || ce.Code != 1008 {
		t.Fatalf("expected CloseError(1008) on mismatched challenge identity, got %v", err)
	}
	_ = cMismatch.Close()

	relayedMu.Lock()
	if len(relayed) != 0 {
		relayedMu.Unlock()
		t.Fatalf("expected 0 relayed frames for rejected/mismatched challenges, got %v", relayed)
	}
	relayedMu.Unlock()

	// 4. Valid upgrade bearer for Alice + Alice's valid Mattermost PAT succeeds and relays upstream.
	cGood, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial alice-oidc (good) failed: %v", err)
	}
	t.Cleanup(func() { _ = cGood.Close() })
	_ = cGood.SetReadDeadline(time.Now().Add(2 * time.Second))
	goodChallenge := `{"seq":1,"action":"authentication_challenge","data":{"token":"alice-mm-pat"}}`
	if err := cGood.WriteText([]byte(goodChallenge)); err != nil {
		t.Fatalf("write good challenge failed: %v", err)
	}
	op, data, err := cGood.ReadMessage()
	if err != nil || op != ws.OpText || string(data) != `{"event":"hello"}` {
		t.Fatalf("expected hello frame for matching upgrade+challenge identity, got (%d, %q, %v)", op, data, err)
	}
	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 1 || relayed[0] != goodChallenge {
		t.Fatalf("relayed=%v, want [%q]", relayed, goodChallenge)
	}
}
