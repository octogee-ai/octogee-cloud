package publicroutes

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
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
			if err := conn.WriteText([]byte(`{"event":"hello"}`)); err != nil {
				return
			}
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

		select {
		case got := <-frames:
			if got.err != nil || got.op != ws.OpText || string(got.data) != `{"event":"hello"}` {
				t.Fatalf("expected initial hello frame, got %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial hello frame")
		}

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
		const idleTimeout = 90 * time.Millisecond
		helloSentCh := make(chan time.Time, 1)
		upClosed := make(chan error, 1)
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
			if err != nil {
				return
			}
			defer conn.Close()
			helloSentCh <- time.Now()
			if err := conn.WriteText([]byte(`{"event":"hello"}`)); err != nil {
				upClosed <- err
				return
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					upClosed <- err
					return
				}
			}
		})
		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:  "http://mattermost.internal:8065",
			AllowedOrigins: []string{"https://app.example.com"},
			DialContext:    pipeDialHandler(t, upstream),
			IdleTimeout:    idleTimeout,
			PingInterval:   30 * time.Millisecond,
			WriteTimeout:   500 * time.Millisecond,
		})
		t.Cleanup(proxy.Close)

		// Establish connection, receive hello to complete auth, then stop reading so client does not reply with Pong.
		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		if _, data, err := client.ReadMessage(); err != nil || string(data) != `{"event":"hello"}` {
			t.Fatalf("expected initial hello frame, got (%q, %v)", data, err)
		}
		helloSent := <-helloSentCh

		// Withhold pongs and observe proxy-initiated idle closure on upstream.
		var closeErr error
		var elapsed time.Duration
		select {
		case closeErr = <-upClosed:
			elapsed = time.Since(helloSent)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for idle connection closure after withholding pongs")
		}
		var ce *ws.CloseError
		if !errors.As(closeErr, &ce) || ce.Code != wsCloseGoingAway || ce.Reason != "browser_idle_timeout" {
			t.Fatalf("expected upstream CloseError(1001, browser_idle_timeout), got %v", closeErr)
		}
		if elapsed < idleTimeout {
			t.Fatalf("connection closed prematurely after %v, want >= %v", elapsed, idleTimeout)
		}

		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		_, _, err = client.ReadMessage()
		if err == nil || isTimeoutError(err) {
			t.Fatalf("expected client side to observe closed connection after IdleTimeout, got %v", err)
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
			if err := conn.WriteText([]byte(`{"event":"hello"}`)); err != nil {
				return
			}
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

		helloCh := make(chan struct{}, 1)
		readErrCh := make(chan error, 1)
		go func() {
			for {
				_, data, rerr := client.ReadMessage()
				if rerr != nil {
					readErrCh <- rerr
					return
				}
				if string(data) == `{"event":"hello"}` {
					select {
					case helloCh <- struct{}{}:
					default:
					}
				}
			}
		}()

		select {
		case <-helloCh:
		case err := <-readErrCh:
			t.Fatalf("connection closed before hello: %v", err)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for hello frame")
		}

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

	baseDial := pipeDialHandler(t, upstream)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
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
	store := newFakePublicStore()
	store.users["u-oidc"] = &platformstate.PlatformUserRecord{UID: "u-oidc"}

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
		Store:           store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "valid-oidc" {
				return middleware.AuthUser{UID: "u-oidc"}, nil
			}
			return middleware.AuthUser{}, errors.New("bad oidc")
		},
		VerifyAuthChallengeUser: func(_ context.Context, tok string) (string, error) {
			if tok == "oidc-pat" {
				return "u-oidc", nil
			}
			return "", errors.New("bad pat")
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

	const pingAfterPreAuth = `{"seq":1,"action":"ping"}`
	if err := client.WriteText([]byte(pingAfterPreAuth)); err != nil {
		t.Fatalf("write after PreAuthDeadline failed: %v", err)
	}
	select {
	case f := <-recvCh:
		if f.err != nil || string(f.data) != "echo:"+pingAfterPreAuth {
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

	mmClient := mmUsersMeClient(map[string]string{
		"alice-mm-pat":     aliceMM,
		"bob-mm-pat":       bobMM,
		"suspended-mm-pat": suspendedMM,
	}, nil)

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

func TestMattermostWSDefaultProxyEnforcesPreAuthDeadlineDespiteKeepalive(t *testing.T) {
	var sendHello atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		if sendHello.Load() {
			_ = conn.WriteText([]byte(`{"event":"hello"}`))
		}
		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if op == ws.OpText {
				_ = conn.WriteText(append([]byte("ack:"), data...))
			}
		}
	})

	// Default proxy construction: no challenge verifiers, no upgrade verifier, no pre-auth override.
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
	})
	t.Cleanup(proxy.Close)

	if proxy.initialAuthTimeout != defaultMMWSInitialAuthTimeout {
		t.Fatalf("default initialAuthTimeout=%v, want %v", proxy.initialAuthTimeout, defaultMMWSInitialAuthTimeout)
	}
	// Shorten only the timer duration on the default-constructed proxy so the test completes rapidly.
	proxy.initialAuthTimeout = 80 * time.Millisecond

	t.Run("closes unauthenticated connection despite ping and text keepalive", func(t *testing.T) {
		sendHello.Store(false)
		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

		stopSend := make(chan struct{})
		sendDone := make(chan struct{})
		go func() {
			defer close(sendDone)
			ticker := time.NewTicker(15 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopSend:
					return
				case <-ticker.C:
					_ = client.WritePing([]byte("keepalive"))
					_ = client.WriteText([]byte(`{"seq":1,"action":"ping"}`))
				}
			}
		}()

		var readErr error
		for {
			_, _, err := client.ReadMessage()
			if err != nil {
				readErr = err
				break
			}
		}
		close(stopSend)
		<-sendDone

		var ce *ws.CloseError
		if !errors.As(readErr, &ce) || ce.Code != 1008 || ce.Reason != "auth_timeout" {
			t.Fatalf("expected CloseError(1008, auth_timeout) despite keepalive traffic, got %v", readErr)
		}
	})

	t.Run("upstream hello unlocks pre-auth deadline", func(t *testing.T) {
		sendHello.Store(true)
		client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

		_, data, err := client.ReadMessage()
		if err != nil || string(data) != `{"event":"hello"}` {
			t.Fatalf("expected hello frame, got (%q, %v)", data, err)
		}

		// Survive >2x pre-auth deadline after hello.
		time.Sleep(180 * time.Millisecond)
		if err := client.WriteText([]byte("after-hello")); err != nil {
			t.Fatalf("write after hello failed: %v", err)
		}
		_, data, err = client.ReadMessage()
		if err != nil || string(data) != "ack:after-hello" {
			t.Fatalf("expected ack after hello, got (%q, %v)", data, err)
		}
		_ = client.WriteClose(1000, "done")
	})
}

func TestMattermostWSRequireUpgradeAuthWithoutVerifierFailsClosed503(t *testing.T) {
	var upstreamDials atomic.Int32
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:      "http://mattermost.internal:8065",
		AllowedOrigins:     []string{"https://app.example.com"},
		RequireUpgradeAuth: true,
		VerifyToken:        nil,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			upstreamDials.Add(1)
			return nil, errors.New("should not dial when RequireUpgradeAuth is misconfigured")
		},
	})
	t.Cleanup(proxy.Close)

	for _, tc := range []struct {
		name string
		hdr  http.Header
	}{
		{
			name: "missing authorization header",
			hdr:  http.Header{"Origin": {"https://app.example.com"}},
		},
		{
			name: "with bearer header",
			hdr: http.Header{
				"Origin":        {"https://app.example.com"},
				"Authorization": {"Bearer some-token"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := wsUpgradeStatus(proxy, http.MethodGet, tc.hdr); got != http.StatusServiceUnavailable {
				t.Fatalf("status=%d, want 503", got)
			}
		})
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials, got %d", upstreamDials.Load())
	}
}

func TestMattermostWSChallengeRequiresUserVerifierWhenUpgradeIdentifiedUser(t *testing.T) {
	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{UID: "u-alice"}

	var upstreamWG sync.WaitGroup
	var upstreamDials atomic.Int32
	var relayedMu sync.Mutex
	var relayed []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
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

	baseDial := pipeDialHandler(t, upstream)
	var boolVerifierCalls atomic.Int32
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
		Store: store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "alice-oidc" {
				return middleware.AuthUser{UID: "u-alice"}, nil
			}
			return middleware.AuthUser{}, errors.New("invalid token")
		},
		// Boolean-only verifier configured without VerifyAuthChallengeUser.
		VerifyAuthChallenge: func(_ context.Context, tok string) error {
			boolVerifierCalls.Add(1)
			if tok == "bob-mm-pat" {
				return nil
			}
			return errors.New("bad token")
		},
	})
	t.Cleanup(proxy.Close)

	// ServeHTTP must fail closed with 503 before upgrading or dialing upstream when
	// VerifyToken is active without VerifyAuthChallengeUser.
	if got := wsUpgradeStatus(proxy, http.MethodGet, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	}); got != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503 when VerifyToken != nil and VerifyAuthChallengeUser == nil", got)
	}
	// Defense in depth: checkChallenge also refuses an expectedUID without VerifyAuthChallengeUser.
	if _, err := proxy.checkChallenge(t.Context(), "bob-mm-pat", "u-alice"); err == nil {
		t.Fatal("expected checkChallenge to reject expectedUID when VerifyAuthChallengeUser is nil")
	}
	if boolVerifierCalls.Load() != 0 {
		t.Fatalf("expected boolean verifier not to bypass missing user verifier, calls=%d", boolVerifierCalls.Load())
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials, got %d", upstreamDials.Load())
	}
	waitProxyClose(t, proxy)
	upstreamWG.Wait()
	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 0 {
		t.Fatalf("expected 0 relayed frames, got %v", relayed)
	}
}

func TestMattermostWSFirstFrameChallengeTimeoutRaceDoesNotDialUpstream(t *testing.T) {
	verifying := make(chan struct{}, 1)
	releaseVerify := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseVerify) })
	}
	var upstreamDials atomic.Int32

	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:   "http://mattermost.internal:8065",
		AllowedOrigins:  []string{"https://app.example.com"},
		PreAuthDeadline: 40 * time.Millisecond,
		VerifyAuthChallenge: func(context.Context, string) error {
			select {
			case verifying <- struct{}{}:
			default:
			}
			<-releaseVerify
			return nil
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			upstreamDials.Add(1)
			return nil, errors.New("should not dial after pre-auth timeout won")
		},
	})
	t.Cleanup(proxy.Close)
	t.Cleanup(release)

	client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))

	if err := client.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"slow-valid-pat"}}`)); err != nil {
		t.Fatalf("write challenge failed: %v", err)
	}

	select {
	case <-verifying:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for challenge verifier to start")
	}

	// Wait for the pre-auth timer to win and close the browser connection with 1008 auth_timeout.
	_, _, err = client.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1008 || ce.Reason != "auth_timeout" {
		t.Fatalf("expected CloseError(1008, auth_timeout), got %v", err)
	}

	// Now let the in-flight challenge verifier return success; CAS must fail and skip upstream dial.
	release()
	waitProxyClose(t, proxy)

	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials after auth_timeout won race, got %d", upstreamDials.Load())
	}
}

func TestMattermostWSCachedChallengeRevalidatesTokenLivenessAndAssociation(t *testing.T) {
	aliceMM1 := "mmalice1000000000000000001"
	aliceMM2 := "mmalice2000000000000000002"
	aliceMM3 := "mmalice3000000000000000003"

	var mmMu sync.Mutex
	mmTokens := map[string]string{
		"alice-pat-1": aliceMM1,
		"alice-pat-2": aliceMM2,
	}

	mmClient := &http.Client{
		Transport: wsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.URL.Path == "/api/v4/users/me" {
				tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mmMu.Lock()
				mmID, ok := mmTokens[tok]
				mmMu.Unlock()
				if ok {
					rec.Header().Set("Content-Type", "application/json")
					_, _ = rec.WriteString(`{"id":"` + mmID + `","delete_at":0}`)
					return rec.Result(), nil
				}
			}
			rec.WriteHeader(http.StatusUnauthorized)
			return rec.Result(), nil
		}),
	}

	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{
		UID:              "u-alice",
		MattermostUserID: &aliceMM1,
	}
	store.users["u-bob"] = &platformstate.PlatformUserRecord{
		UID: "u-bob",
	}

	var upstreamDials atomic.Int32
	var upstreamWG sync.WaitGroup
	upConnected := make(chan struct{}, 4)
	var relayedMu sync.Mutex
	var relayed []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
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
	verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
	baseDial := pipeDialHandler(t, upstream)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
		PreAuthDeadline: 500 * time.Millisecond,
		Store:           store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "alice-oidc" {
				return middleware.AuthUser{UID: "u-alice"}, nil
			}
			return middleware.AuthUser{}, errors.New("invalid oidc")
		},
		VerifyAuthChallengeUser: verifyUser,
	})
	t.Cleanup(proxy.Close)

	// Warm the cache with a valid challenge for u-alice.
	cWarm, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("warm dial failed: %v", err)
	}
	_ = cWarm.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := cWarm.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"alice-pat-1"}}`)); err != nil {
		t.Fatalf("write warm challenge failed: %v", err)
	}
	if _, data, err := cWarm.ReadMessage(); err != nil || string(data) != `{"event":"hello"}` {
		t.Fatalf("expected hello on warm challenge, got (%q, %v)", data, err)
	}
	<-upConnected
	_ = cWarm.WriteClose(1000, "done")
	_ = cWarm.Close()

	if uid, mmID, ok := cache.LookupByToken("alice-pat-1"); !ok || uid != "u-alice" || mmID != aliceMM1 {
		t.Fatalf("expected warm cache hit (u-alice, %s), got (%q, %q, %v)", aliceMM1, uid, mmID, ok)
	}
	if upstreamDials.Load() != 1 {
		t.Fatalf("expected 1 upstream dial after warm challenge, got %d", upstreamDials.Load())
	}

	// (a) Revoke the cached token in Mattermost while u-alice remains active on the platform store.
	mmMu.Lock()
	delete(mmTokens, "alice-pat-1")
	mmMu.Unlock()

	cRevoked, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("revoked dial failed: %v", err)
	}
	_ = cRevoked.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := cRevoked.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"alice-pat-1"}}`)); err != nil {
		t.Fatalf("write revoked challenge failed: %v", err)
	}
	_, _, err = cRevoked.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != 1008 {
		t.Fatalf("expected CloseError(1008) for revoked cached token, got %v", err)
	}
	_ = cRevoked.Close()

	if upstreamDials.Load() != 1 {
		t.Fatalf("revoked cached token must not dial upstream, dials=%d", upstreamDials.Load())
	}
	if _, _, ok := cache.LookupByToken("alice-pat-1"); ok {
		t.Fatal("expected revoked token to be evicted from cache")
	}

	// (b1) Re-warm cache with alice-pat-2 (u-alice -> aliceMM2), then reassign u-alice to aliceMM3
	// so aliceMM2 is no longer linked to any platform account while u-alice remains active.
	store.users["u-alice"].MattermostUserID = &aliceMM2
	if uid, err := verifyUser(t.Context(), "alice-pat-2"); err != nil || uid != "u-alice" {
		t.Fatalf("expected alice-pat-2 to warm cache for u-alice, got (%q, %v)", uid, err)
	}
	if uid, mmID, ok := cache.LookupByToken("alice-pat-2"); !ok || uid != "u-alice" || mmID != aliceMM2 {
		t.Fatalf("expected cache hit (u-alice, %s), got (%q, %q, %v)", aliceMM2, uid, mmID, ok)
	}

	store.users["u-alice"].MattermostUserID = &aliceMM3
	if uid, err := verifyUser(t.Context(), "alice-pat-2"); err == nil {
		t.Fatalf("expected reassigned MattermostUserID to reject old cached token, got uid=%q", uid)
	}
	if _, _, ok := cache.LookupByToken("alice-pat-2"); ok {
		t.Fatal("expected stale MattermostUserID cache entry to be evicted")
	}

	// (b2) Re-warm cache with alice-pat-2 for u-alice, then reassign u-alice -> aliceMM3 and u-bob -> aliceMM2.
	// On an upgrade-authed u-alice connection, sending alice-pat-2 must fail identity verification and never relay.
	store.users["u-alice"].MattermostUserID = &aliceMM2
	store.users["u-bob"].MattermostUserID = nil
	if uid, err := verifyUser(t.Context(), "alice-pat-2"); err != nil || uid != "u-alice" {
		t.Fatalf("expected alice-pat-2 to warm cache for u-alice, got (%q, %v)", uid, err)
	}
	store.users["u-alice"].MattermostUserID = &aliceMM3
	store.users["u-bob"].MattermostUserID = &aliceMM2

	relayedMu.Lock()
	relayedBefore := len(relayed)
	relayedMu.Unlock()

	cReassigned, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("reassigned dial failed: %v", err)
	}
	select {
	case <-upConnected:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream connection")
	}
	_ = cReassigned.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := cReassigned.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"alice-pat-2"}}`)); err != nil {
		t.Fatalf("write reassigned challenge failed: %v", err)
	}
	_, _, err = cReassigned.ReadMessage()
	ce = nil
	if !errors.As(err, &ce) || ce.Code != 1008 {
		t.Fatalf("expected CloseError(1008) on reassigned MattermostUserID identity mismatch, got %v", err)
	}
	_ = cReassigned.Close()

	waitProxyClose(t, proxy)
	upstreamWG.Wait()

	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != relayedBefore {
		t.Fatalf("expected reassigned challenge not to be relayed upstream, relayed=%v", relayed[relayedBefore:])
	}
}

func TestMattermostWSRejectsBinaryTrailingAndMixedCaseFramesWhenChallengeVerifierActive(t *testing.T) {
	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{UID: "u-alice"}

	var upstreamDials atomic.Int32
	var upstreamWG sync.WaitGroup
	upConnected := make(chan struct{}, 16)
	var relayedMu sync.Mutex
	var relayed []recordedWSFrame
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			relayedMu.Lock()
			relayed = append(relayed, recordedWSFrame{op: op, data: append([]byte(nil), data...)})
			relayedMu.Unlock()
			_ = conn.WriteText([]byte(`{"status":"OK"}`))
		}
	})

	baseDial := pipeDialHandler(t, upstream)
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamDials.Add(1)
			return baseDial(ctx, network, addr)
		},
		Store: store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "alice-oidc" {
				return middleware.AuthUser{UID: "u-alice"}, nil
			}
			return middleware.AuthUser{}, errors.New("invalid oidc")
		},
		VerifyAuthChallengeUser: func(_ context.Context, tok string) (string, error) {
			if tok == "alice-pat" {
				return "u-alice", nil
			}
			return "", errors.New("unauthorized token")
		},
	})
	t.Cleanup(proxy.Close)

	// Complete 2-entry MessagePack map: {"action":"authentication_challenge","data":{"token":"bob-pat"}}.
	msgpackChallenge := []byte{0x82}
	msgpackChallenge = append(msgpackChallenge, byte(0xa0|len("action")))
	msgpackChallenge = append(msgpackChallenge, "action"...)
	msgpackChallenge = append(msgpackChallenge, byte(0xa0|len("authentication_challenge")))
	msgpackChallenge = append(msgpackChallenge, "authentication_challenge"...)
	msgpackChallenge = append(msgpackChallenge, byte(0xa0|len("data")))
	msgpackChallenge = append(msgpackChallenge, "data"...)
	msgpackChallenge = append(msgpackChallenge, 0x81, byte(0xa0|len("token")))
	msgpackChallenge = append(msgpackChallenge, "token"...)
	msgpackChallenge = append(msgpackChallenge, byte(0xa0|len("bob-pat")))
	msgpackChallenge = append(msgpackChallenge, "bob-pat"...)

	badPayloads := []struct {
		name   string
		binary bool
		data   []byte
	}{
		{
			name:   "binary msgpack frame on upgrade-authed connection",
			binary: true,
			data:   msgpackChallenge,
		},
		{
			name: "trailing garbage after challenge JSON",
			data: []byte(`{"action":"authentication_challenge","data":{"token":"victim-pat"}}` + "\ngarbage"),
		},
		{
			name: "concatenated second JSON object",
			data: []byte(`{"action":"ping"}{"action":"authentication_challenge","data":{"token":"victim-pat"}}`),
		},
		{
			name: "malformed JSON text frame",
			data: []byte(`{"action":"ping"`),
		},
		{
			name: "mixed-case duplicate token keys (lowercase bad, TitleCase good)",
			data: []byte(`{"action":"authentication_challenge","data":{"token":"suspended-pat","Token":"alice-pat"}}`),
		},
		{
			name: "non-canonical Token key only",
			data: []byte(`{"action":"authentication_challenge","data":{"Token":"alice-pat"}}`),
		},
		{
			name: "exact duplicate token keys",
			data: []byte(`{"action":"authentication_challenge","data":{"token":"suspended-pat","token":"alice-pat"}}`),
		},
		{
			name: "mixed-case top-level Action key",
			data: []byte(`{"action":"ping","Action":"authentication_challenge","data":{"token":"victim-pat"}}`),
		},
		{
			name: "mixed-case top-level Data key",
			data: []byte(`{"action":"authentication_challenge","Data":{"token":"alice-pat"}}`),
		},
		{
			name: "whitespace-padded challenge token",
			data: []byte(`{"action":"authentication_challenge","data":{"token":" alice-pat "}}`),
		},
	}

	// 1. On upgrade-authed connections, every malformed/binary/trailing/mixed-case frame closes 1008 and never relays.
	for _, tc := range badPayloads {
		t.Run("upgrade_authed/"+tc.name, func(t *testing.T) {
			c, err := dialWSHandler(t, proxy, http.Header{
				"Origin":        {"https://app.example.com"},
				"Authorization": {"Bearer alice-oidc"},
			})
			if err != nil {
				t.Fatalf("dial failed: %v", err)
			}
			defer c.Close()
			select {
			case <-upConnected:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for upstream connection")
			}
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if tc.binary {
				err = c.WriteBinary(tc.data)
			} else {
				err = c.WriteText(tc.data)
			}
			if err != nil {
				t.Fatalf("write failed: %v", err)
			}
			_, _, err = c.ReadMessage()
			var ce *ws.CloseError
			if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
				t.Fatalf("expected CloseError(1008) for %s, got %v", tc.name, err)
			}
		})
	}

	// 2. On unauthenticated connections (first-frame pre-dial), every bad payload closes 1008 with 0 additional dials.
	dialsBeforePreAuth := upstreamDials.Load()
	for _, tc := range badPayloads {
		t.Run("pre_dial/"+tc.name, func(t *testing.T) {
			c, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
			if err != nil {
				t.Fatalf("dial failed: %v", err)
			}
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if tc.binary {
				err = c.WriteBinary(tc.data)
			} else {
				err = c.WriteText(tc.data)
			}
			if err != nil {
				t.Fatalf("write failed: %v", err)
			}
			_, _, err = c.ReadMessage()
			var ce *ws.CloseError
			if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
				t.Fatalf("expected CloseError(1008) for pre-dial %s, got %v", tc.name, err)
			}
		})
	}
	if got := upstreamDials.Load(); got != dialsBeforePreAuth {
		t.Fatalf("expected 0 pre-dial upstream dials for rejected frames, got %d new dials", got-dialsBeforePreAuth)
	}

	// 3. A well-formed JSON ping on an upgrade-authed connection still relays cleanly.
	cOK, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial ok failed: %v", err)
	}
	select {
	case <-upConnected:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream connection")
	}
	_ = cOK.SetReadDeadline(time.Now().Add(2 * time.Second))
	validPing := `{"seq":2,"action":"ping"}`
	if err := cOK.WriteText([]byte(validPing)); err != nil {
		t.Fatalf("write valid ping failed: %v", err)
	}
	if _, data, err := cOK.ReadMessage(); err != nil || string(data) != `{"status":"OK"}` {
		t.Fatalf("expected OK for valid JSON ping, got (%q, %v)", data, err)
	}
	validTyping := `{"seq":3,"action":"user_typing","data":{"channel_id":"ch-1","parent_id":""}}`
	if err := cOK.WriteText([]byte(validTyping)); err != nil {
		t.Fatalf("write valid user_typing failed: %v", err)
	}
	if _, data, err := cOK.ReadMessage(); err != nil || string(data) != `{"status":"OK"}` {
		t.Fatalf("expected OK for valid JSON user_typing with nested data, got (%q, %v)", data, err)
	}
	_ = cOK.WriteClose(1000, "done")
	_ = cOK.Close()

	waitProxyClose(t, proxy)
	upstreamWG.Wait()

	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 2 ||
		relayed[0].op != ws.OpText || string(relayed[0].data) != validPing ||
		relayed[1].op != ws.OpText || string(relayed[1].data) != validTyping {
		t.Fatalf("expected valid JSON ping and user_typing relayed upstream, got %+v", relayed)
	}
}

func TestMattermostWSPreservesExactWhitespaceUIDs(t *testing.T) {
	const (
		plainUID  = "user-1"
		spacedUID = " user-1 "
	)
	mmPlain := "mmplain1000000000000000001"
	mmSpaced := "mmspaced000000000000000002"

	store := newFakePublicStore()
	store.users[plainUID] = &platformstate.PlatformUserRecord{
		UID:              plainUID,
		MattermostUserID: &mmPlain,
	}
	store.users[spacedUID] = &platformstate.PlatformUserRecord{
		UID:              spacedUID,
		MattermostUserID: &mmSpaced,
	}

	mmClient := mmUsersMeClient(map[string]string{"tok-plain": mmPlain, "tok-spaced": mmSpaced}, nil)

	cache := NewMMCredsCache(nil)
	verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)

	gotPlain, err := verifyUser(t.Context(), "tok-plain")
	if err != nil || gotPlain != plainUID {
		t.Fatalf("verifyUser(tok-plain) = (%q, %v), want (%q, nil)", gotPlain, err, plainUID)
	}
	gotSpaced, err := verifyUser(t.Context(), "tok-spaced")
	if err != nil || gotSpaced != spacedUID {
		t.Fatalf("verifyUser(tok-spaced) = (%q, %v), want (%q, nil)", gotSpaced, err, spacedUID)
	}

	// Both accounts must occupy distinct exact UID keys in MMCredsCache.
	if tok, mmID, ok := cache.Get(plainUID); !ok || tok != "tok-plain" || mmID != mmPlain {
		t.Fatalf("cache.Get(%q) = (%q, %q, %v), want (tok-plain, %s, true)", plainUID, tok, mmID, ok, mmPlain)
	}
	if tok, mmID, ok := cache.Get(spacedUID); !ok || tok != "tok-spaced" || mmID != mmSpaced {
		t.Fatalf("cache.Get(%q) = (%q, %q, %v), want (tok-spaced, %s, true)", spacedUID, tok, mmID, ok, mmSpaced)
	}
	// Cache-hit path must also preserve exact spaced UID.
	gotSpacedCached, err := verifyUser(t.Context(), "tok-spaced")
	if err != nil || gotSpacedCached != spacedUID {
		t.Fatalf("cached verifyUser(tok-spaced) = (%q, %v), want (%q, nil)", gotSpacedCached, err, spacedUID)
	}

	var upstreamWG sync.WaitGroup
	upConnected := make(chan struct{}, 4)
	var relayedMu sync.Mutex
	var relayed []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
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
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		Store:          store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			switch tok {
			case "oidc-plain":
				return middleware.AuthUser{UID: plainUID}, nil
			case "oidc-spaced":
				return middleware.AuthUser{UID: spacedUID}, nil
			default:
				return middleware.AuthUser{}, errors.New("invalid oidc")
			}
		},
		VerifyAuthChallengeUser: verifyUser,
	})
	t.Cleanup(proxy.Close)

	waitUpConnected := func() {
		t.Helper()
		select {
		case <-upConnected:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upstream connection")
		}
	}

	// Upgrade as "user-1" and send challenge for " user-1 " -> must fail 1008 without relay.
	c1, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer oidc-plain"},
	})
	if err != nil {
		t.Fatalf("dial c1 failed: %v", err)
	}
	waitUpConnected()
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := c1.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"tok-spaced"}}`)); err != nil {
		t.Fatalf("write c1 failed: %v", err)
	}
	_, _, err = c1.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
		t.Fatalf("expected CloseError(1008) when plain UID sends spaced UID challenge, got %v", err)
	}
	_ = c1.Close()

	// Upgrade as " user-1 " and send challenge for "user-1" -> must fail 1008 without relay.
	c2, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer oidc-spaced"},
	})
	if err != nil {
		t.Fatalf("dial c2 failed: %v", err)
	}
	waitUpConnected()
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := c2.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"tok-plain"}}`)); err != nil {
		t.Fatalf("write c2 failed: %v", err)
	}
	_, _, err = c2.ReadMessage()
	ce = nil
	if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
		t.Fatalf("expected CloseError(1008) when spaced UID sends plain UID challenge, got %v", err)
	}
	_ = c2.Close()

	// Upgrade as " user-1 " and send matching challenge for " user-1 " -> succeeds and relays.
	c3, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer oidc-spaced"},
	})
	if err != nil {
		t.Fatalf("dial c3 failed: %v", err)
	}
	waitUpConnected()
	_ = c3.SetReadDeadline(time.Now().Add(2 * time.Second))
	wantChallenge := `{"seq":1,"action":"authentication_challenge","data":{"token":"tok-spaced"}}`
	if err := c3.WriteText([]byte(wantChallenge)); err != nil {
		t.Fatalf("write c3 failed: %v", err)
	}
	if _, data, err := c3.ReadMessage(); err != nil || string(data) != `{"event":"hello"}` {
		t.Fatalf("expected hello for matching spaced UID challenge, got (%q, %v)", data, err)
	}
	_ = c3.WriteClose(1000, "done")
	_ = c3.Close()

	waitProxyClose(t, proxy)
	upstreamWG.Wait()

	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 1 || relayed[0] != wantChallenge {
		t.Fatalf("expected only matching spaced UID challenge relayed, got %v", relayed)
	}
}

type hookChallengeStore struct {
	getUser func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	findMM  func(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
}

func (s *hookChallengeStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return s.getUser(ctx, uid)
}

func (s *hookChallengeStore) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return s.findMM(ctx, mmUserID)
}

func TestMattermostWSCacheConcurrencyConditionalDeleteAndInvalidationGeneration(t *testing.T) {
	mm1 := "mmuser10000000000000000001"
	mm2 := "mmuser20000000000000000002"

	mmClient := mmUsersMeClient(map[string]string{"tok-1": mm1, "tok-2": mm2}, nil)

	t.Run("stale GetUser failure does not evict concurrently refreshed newer token", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		cache.Set("u-alice", "tok-1", mm1)

		inGetUser := make(chan struct{})
		releaseGetUser := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseGetUser) }) }
		t.Cleanup(release)

		store := &hookChallengeStore{
			getUser: func(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
				close(inGetUser)
				<-releaseGetUser
				// Account is now linked to mm2 (so tok-1's mm1 mismatches).
				return &platformstate.PlatformUserRecord{
					UID:              uid,
					MattermostUserID: &mm2,
				}, nil
			},
			findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
				if mmUserID == mm2 {
					return &platformstate.PlatformUserRecord{
						UID:              "u-alice",
						MattermostUserID: &mm2,
					}, nil
				}
				return nil, nil
			},
		}

		verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
		errCh := make(chan error, 1)
		go func() {
			_, err := verifyUser(t.Context(), "tok-1")
			errCh <- err
		}()

		select {
		case <-inGetUser:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for GetUser to start")
		}

		// Concurrent refresh replaces u-alice's cached token with tok-2 while tok-1's GetUser is blocked.
		cache.Set("u-alice", "tok-2", mm2)
		release()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected stale tok-1 verification to fail")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for tok-1 verification to finish")
		}

		// Newer tok-2 must still be present in the cache.
		if tok, mmID, ok := cache.Get("u-alice"); !ok || tok != "tok-2" || mmID != mm2 {
			t.Fatalf("expected newer tok-2 to remain cached, got (%q, %q, %v)", tok, mmID, ok)
		}
		if uid, mmID, ok := cache.LookupByToken("tok-2"); !ok || uid != "u-alice" || mmID != mm2 {
			t.Fatalf("expected LookupByToken(tok-2) hit, got (%q, %q, %v)", uid, mmID, ok)
		}
	})

	t.Run("invalidation during FindUserByMattermostUserID fails verification and leaves cache empty", func(t *testing.T) {
		cache := NewMMCredsCache(nil)

		afterRead := make(chan struct{})
		releaseFind := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFind) }) }
		t.Cleanup(release)

		store := &hookChallengeStore{
			getUser: func(_ context.Context, _ string) (*platformstate.PlatformUserRecord, error) {
				return nil, nil
			},
			findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
				// Read active record, then pause before returning so concurrent invalidation runs before cache.Set.
				rec := &platformstate.PlatformUserRecord{
					UID:              "u-alice",
					MattermostUserID: &mm1,
				}
				close(afterRead)
				<-releaseFind
				return rec, nil
			},
		}

		verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
		errCh := make(chan error, 1)
		go func() {
			_, err := verifyUser(t.Context(), "tok-1")
			errCh <- err
		}()

		select {
		case <-afterRead:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for FindUserByMattermostUserID read")
		}

		// Account is suspended and invalidated while verifier is paused before cache.Set.
		cache.Delete("u-alice")
		release()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected verification to fail after concurrent cache invalidation")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for verification to finish")
		}

		if tok, mmID, ok := cache.Get("u-alice"); ok {
			t.Fatalf("expected cache to remain empty after invalidation, got (%q, %q)", tok, mmID)
		}
		if uid, mmID, ok := cache.LookupByToken("tok-1"); ok {
			t.Fatalf("expected LookupByToken to remain empty after invalidation, got (%q, %q)", uid, mmID)
		}
	})

	t.Run("invalidation generation floor remains fail-closed across bounded eviction", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		snap := cache.InvalidationSeq()
		cache.Delete("u-target")
		for i := 0; i < mmCredsCacheMax+16; i++ {
			cache.Delete("u-other-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String())
		}
		if cache.SetIfUnchanged("u-target", "tok-1", mm1, snap) {
			t.Fatal("expected SetIfUnchanged to fail closed even after u-target was evicted from invalidatedAt map")
		}
		if _, _, ok := cache.Get("u-target"); ok {
			t.Fatal("expected u-target not to be cached after invalidation floor advanced")
		}
	})

	t.Run("DeleteIfToken atomically fences overlapping stalled FindUserByMattermostUserID write", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		var revoked atomic.Bool

		overlapMMClient := &http.Client{
			Transport: wsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if r.URL.Path == "/api/v4/users/me" && r.Header.Get("Authorization") == "Bearer tok-1" && !revoked.Load() {
					rec.Header().Set("Content-Type", "application/json")
					_, _ = rec.WriteString(`{"id":"` + mm1 + `","delete_at":0}`)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusUnauthorized)
				return rec.Result(), nil
			}),
		}

		inFind := make(chan struct{})
		releaseFind := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFind) }) }
		t.Cleanup(release)

		store := &hookChallengeStore{
			getUser: func(_ context.Context, _ string) (*platformstate.PlatformUserRecord, error) {
				return nil, nil
			},
			findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
				close(inFind)
				<-releaseFind
				return &platformstate.PlatformUserRecord{
					UID:              "u-alice",
					MattermostUserID: &mm1,
				}, nil
			},
		}

		verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, overlapMMClient)
		errCh := make(chan error, 1)
		go func() {
			_, err := verifyUser(t.Context(), "tok-1")
			errCh <- err
		}()

		select {
		case <-inFind:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for FindUserByMattermostUserID to start")
		}

		// Populate cache with tok-1, then revoke tok-1 in Mattermost so a concurrent verification
		// hits 401 and removes tok-1 via DeleteIfToken.
		cache.Set("u-alice", "tok-1", mm1)
		revoked.Store(true)
		if _, err := verifyUser(t.Context(), "tok-1"); err == nil {
			t.Fatal("expected revoked tok-1 check to fail")
		}
		if _, _, ok := cache.Get("u-alice"); ok {
			t.Fatal("expected DeleteIfToken to evict revoked tok-1")
		}

		// Resume the earlier stalled FindUserByMattermostUserID; DeleteIfToken's invalidation generation must fence it.
		release()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected earlier stalled verification to fail after DeleteIfToken evicted tok-1")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for earlier verification")
		}
		if tok, mmID, ok := cache.Get("u-alice"); ok {
			t.Fatalf("expected cache to remain empty after DeleteIfToken fenced stalled write, got (%q, %q)", tok, mmID)
		}
	})

	t.Run("invalidation during Mattermost users/me HTTP lookup fences both cache-miss and cache-hit", func(t *testing.T) {
		for _, warmCache := range []bool{false, true} {
			name := "cache_miss"
			if warmCache {
				name = "cache_hit"
			}
			t.Run(name, func(t *testing.T) {
				cache := NewMMCredsCache(nil)
				if warmCache {
					cache.Set("u-alice", "tok-1", mm1)
				}

				inHTTP := make(chan struct{})
				releaseHTTP := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseHTTP) }) }
				t.Cleanup(release)

				blockingMMClient := &http.Client{
					Transport: wsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						close(inHTTP)
						<-releaseHTTP
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = rec.WriteString(`{"id":"` + mm1 + `","delete_at":0}`)
						return rec.Result(), nil
					}),
				}

				store := &hookChallengeStore{
					getUser: func(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
						return &platformstate.PlatformUserRecord{UID: uid, MattermostUserID: &mm1}, nil
					},
					findMM: func(_ context.Context, _ string) (*platformstate.PlatformUserRecord, error) {
						return &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &mm1}, nil
					},
				}

				verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, blockingMMClient)
				errCh := make(chan error, 1)
				go func() {
					_, err := verifyUser(t.Context(), "tok-1")
					errCh <- err
				}()

				select {
				case <-inHTTP:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for /api/v4/users/me HTTP call")
				}

				// Invalidate u-alice while /api/v4/users/me is still in flight.
				cache.Delete("u-alice")
				if warmCache {
					// Even if another operation repopulates the cache before /users/me finishes,
					// the pre-HTTP snapSeq must still fence this in-flight request.
					cache.Set("u-alice", "tok-1", mm1)
				}
				release()

				select {
				case err := <-errCh:
					if err == nil {
						t.Fatalf("expected %s verification to fail when invalidated during /users/me", name)
					}
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for verification")
				}
				if !warmCache {
					if tok, mmID, ok := cache.Get("u-alice"); ok {
						t.Fatalf("expected cache to remain empty after HTTP-window invalidation, got (%q, %q)", tok, mmID)
					}
				}
			})
		}
	})

	t.Run("reverse lookup inactive or mismatched user invalidates cached credentials", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  *platformstate.PlatformUserRecord
		}{
			{
				name: "suspended user on reverse lookup",
				rec: &platformstate.PlatformUserRecord{
					UID:              "u-alice",
					MattermostUserID: &mm1,
					AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"},
				},
			},
			{
				name: "mismatched MattermostUserID on reverse lookup",
				rec: &platformstate.PlatformUserRecord{
					UID:              "u-alice",
					MattermostUserID: &mm2,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cache := NewMMCredsCache(nil)
				cache.Set("u-alice", "tok-cached-old", mm1)
				seqBefore := cache.InvalidationSeq()

				store := &hookChallengeStore{
					getUser: func(_ context.Context, _ string) (*platformstate.PlatformUserRecord, error) {
						return nil, nil
					},
					findMM: func(_ context.Context, _ string) (*platformstate.PlatformUserRecord, error) {
						return tc.rec, nil
					},
				}

				// Present uncached tok-1 so verifier hits reverse-lookup FindUserByMattermostUserID.
				verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
				if _, err := verifyUser(t.Context(), "tok-1"); err == nil {
					t.Fatalf("expected reverse lookup failure for %s", tc.name)
				}
				if tok, mmID, ok := cache.Get("u-alice"); ok {
					t.Fatalf("expected cached credentials evicted on reverse lookup failure, got (%q, %q)", tok, mmID)
				}
				if !cache.IsInvalidatedSince("u-alice", seqBefore) {
					t.Fatal("expected invalidation generation to advance for u-alice on reverse lookup failure")
				}
			})
		}
	})
}

func TestMattermostWSRejectedChallengeDoesNotMutateOtherUsersCache(t *testing.T) {
	aliceMM := "mmalice1000000000000000001"
	bobMM := "mmbob000000000000000000002"

	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{
		UID:              "u-alice",
		MattermostUserID: &aliceMM,
	}
	store.users["u-bob"] = &platformstate.PlatformUserRecord{
		UID:              "u-bob",
		MattermostUserID: &bobMM,
	}

	mmClient := mmUsersMeClient(map[string]string{"alice-uncached-pat": aliceMM, "bob-uncached-pat": bobMM}, nil)

	var upstreamWG sync.WaitGroup
	upConnected := make(chan struct{}, 4)
	var relayedMu sync.Mutex
	var relayed []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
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
	// Bob already has cached credentials; a rejected challenge on Alice's connection must NOT overwrite them.
	cache.Set("u-bob", "bob-cached-pat", bobMM)

	var rejectExtraCheck atomic.Bool
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		Store:          store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "alice-oidc" {
				return middleware.AuthUser{UID: "u-alice"}, nil
			}
			return middleware.AuthUser{}, errors.New("invalid oidc")
		},
		VerifyAuthChallengeUser: NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient),
		VerifyAuthChallenge: func(_ context.Context, _ string) error {
			if rejectExtraCheck.Load() {
				return errors.New("secondary verifier rejected")
			}
			return nil
		},
	})
	t.Cleanup(proxy.Close)

	waitUp := func() {
		t.Helper()
		select {
		case <-upConnected:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upstream connection")
		}
	}

	// 1. Alice sends Bob's valid uncached PAT -> rejected 1008 and Bob's existing cached creds stay untouched.
	c1, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial c1 failed: %v", err)
	}
	waitUp()
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := c1.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"bob-uncached-pat"}}`)); err != nil {
		t.Fatalf("write c1 failed: %v", err)
	}
	_, _, err = c1.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
		t.Fatalf("expected CloseError(1008) on cross-user challenge, got %v", err)
	}
	_ = c1.Close()

	if tok, mmID, ok := cache.Get("u-bob"); !ok || tok != "bob-cached-pat" || mmID != bobMM {
		t.Fatalf("expected Bob's cached creds untouched (bob-cached-pat, %s), got (%q, %q, %v)", bobMM, tok, mmID, ok)
	}
	if uid, _, ok := cache.LookupByToken("bob-uncached-pat"); ok {
		t.Fatalf("expected rejected bob-uncached-pat not to be cached, found uid=%q", uid)
	}

	// 2. Alice sends Alice's valid uncached PAT while secondary VerifyAuthChallenge rejects -> not published to cache.
	rejectExtraCheck.Store(true)
	c2, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial c2 failed: %v", err)
	}
	waitUp()
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := c2.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"alice-uncached-pat"}}`)); err != nil {
		t.Fatalf("write c2 failed: %v", err)
	}
	_, _, err = c2.ReadMessage()
	ce = nil
	if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
		t.Fatalf("expected CloseError(1008) when secondary challenge verifier rejects, got %v", err)
	}
	_ = c2.Close()

	if tok, mmID, ok := cache.Get("u-alice"); ok {
		t.Fatalf("expected Alice's token not cached when secondary verifier failed, got (%q, %q)", tok, mmID)
	}

	waitProxyClose(t, proxy)
	upstreamWG.Wait()

	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 0 {
		t.Fatalf("expected 0 relayed frames for rejected challenges, got %v", relayed)
	}
}

func TestMattermostWSUpgradeAuthWithoutChallengeVerifiersEnforcesChallengeBinding(t *testing.T) {
	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{UID: "u-alice"}

	var upstreamWG sync.WaitGroup
	var upstreamDials atomic.Int32
	upConnected := make(chan struct{}, 8)
	var relayedMu sync.Mutex
	var relayed []recordedWSFrame
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
		conn, err := ws.Upgrade(w, r, ws.DefaultMaxPayload)
		if err != nil {
			return
		}
		defer conn.Close()
		upConnected <- struct{}{}
		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			relayedMu.Lock()
			relayed = append(relayed, recordedWSFrame{op: op, data: append([]byte(nil), data...)})
			relayedMu.Unlock()
			_ = conn.WriteText([]byte(`{"status":"OK"}`))
		}
	})

	baseDial := pipeDialHandler(t, upstream)
	countingDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		upstreamDials.Add(1)
		return baseDial(ctx, network, addr)
	}

	// 0. VerifyToken without VerifyAuthChallengeUser (or without Store) fails closed with 503 on upgrade.
	for _, tc := range []struct {
		name string
		deps MattermostWSDeps
	}{
		{
			name: "missing VerifyAuthChallengeUser",
			deps: MattermostWSDeps{
				MMInternalURL:  "http://mattermost.internal:8065",
				AllowedOrigins: []string{"https://app.example.com"},
				DialContext:    countingDial,
				Store:          store,
				VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
					if tok == "alice-oidc" {
						return middleware.AuthUser{UID: "u-alice"}, nil
					}
					return middleware.AuthUser{}, errors.New("invalid oidc")
				},
			},
		},
		{
			name: "missing Store without challenge verifiers",
			deps: MattermostWSDeps{
				MMInternalURL:  "http://mattermost.internal:8065",
				AllowedOrigins: []string{"https://app.example.com"},
				DialContext:    countingDial,
				VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
					if tok == "alice-oidc" {
						return middleware.AuthUser{UID: "u-alice"}, nil
					}
					return middleware.AuthUser{}, errors.New("invalid oidc")
				},
			},
		},
	} {
		t.Run("fail_closed_503_"+tc.name, func(t *testing.T) {
			p := NewMattermostWSProxy(tc.deps)
			defer p.Close()
			if got := wsUpgradeStatus(p, http.MethodGet, http.Header{
				"Origin":        {"https://app.example.com"},
				"Authorization": {"Bearer alice-oidc"},
			}); got != http.StatusServiceUnavailable {
				t.Fatalf("%s status=%d, want 503", tc.name, got)
			}
		})
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials for misconfigured upgrade auth, got %d", upstreamDials.Load())
	}

	// Properly configured proxy with Store + VerifyToken + VerifyAuthChallengeUser.
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		Store:          store,
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok == "alice-oidc" {
				return middleware.AuthUser{UID: "u-alice"}, nil
			}
			return middleware.AuthUser{}, errors.New("invalid oidc")
		},
		VerifyAuthChallengeUser: func(_ context.Context, tok string) (string, error) {
			if tok == "alice-pat" {
				return "u-alice", nil
			}
			return "", errors.New("unauthorized")
		},
	})
	t.Cleanup(proxy.Close)

	waitUp := func(tb testing.TB) {
		tb.Helper()
		select {
		case <-upConnected:
		case <-time.After(2 * time.Second):
			tb.Fatal("timed out waiting for upstream connection")
		}
	}

	// 1. Cross-user challenge, binary frame, and trailing garbage on upgrade-authed connection fail closed (1008).
	for _, tc := range []struct {
		name   string
		binary bool
		data   []byte
	}{
		{
			name: "cross-user authentication_challenge rejected",
			data: []byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"bob-pat"}}`),
		},
		{
			name:   "binary frame rejected on upgrade-authed connection",
			binary: true,
			data:   []byte{0x81, 0xa6, 'a', 'c', 't', 'i', 'o', 'n', 0xa4, 'p', 'i', 'n', 'g'},
		},
		{
			name: "trailing garbage challenge rejected",
			data: []byte(`{"action":"authentication_challenge","data":{"token":"bob-pat"}}` + "\ngarbage"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := dialWSHandler(t, proxy, http.Header{
				"Origin":        {"https://app.example.com"},
				"Authorization": {"Bearer alice-oidc"},
			})
			if err != nil {
				t.Fatalf("dial failed: %v", err)
			}
			defer c.Close()
			waitUp(t)
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if tc.binary {
				err = c.WriteBinary(tc.data)
			} else {
				err = c.WriteText(tc.data)
			}
			if err != nil {
				t.Fatalf("write failed: %v", err)
			}
			_, _, err = c.ReadMessage()
			var ce *ws.CloseError
			if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
				t.Fatalf("expected CloseError(1008) for %s, got %v", tc.name, err)
			}
		})
	}

	// 2. Legitimate non-challenge JSON frame still relays cleanly.
	cOK, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer alice-oidc"},
	})
	if err != nil {
		t.Fatalf("dial ok failed: %v", err)
	}
	waitUp(t)
	_ = cOK.SetReadDeadline(time.Now().Add(2 * time.Second))
	validPing := `{"seq":1,"action":"ping"}`
	if err := cOK.WriteText([]byte(validPing)); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	if _, data, err := cOK.ReadMessage(); err != nil || string(data) != `{"status":"OK"}` {
		t.Fatalf("expected OK for valid ping, got (%q, %v)", data, err)
	}
	_ = cOK.WriteClose(1000, "done")
	_ = cOK.Close()

	waitProxyClose(t, proxy)
	upstreamWG.Wait()

	relayedMu.Lock()
	defer relayedMu.Unlock()
	if len(relayed) != 1 || relayed[0].op != ws.OpText || string(relayed[0].data) != validPing {
		t.Fatalf("expected only valid JSON ping relayed upstream, got %+v", relayed)
	}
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

func waitChan(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestMattermostWSEmptyCacheConcurrent200Vs401TokenRevocationRace(t *testing.T) {
	mm1, mm2 := "mmalice1000000000000000001", "mmbob000000000000000000002"
	cache := NewMMCredsCache(nil)
	var tok1Revoked atomic.Bool
	mmClient := mmUsersMeClient(map[string]string{"tok-1": mm1, "tok-2": mm2}, func(tok string) bool {
		return tok == "tok-1" && tok1Revoked.Load()
	})

	inFind1, releaseFind1 := make(chan struct{}), make(chan struct{})
	inFind2, releaseFind2 := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(releaseFind1); close(releaseFind2) }) }
	t.Cleanup(releaseAll)

	store := &hookChallengeStore{
		getUser: func(context.Context, string) (*platformstate.PlatformUserRecord, error) { return nil, nil },
		findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
			switch mmUserID {
			case mm1:
				close(inFind1)
				<-releaseFind1
				return &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &mm1}, nil
			case mm2:
				close(inFind2)
				<-releaseFind2
				return &platformstate.PlatformUserRecord{UID: "u-bob", MattermostUserID: &mm2}, nil
			}
			return nil, nil
		},
	}

	verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
	errCh1, errCh3 := make(chan error, 1), make(chan error, 1)
	go func() { _, err := verifyUser(t.Context(), "tok-1"); errCh1 <- err }()
	go func() { _, err := verifyUser(t.Context(), "tok-2"); errCh3 <- err }()
	waitChan(t, inFind1, "check 1 pause")
	waitChan(t, inFind2, "check 3 pause")

	// Revoke tok-1 on an empty cache: check 2's 401 must record per-token invalidation.
	tok1Revoked.Store(true)
	if _, err := verifyUser(t.Context(), "tok-1"); err == nil {
		t.Fatal("expected check 2 for revoked tok-1 to fail")
	}
	releaseAll()

	if err := <-errCh1; err == nil {
		t.Fatal("expected check 1 to fail after empty-cache 401 revocation")
	}
	if _, _, ok := cache.Get("u-alice"); ok {
		t.Fatal("expected revoked tok-1 not cached")
	}
	if err := <-errCh3; err != nil {
		t.Fatalf("expected unrelated tok-2 to succeed, got %v", err)
	}
	if tok, mmID, ok := cache.Get("u-bob"); !ok || tok != "tok-2" || mmID != mm2 {
		t.Fatalf("expected tok-2 cached for u-bob, got (%q, %q, %v)", tok, mmID, ok)
	}

	bounded := NewMMCredsCache(nil)
	snap := bounded.InvalidationSeq()
	bounded.InvalidateToken("tok-evict-target")
	for i := 0; i < mmCredsCacheMax+16; i++ {
		bounded.InvalidateToken("tok-other-" + strconv.Itoa(i))
	}
	if bounded.SetIfUnchanged("u-alice", "tok-evict-target", mm1, snap) || !bounded.IsTokenInvalidatedSince("tok-evict-target", snap) {
		t.Fatal("expected bounded per-token invalidation floor to fail closed")
	}
}

func TestMattermostWSCacheHitInstallsDeferredUIDInvalidationGuardDuringSecondVerifier(t *testing.T) {
	aliceMM := "mmalice1000000000000000001"
	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &aliceMM}
	cache := NewMMCredsCache(nil)
	cache.Set("u-alice", "alice-cached-pat", aliceMM)

	inSecond, releaseSecond := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	t.Cleanup(release)

	var upstreamDials atomic.Int32
	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			upstreamDials.Add(1)
			return nil, errors.New("unexpected upstream dial")
		},
		VerifyAuthChallengeUser: NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmUsersMeClient(map[string]string{"alice-cached-pat": aliceMM}, nil)),
		VerifyAuthChallenge: func(context.Context, string) error {
			close(inSecond)
			<-releaseSecond
			return nil
		},
	})
	t.Cleanup(proxy.Close)

	client, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer client.Close()
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := client.WriteText([]byte(`{"seq":1,"action":"authentication_challenge","data":{"token":"alice-cached-pat"}}`)); err != nil {
		t.Fatalf("write challenge failed: %v", err)
	}
	waitChan(t, inSecond, "second verifier")
	cache.Invalidate("u-alice")
	release()

	_, _, err = client.ReadMessage()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
		t.Fatalf("expected CloseError(1008), got %v", err)
	}
	waitProxyClose(t, proxy)
	if upstreamDials.Load() != 0 {
		t.Fatalf("expected 0 upstream dials, got %d", upstreamDials.Load())
	}
}

func TestMattermostWSChallengeOnlyStripsUnverifiedUpstreamAuthHeaders(t *testing.T) {
	var upstreamWG sync.WaitGroup
	var mu sync.Mutex
	var gotAuth, gotCookie string
	var relayed []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()
		mu.Lock()
		gotAuth, gotCookie = r.Header.Get("Authorization"), r.Header.Get("Cookie")
		mu.Unlock()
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
			mu.Lock()
			relayed = append(relayed, string(data))
			mu.Unlock()
			_ = conn.WriteText([]byte(`{"event":"hello"}`))
		}
	})

	proxy := NewMattermostWSProxy(MattermostWSDeps{
		MMInternalURL:  "http://mattermost.internal:8065",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext:    pipeDialHandler(t, upstream),
		VerifyAuthChallenge: func(_ context.Context, tok string) error {
			if tok == "alice-valid-pat" {
				return nil
			}
			return errors.New("unauthorized")
		},
	})
	t.Cleanup(proxy.Close)

	client, err := dialWSHandler(t, proxy, http.Header{
		"Origin":        {"https://app.example.com"},
		"Authorization": {"Bearer bob-mismatched-header-pat"},
		"Cookie":        {"MMAUTHTOKEN=bob-mismatched-cookie-pat"},
	})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	challenge := `{"seq":1,"action":"authentication_challenge","data":{"token":"alice-valid-pat"}}`
	if err := client.WriteText([]byte(challenge)); err != nil {
		t.Fatalf("write challenge failed: %v", err)
	}
	if _, data, err := client.ReadMessage(); err != nil || string(data) != `{"event":"hello"}` {
		t.Fatalf("expected hello, got (%q, %v)", data, err)
	}
	_ = client.WriteClose(1000, "done")
	_ = client.Close()

	waitProxyClose(t, proxy)
	upstreamWG.Wait()
	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "" || gotCookie != "" {
		t.Fatalf("expected auth headers stripped, got auth=%q cookie=%q", gotAuth, gotCookie)
	}
	if len(relayed) != 1 || relayed[0] != challenge {
		t.Fatalf("expected only verified challenge relayed, got %v", relayed)
	}
}

func TestMattermostWSStaleMMIDRotationRepairsOnFirstAttemptWhileFencingExternalRevocation(t *testing.T) {
	oldMM, newMM := "mmaliceold0000000000000001", "mmalicenew0000000000000002"
	mmClient := mmUsersMeClient(map[string]string{"alice-pat": newMM}, nil)

	t.Run("repairs stale MM ID on first attempt and fences pre-eviction reader", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		cache.Set("u-alice", "alice-pat", oldMM)
		preEvictSnap := cache.InvalidationSeq()

		store := newFakePublicStore()
		store.users["u-alice"] = &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &newMM}
		verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
		if uid, err := verifyUser(t.Context(), "alice-pat"); err != nil || uid != "u-alice" {
			t.Fatalf("expected first-attempt repair to succeed, got (%q, %v)", uid, err)
		}
		if tok, mmID, ok := cache.Get("u-alice"); !ok || tok != "alice-pat" || mmID != newMM {
			t.Fatalf("expected repaired cache (alice-pat, %s), got (%q, %q, %v)", newMM, tok, mmID, ok)
		}
		if cache.SetIfUnchanged("u-alice", "alice-pat", oldMM, preEvictSnap) {
			t.Fatal("expected EvictStaleToken to fence pre-eviction reader from re-caching stale token")
		}
	})

	t.Run("external UID invalidation during stale-MM-ID repair fails closed", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		cache.Set("u-alice", "alice-pat", oldMM)
		inFind, releaseFind := make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(releaseFind) }) }
		t.Cleanup(release)

		store := &hookChallengeStore{
			getUser: func(context.Context, string) (*platformstate.PlatformUserRecord, error) {
				return &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &newMM}, nil
			},
			findMM: func(_ context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
				if mmUserID == newMM {
					close(inFind)
					<-releaseFind
					return &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &newMM}, nil
				}
				return nil, nil
			},
		}
		verifyUser := NewMattermostWSChallengeUserVerifier("http://mattermost.internal:8065", cache, store, mmClient)
		errCh := make(chan error, 1)
		go func() { _, err := verifyUser(t.Context(), "alice-pat"); errCh <- err }()
		waitChan(t, inFind, "FindUserByMattermostUserID")
		cache.Invalidate("u-alice")
		release()
		if err := <-errCh; err == nil {
			t.Fatal("expected external UID invalidation during repair to fail closed")
		}
		if _, _, ok := cache.Get("u-alice"); ok {
			t.Fatal("expected cache empty after external UID invalidation")
		}
	})
}

func TestMattermostWSChallengeVerifierBindsConnectionIdentity(t *testing.T) {
	aliceMM, bobMM := "mmalice1000000000000000001", "mmbob000000000000000000002"
	store := newFakePublicStore()
	store.users["u-alice"] = &platformstate.PlatformUserRecord{UID: "u-alice", MattermostUserID: &aliceMM}
	store.users["u-bob"] = &platformstate.PlatformUserRecord{UID: "u-bob", MattermostUserID: &bobMM}

	runTwoChallengeTest := func(t *testing.T, verifier func(context.Context, string) error, secondChallenge string) {
		t.Helper()
		var upstreamWG sync.WaitGroup
		var mu sync.Mutex
		var relayed []string
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamWG.Add(1)
			defer upstreamWG.Done()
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
				mu.Lock()
				relayed = append(relayed, string(data))
				mu.Unlock()
				_ = conn.WriteText([]byte(`{"event":"hello"}`))
			}
		})

		proxy := NewMattermostWSProxy(MattermostWSDeps{
			MMInternalURL:       "http://mattermost.internal:8065",
			AllowedOrigins:      []string{"https://app.example.com"},
			DialContext:         pipeDialHandler(t, upstream),
			VerifyAuthChallenge: verifier,
		})
		t.Cleanup(proxy.Close)

		c, err := dialWSHandler(t, proxy, http.Header{"Origin": {"https://app.example.com"}})
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))

		aliceChallenge := `{"seq":1,"action":"authentication_challenge","data":{"token":"alice-pat"}}`
		if err := c.WriteText([]byte(aliceChallenge)); err != nil {
			t.Fatalf("write alice challenge failed: %v", err)
		}
		if _, data, err := c.ReadMessage(); err != nil || string(data) != `{"event":"hello"}` {
			t.Fatalf("expected hello for alice, got (%q, %v)", data, err)
		}
		if err := c.WriteText([]byte(secondChallenge)); err != nil {
			t.Fatalf("write second challenge failed: %v", err)
		}
		_, _, err = c.ReadMessage()
		var ce *ws.CloseError
		if !errors.As(err, &ce) || ce.Code != wsClosePolicyViolation {
			t.Fatalf("expected CloseError(1008) on second identity challenge, got %v", err)
		}
		_ = c.Close()
		waitProxyClose(t, proxy)
		upstreamWG.Wait()

		mu.Lock()
		defer mu.Unlock()
		if len(relayed) != 1 || relayed[0] != aliceChallenge {
			t.Fatalf("expected only alice challenge relayed, got %v", relayed)
		}
	}

	t.Run("NewMattermostWSChallengeVerifier rejects Bob after Alice", func(t *testing.T) {
		cache := NewMMCredsCache(nil)
		mmClient := mmUsersMeClient(map[string]string{"alice-pat": aliceMM, "bob-pat": bobMM}, nil)
		runTwoChallengeTest(t, NewMattermostWSChallengeVerifier("http://mattermost.internal:8065", cache, store, mmClient),
			`{"seq":2,"action":"authentication_challenge","data":{"token":"bob-pat"}}`)
		if _, _, ok := cache.Get("u-bob"); ok {
			t.Fatal("expected rejected Bob challenge not to populate Bob's cache entry")
		}
	})

	t.Run("custom boolean VerifyAuthChallenge rejects distinct token after first challenge", func(t *testing.T) {
		runTwoChallengeTest(t, func(_ context.Context, tok string) error {
			if tok == "alice-pat" || tok == "bob-pat" {
				return nil
			}
			return errors.New("bad")
		}, `{"seq":2,"action":"authentication_challenge","data":{"token":"bob-pat"}}`)
	})
}
