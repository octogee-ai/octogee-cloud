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
	"testing"
	"time"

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
