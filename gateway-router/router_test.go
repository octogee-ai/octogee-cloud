package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "tcp" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	addr   pipeAddr
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener(addr string) *pipeListener {
	return &pipeListener{
		addr:   pipeAddr(addr),
		ch:     make(chan net.Conn, 32),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

func (l *pipeListener) connect() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	default:
	}
	client, server := net.Pipe()
	select {
	case l.ch <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
}

type pipeNetwork struct {
	mu        sync.RWMutex
	listeners map[string]*pipeListener
	servers   []*http.Server
}

func newPipeNetwork(t *testing.T) *pipeNetwork {
	t.Helper()
	pn := &pipeNetwork{listeners: make(map[string]*pipeListener)}
	t.Cleanup(func() {
		pn.mu.Lock()
		srvs := append([]*http.Server(nil), pn.servers...)
		lns := make([]*pipeListener, 0, len(pn.listeners))
		for _, ln := range pn.listeners {
			lns = append(lns, ln)
		}
		pn.mu.Unlock()
		for _, ln := range lns {
			_ = ln.Close()
		}
		for _, srv := range srvs {
			_ = srv.Close()
		}
	})
	return pn
}

func (pn *pipeNetwork) listen(addr string) *pipeListener {
	ln := newPipeListener(addr)
	pn.mu.Lock()
	pn.listeners[addr] = ln
	pn.mu.Unlock()
	return ln
}

func (pn *pipeNetwork) serve(addr string, handler http.Handler) string {
	ln := pn.listen(addr)
	srv := NewHTTPServer(handler)
	pn.mu.Lock()
	pn.servers = append(pn.servers, srv)
	pn.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return addr
}

func (pn *pipeNetwork) dialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pn.mu.RLock()
	ln := pn.listeners[addr]
	pn.mu.RUnlock()
	if ln == nil {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
	return ln.connect()
}

func (pn *pipeNetwork) httpClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: pn.dialContext,
		},
	}
}

func wsAcceptKey(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

func writeWSServerTextFrame(w io.Writer, msg string) error {
	payload := []byte(msg)
	var hdr []byte
	hdr = append(hdr, 0x81)
	if len(payload) < 126 {
		hdr = append(hdr, byte(len(payload)))
	} else {
		hdr = append(hdr, 126, byte(len(payload)>>8), byte(len(payload)))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func writeWSClientTextFrame(w io.Writer, msg string) error {
	payload := []byte(msg)
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	var hdr []byte
	hdr = append(hdr, 0x81)
	if len(payload) < 126 {
		hdr = append(hdr, 0x80|byte(len(payload)))
	} else {
		hdr = append(hdr, 0x80|126, byte(len(payload)>>8), byte(len(payload)))
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(masked)
	return err
}

func readWSFrame(r io.Reader, expectMasked bool) (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	if masked != expectMasked {
		return 0, nil, fmt.Errorf("masked=%v, want %v", masked, expectMasked)
	}
	length := uint64(hdr[1] & 0x7f)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

func TestIsValidGatewayID(t *testing.T) {
	valid := []string{"a", "1", "walter", "walter-blue", "fixture-m-42e59213", strings.Repeat("a", 32)}
	for _, id := range valid {
		if !IsValidGatewayID(id) {
			t.Fatalf("expected valid gateway id %q", id)
		}
	}
	invalid := []string{"", "Walter", "-walter", "walter-", "walter_blue", "walter.blue", strings.Repeat("a", 33)}
	for _, id := range invalid {
		if IsValidGatewayID(id) {
			t.Fatalf("expected invalid gateway id %q", id)
		}
	}
}

func TestResolveGatewaySurfaceTargetMapsPublicApiPaths(t *testing.T) {
	got, ok := ResolveGatewaySurfaceTarget("/g/walter-green/byosub/health?probe=1", "octogee", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if got.GatewayID != "walter-green" || got.Revision != nil || got.Surface != "api" ||
		got.Origin != "http://gateway-edge-walter-green.octogee.svc.cluster.local:3001" ||
		got.Path != "/api/g/walter-green/byosub/health?probe=1" {
		t.Fatalf("unexpected target: %+v", got)
	}
}

func TestResolveGatewaySurfaceTargetPreservesDashboardLaunchAssetAndWsShape(t *testing.T) {
	for _, ns := range []string{"staging", "octogee"} {
		for _, suffix := range []string{"openclaw/launch/opaque-ticket", "openclaw/assets/app.js?build=1", "openclaw"} {
			got, ok := ResolveGatewaySurfaceTarget("/g/walter/"+suffix, ns, nil)
			if !ok {
				t.Fatalf("expected match for %s", suffix)
			}
			if got.GatewayID != "walter" || got.Surface != "api" || got.Path != "/api/g/walter/"+suffix {
				t.Fatalf("unexpected target for %s: %+v", suffix, got)
			}
		}
	}
}

func TestPublicGatewayPathShape(t *testing.T) {
	for _, path := range []string{"openclaw/", "openclaw/assets/my%20icon.svg", "workspace/files?path=docs%2Fwelcome.md", "workspace/files?path=notes%2Etxt"} {
		target, ok := ResolveGatewaySurfaceTarget("/g/fixture/"+path, "local", nil)
		if !ok || target.Path != "/api/g/fixture/"+path {
			t.Errorf("public path %q changed", path)
		}
	}
	for _, component := range []string{"", "%2e", "%2E", "%2f", "%2F", "%5c", "%5C", `\`} {
		if validGatewayTail([]string{"openclaw", "assets", component, "image.png"}) {
			t.Errorf("accepted ambiguous asset segment %q", component)
		}
	}
}

func TestResolveGatewaySurfaceTargetNeverSelectsPreviewOrigin(t *testing.T) {
	got, ok := ResolveGatewaySurfaceTarget("/g/walter-green/a1b2c3d4e5f6/", "staging", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if got.Origin != "http://gateway-edge-walter-green.staging.svc.cluster.local:3001" ||
		got.Path != "/api/g/walter-green/a1b2c3d4e5f6/" {
		t.Fatalf("unexpected target: %+v", got)
	}
}

func TestResolveGatewaySurfaceTargetRejectsNonLocalityAndMalformedIds(t *testing.T) {
	rejected := []string{
		"/api/workspace/git",
		"/g/Walter/byosub/health",
		"/g/../token",
		"/g/%ZZ/byosub/health",
		"/g/walter/internal/openclaw/agent-control/callback",
		"/g/walter/r/3/internal/openclaw/agent-control/callback",
		"/g/walter/%69nternal/openclaw/agent-control/callback",
		"/g/walter/%2569nternal/openclaw/agent-control/callback",
	}
	for _, raw := range rejected {
		if got, ok := ResolveGatewaySurfaceTarget(raw, "octogee", nil); ok {
			t.Fatalf("expected %q to be rejected, got %+v", raw, got)
		}
	}
}

func TestResolveGatewaySurfaceTargetRevisionPinnedAddressForm(t *testing.T) {
	got, ok := ResolveGatewaySurfaceTarget("/g/default/r/7/byosub/health?probe=1", "octogee", nil)
	if !ok || got.InvalidRevision || got.Revision == nil || *got.Revision != 7 ||
		got.Origin != "http://gateway-edge-default.octogee.svc.cluster.local:3001" ||
		got.Path != "/api/g/default/byosub/health?probe=1" {
		t.Fatalf("unexpected pinned target: ok=%v %+v", ok, got)
	}

	svc, ok := ResolveGatewaySurfaceTarget("/g/default/byosub/health", "octogee", nil)
	if !ok || svc.Revision != nil || svc.Path != "/api/g/default/byosub/health" {
		t.Fatalf("unexpected service target: ok=%v %+v", ok, svc)
	}

	for _, invalidRev := range []string{
		"/g/default/r/0/x",
		"/g/default/r/abc/x",
		"/g/default/r/-1/x",
		"/g/default/r",
		"/g/default/r/",
		"/g/default/r/07/x",
	} {
		res, ok := ResolveGatewaySurfaceTarget(invalidRev, "octogee", nil)
		if !ok || !res.InvalidRevision {
			t.Fatalf("expected InvalidRevision for %q, got ok=%v %+v", invalidRev, ok, res)
		}
	}

	reports, ok := ResolveGatewaySurfaceTarget("/g/default/reports/health", "octogee", nil)
	if !ok || reports.InvalidRevision || reports.Revision != nil || reports.Path != "/api/g/default/reports/health" {
		t.Fatalf("reports segment must not reserve r prefix: ok=%v %+v", ok, reports)
	}
}

func TestRouterRetiredPinnedAddressingAnswersRevisionGoneWithoutDialing(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://never-dial:1" },
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("must never dial upstream for retired revision")
			return nil, nil
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/default/r/7/preview/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("expected 404, got %d", res.StatusCode)
	}
	var payload map[string]any
	_ = json.NewDecoder(res.Body).Decode(&payload)
	if payload["error"] != "revision_gone" || payload["gatewayId"] != "default" || payload["revision"] != float64(7) {
		t.Fatalf("unexpected payload: %v", payload)
	}
	val, hasKey := payload["currentRevisionId"]
	if !hasKey || val != nil {
		t.Fatalf("expected currentRevisionId: null, got %v (present=%v)", val, hasKey)
	}
}

func TestRouterRejectsMalformedPinnedRevisionWith400InvalidRevision(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://never-dial:1" },
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("must never dial upstream for invalid_revision")
			return nil, nil
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/default/r")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatalf("expected 400, got %d", res.StatusCode)
	}
	var payload map[string]any
	_ = json.NewDecoder(res.Body).Decode(&payload)
	if payload["error"] != "invalid_revision" {
		t.Fatalf("unexpected payload: %v", payload)
	}

	wsConn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()
	_, _ = io.WriteString(wsConn, "GET /g/default/r HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	raw, _ := io.ReadAll(wsConn)
	if !strings.HasPrefix(string(raw), "HTTP/1.1 400 Bad Request\r\n") {
		t.Fatalf("expected 400 WS reject, got %q", string(raw))
	}
}

func TestRouterProxiesApiHttpRequestsWithInternalApiGPrefix(t *testing.T) {
	netSim := newPipeNetwork(t)
	var seenMethod, seenURL, seenBody, seenHeader string
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenMethod = r.Method
		seenURL = r.URL.RequestURI()
		seenBody = string(b)
		seenHeader = r.Header.Get("X-Router-Test")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest("POST", "http://"+routerAddr+"/g/walter-blue/byosub/health", strings.NewReader("hello"))
	req.Host = "api.example.com"
	req.Header.Set("X-Router-Test", "kept")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()

	if res.StatusCode != 201 || string(body) != `{"ok":true}` {
		t.Fatalf("status=%d body=%q", res.StatusCode, string(body))
	}
	if seenMethod != "POST" || seenURL != "/api/g/walter-blue/byosub/health" || seenBody != "hello" || seenHeader != "kept" {
		t.Fatalf("upstream saw method=%q url=%q body=%q header=%q", seenMethod, seenURL, seenBody, seenHeader)
	}
}

func TestRouterPreservesEscapedFilenameDots(t *testing.T) {
	netSim := newPipeNetwork(t)
	upstream := netSim.serve("assets:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.RequestURI)
	}))
	router := NewRouter(RouterOptions{
		Namespace: "fixture", TargetOriginForGateway: func(string, string) string { return "http://" + upstream },
		DialContext: netSim.dialContext,
	})
	host := netSim.serve("router:3001", router)
	client := netSim.httpClient()
	for _, asset := range []string{"reports/v1%2E2.json", "openclaw/assets/icon%2esvg?ref=assets%2Fmain"} {
		res, err := client.Get("http://" + host + "/g/fixture/" + asset)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || string(body) != "/api/g/fixture/"+asset {
			t.Fatalf("asset %q: status %d, upstream URI %q, error %v", asset, res.StatusCode, body, err)
		}
	}
}

func TestRouterStreamsResponseWithoutBufferingAndPreservesMultiValueHeaders(t *testing.T) {
	netSim := newPipeNetwork(t)
	secondChunkGate := make(chan struct{})
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "a=1; Path=/")
		w.Header().Add("Set-Cookie", "b=2; Path=/")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "chunk1\n")
		http.NewResponseController(w).Flush()
		<-secondChunkGate
		_, _ = io.WriteString(w, "chunk2\n")
	}))

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/walter/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if cookies := res.Header.Values("Set-Cookie"); len(cookies) != 2 {
		t.Fatalf("expected 2 Set-Cookie headers, got %v", cookies)
	}

	reader := bufio.NewReader(res.Body)
	line1, err := reader.ReadString('\n')
	if err != nil || line1 != "chunk1\n" {
		t.Fatalf("expected immediate first chunk, got %q err=%v", line1, err)
	}
	close(secondChunkGate)
	line2, err := reader.ReadString('\n')
	if err != nil || line2 != "chunk2\n" {
		t.Fatalf("expected second chunk, got %q err=%v", line2, err)
	}
}

func TestRouterAnswersTyped502WhenUpstreamAcceptsSocketButNeverResponds(t *testing.T) {
	netSim := newPipeNetwork(t)
	silentLn := netSim.listen("silent:3001")
	var heldConns []net.Conn
	var heldMu sync.Mutex
	go func() {
		for {
			c, err := silentLn.Accept()
			if err != nil {
				return
			}
			heldMu.Lock()
			heldConns = append(heldConns, c)
			heldMu.Unlock()
		}
	}()
	t.Cleanup(func() {
		heldMu.Lock()
		for _, c := range heldConns {
			_ = c.Close()
		}
		heldMu.Unlock()
	})

	var logMu sync.Mutex
	var logged []struct {
		msg  string
		meta map[string]any
	}
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://silent:3001" },
		UpstreamIdleTimeout:    100 * time.Millisecond,
		DialContext:            netSim.dialContext,
		Log: func(msg string, meta map[string]any) {
			logMu.Lock()
			logged = append(logged, struct {
				msg  string
				meta map[string]any
			}{msg, meta})
			logMu.Unlock()
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	start := time.Now()
	res, err := client.Get("http://" + routerAddr + "/g/fixture-m-42e59213/workspace/github/repos")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 502 {
		t.Fatalf("expected 502, got %d", res.StatusCode)
	}
	var payload map[string]any
	_ = json.NewDecoder(res.Body).Decode(&payload)
	if payload["error"] != "gateway upstream unavailable" || payload["reason"] != "gateway_timeout" ||
		payload["gatewayId"] != "fixture-m-42e59213" || payload["surface"] != "api" {
		t.Fatalf("unexpected payload: %v", payload)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}
	logMu.Lock()
	defer logMu.Unlock()
	if len(logged) == 0 || logged[0].msg != "[gateway-router] upstream HTTP proxy failed" || logged[0].meta["reason"] != "gateway_timeout" {
		t.Fatalf("unexpected logs: %+v", logged)
	}
}

func TestRouterAnswersTyped502GatewayTimeoutOnHttpConnectBlackhole(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://blackhole:3001" },
		UpstreamConnectTimeout: 60 * time.Millisecond,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/walter-blue/byosub/health")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 502 {
		t.Fatalf("expected 502, got %d", res.StatusCode)
	}
	var payload map[string]any
	_ = json.NewDecoder(res.Body).Decode(&payload)
	if payload["reason"] != "gateway_timeout" {
		t.Fatalf("expected gateway_timeout, got %v", payload)
	}
}

func TestRouterNamesRefusedUpstreamAsUnreachableInTyped502(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://closed-port:1" },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/walter-blue/byosub/health")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 502 {
		t.Fatalf("expected 502, got %d", res.StatusCode)
	}
	var payload map[string]any
	_ = json.NewDecoder(res.Body).Decode(&payload)
	if payload["error"] != "gateway upstream unavailable" || payload["reason"] != "gateway_unreachable" {
		t.Fatalf("unexpected payload: %v", payload)
	}
}

func TestRouterNeverProxiesPreviewHostToLocalPort(t *testing.T) {
	netSim := newPipeNetwork(t)
	var seenMethod, seenURL, seenHost string
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenURL = r.URL.RequestURI()
		seenHost = r.Host
		_, _ = io.WriteString(w, "preview")
	}))
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest("GET", "http://"+routerAddr+"/g/walter-blue/ticket123/", nil)
	req.Host = "preview.example.com"
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "preview" {
		t.Fatalf("status=%d body=%q", res.StatusCode, string(body))
	}
	if seenMethod != "GET" || seenURL != "/api/g/walter-blue/ticket123/" || seenHost != upstreamAddr {
		t.Fatalf("saw method=%q url=%q host=%q", seenMethod, seenURL, seenHost)
	}
}

func TestRouterProxiesWebSocketUpgradeToSelectedGatewayService(t *testing.T) {
	netSim := newPipeNetwork(t)
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Fatalf("upstream hijack failed: %v", err)
		}
		defer conn.Close()
		accept := wsAcceptKey(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = writeWSServerTextFrame(conn, "path:"+r.URL.RequestURI())
		op, payload, err := readWSFrame(conn, true)
		if err != nil || op != 0x1 {
			return
		}
		_ = writeWSServerTextFrame(conn, string(payload))
	}))

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)

	conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("expected 101, got %d", resp.StatusCode)
	}

	_, msg1, err := readWSFrame(br, false)
	if err != nil || string(msg1) != "path:/api/g/walter-blue/mm/websocket" {
		t.Fatalf("msg1 = %q err=%v", string(msg1), err)
	}
	if err := writeWSClientTextFrame(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	_, msg2, err := readWSFrame(br, false)
	if err != nil || string(msg2) != "ping" {
		t.Fatalf("msg2 = %q err=%v", string(msg2), err)
	}
}

func TestRouterReturns404ForMalformedGatewayIdsOnHttpAndWs(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:   "octogee",
		DialContext: netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	for _, badPath := range []string{"/g/Walter/byosub/health", "/g/../token", "/g/walter/%69nternal/x"} {
		res, err := client.Get("http://" + routerAddr + badPath)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Fatalf("%s expected 404, got %d", badPath, res.StatusCode)
		}
	}

	rec := httptest.NewRecorder()
	req := &http.Request{
		Method:     "GET",
		RequestURI: "/g/%ZZ/byosub/health",
		URL:        &url.URL{Path: "/g/%ZZ/byosub/health"},
		Header:     make(http.Header),
	}
	router.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected 404 for /g/%%ZZ/..., got %d", rec.Code)
	}

	wsConn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()
	_, _ = io.WriteString(wsConn, "GET /g/Walter/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	raw, _ := io.ReadAll(wsConn)
	if !strings.HasPrefix(string(raw), "HTTP/1.1 404 Not Found\r\n") {
		t.Fatalf("expected 404 WS reject, got %q", string(raw))
	}
}

func TestRouterSocketResilienceClientDiesMidWebSocket(t *testing.T) {
	netSim := newPipeNetwork(t)
	upstreamClosed := make(chan struct{})
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _ := http.NewResponseController(w).Hijack()
		defer func() {
			_ = conn.Close()
			close(upstreamClosed)
		}()
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")))
		_, _ = io.Copy(io.Discard, conn)
	}))

	var logMu sync.Mutex
	var logs []map[string]any
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
		Log: func(msg string, meta map[string]any) {
			logMu.Lock()
			logs = append(logs, map[string]any{"msg": msg, "meta": meta})
			logMu.Unlock()
		},
	})

	routerLn := netSim.listen("router:3001")
	clientPipe, serverPipe := net.Pipe()
	faultyServerConn := &injectableReadErrConn{Conn: serverPipe}
	go func() {
		srv := NewHTTPServer(router)
		oneConnLn := &singleConnListener{conn: faultyServerConn, addr: routerLn.addr}
		_ = srv.Serve(oneConnLn)
	}()
	defer clientPipe.Close()

	_, _ = io.WriteString(clientPipe, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(clientPipe)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("expected 101, got %v %v", resp, err)
	}

	faultyServerConn.failNextRead(errors.New("read ETIMEDOUT"))
	select {
	case <-upstreamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not closed when client errored mid-WS")
	}

	logMu.Lock()
	defer logMu.Unlock()
	found := false
	for _, entry := range logs {
		meta := entry["meta"].(map[string]any)
		if strings.Contains(entry["msg"].(string), "socket error") &&
			meta["gatewayId"] == "walter-blue" &&
			meta["side"] == "client" &&
			strings.Contains(fmt.Sprint(meta["error"]), "read ETIMEDOUT") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected client socket error log, got %+v", logs)
	}
}

func TestRouterSocketResilienceUpstreamResetsMidWebSocket(t *testing.T) {
	netSim := newPipeNetwork(t)
	var upstreamConnMu sync.Mutex
	var upstreamInject *injectableReadErrConn
	upstreamReady := make(chan struct{})
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _ := http.NewResponseController(w).Hijack()
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")))
		close(upstreamReady)
	}))

	var logMu sync.Mutex
	var logs []map[string]any
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := netSim.dialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			wrapped := &injectableReadErrConn{Conn: c}
			upstreamConnMu.Lock()
			upstreamInject = wrapped
			upstreamConnMu.Unlock()
			return wrapped, nil
		},
		Log: func(msg string, meta map[string]any) {
			logMu.Lock()
			logs = append(logs, map[string]any{"msg": msg, "meta": meta})
			logMu.Unlock()
		},
	})
	routerAddr := netSim.serve("router:3001", router)

	conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("expected 101, got %v %v", resp, err)
	}

	<-upstreamReady
	upstreamConnMu.Lock()
	inj := upstreamInject
	upstreamConnMu.Unlock()
	inj.failNextRead(syscall.ECONNRESET)

	clientClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, br)
		close(clientClosed)
	}()
	select {
	case <-clientClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("client was not closed when upstream reset mid-WS")
	}

	logMu.Lock()
	defer logMu.Unlock()
	found := false
	for _, entry := range logs {
		meta := entry["meta"].(map[string]any)
		if strings.Contains(entry["msg"].(string), "socket error") && meta["gatewayId"] == "walter-blue" && meta["side"] == "upstream" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected upstream socket error log, got %+v", logs)
	}
}

type singleConnListener struct {
	once sync.Once
	conn net.Conn
	addr net.Addr
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return c, nil
	}
	return nil, net.ErrClosed
}
func (l *singleConnListener) Close() error   { return nil }
func (l *singleConnListener) Addr() net.Addr { return l.addr }

type injectableReadErrConn struct {
	net.Conn
	mu     sync.Mutex
	err    error
	closed bool
}

func (c *injectableReadErrConn) failNextRead(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	_ = c.Conn.SetReadDeadline(time.Now())
}

func (c *injectableReadErrConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	injected := c.err
	c.mu.Unlock()
	if injected != nil {
		return 0, injected
	}
	return n, err
}

func TestRouterSocketResilienceAbortsPendingUpgradeWhenClientDies(t *testing.T) {
	netSim := newPipeNetwork(t)
	upstreamSawRequest := make(chan struct{})
	upstreamClosed := make(chan struct{})
	ln := netSim.listen("upstream:3001")
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() {
			_ = conn.Close()
			close(upstreamClosed)
		}()
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		close(upstreamSawRequest)
		_, _ = io.Copy(io.Discard, conn)
	}()

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://upstream:3001" },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)

	conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")

	<-upstreamSawRequest
	_ = conn.Close()

	select {
	case <-upstreamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("pending upstream upgrade was not aborted when client died")
	}
}

func TestRouterSocketResilienceSurvivesUpstreamResetMidHttpResponse(t *testing.T) {
	netSim := newPipeNetwork(t)
	ln := netSim.listen("upstream:3001")
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\npartial")
		time.Sleep(20 * time.Millisecond)
		_ = conn.Close()
	}()

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://upstream:3001" },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/walter-blue/byosub/health")
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(res.Body)
	res.Body.Close()
	if readErr == nil {
		t.Fatal("expected truncated body error on mid-stream upstream close")
	}

	health, err := client.Get("http://" + routerAddr + "/health")
	if err != nil {
		t.Fatal(err)
	}
	health.Body.Close()
	if health.StatusCode != 200 {
		t.Fatalf("expected router to stay healthy, got %d", health.StatusCode)
	}
}

func TestRouterStripsHopByHopAndConnectionHeadersAndPreservesXFF(t *testing.T) {
	netSim := newPipeNetwork(t)
	var seen map[string]string
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = map[string]string{
			"kept":       r.Header.Get("X-Router-Test"),
			"proxyAuth":  r.Header.Get("Proxy-Authorization"),
			"hopCustom":  r.Header.Get("X-Hop-Secret"),
			"xff":        r.Header.Get("X-Forwarded-For"),
			"connection": r.Header.Get("Connection"),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest("GET", "http://"+routerAddr+"/g/default/workspace/git/status", nil)
	req.Host = "api.example.com"
	req.Header.Set("X-Router-Test", "kept")
	req.Header.Set("Proxy-Authorization", "forged")
	req.Header.Set("Connection", "X-Hop-Secret")
	req.Header.Set("X-Hop-Secret", "drop-me")
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9, 130.211.0.10")

	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", res.StatusCode)
	}
	if seen["kept"] != "kept" || seen["proxyAuth"] != "" || seen["hopCustom"] != "" ||
		seen["xff"] != "6.6.6.6, 203.0.113.9, 130.211.0.10" {
		t.Fatalf("unexpected forwarded headers: %v", seen)
	}
}

func TestRouterForwardsNon101UpstreamUpgradeResponse(t *testing.T) {
	runCase := func(name, rawResponse string, wantStatus int, check func(t *testing.T, resp *http.Response, body string)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			netSim := newPipeNetwork(t)
			ln := netSim.listen("upstream:3001")
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = http.ReadRequest(bufio.NewReader(conn))
				_, _ = io.WriteString(conn, rawResponse)
			}()

			router := NewRouter(RouterOptions{
				Namespace:              "octogee",
				TargetOriginForGateway: func(string, string) string { return "http://upstream:3001" },
				DialContext:            netSim.dialContext,
			})
			routerAddr := netSim.serve("router:3001", router)

			conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")

			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("ReadResponse failed: %v", err)
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != wantStatus {
				t.Fatalf("status=%d, want %d", resp.StatusCode, wantStatus)
			}
			if check != nil {
				check(t, resp, string(bodyBytes))
			}
		})
	}

	runCase("403 forbidden", "HTTP/1.1 403 Forbidden\r\n\r\n", 403, nil)

	body := `{"error":"nope"}`
	runCase("401 with headers and body",
		fmt.Sprintf("HTTP/1.1 401 Unauthorized\r\ncontent-type: application/json\r\ncontent-length: %d\r\n\r\n%s", len(body), body),
		401,
		func(t *testing.T, resp *http.Response, gotBody string) {
			if resp.Header.Get("Content-Type") != "application/json" || gotBody != body {
				t.Fatalf("ct=%q body=%q", resp.Header.Get("Content-Type"), gotBody)
			}
		},
	)

	runCase("502 chunked stripped and dechunked",
		"HTTP/1.1 502 Bad Gateway\r\ntransfer-encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		502,
		func(t *testing.T, resp *http.Response, gotBody string) {
			if len(resp.TransferEncoding) != 0 || resp.Header.Get("Transfer-Encoding") != "" {
				t.Fatalf("expected Transfer-Encoding stripped, got %v / %q", resp.TransferEncoding, resp.Header.Get("Transfer-Encoding"))
			}
			if !resp.Close || gotBody != "hello" {
				t.Fatalf("close=%v body=%q", resp.Close, gotBody)
			}
		},
	)

	runCase("503 preserves retry-after",
		"HTTP/1.1 503 Service Unavailable\r\nretry-after: 2\r\ncontent-length: 0\r\n\r\n",
		503,
		func(t *testing.T, resp *http.Response, _ string) {
			if resp.Header.Get("Retry-After") != "2" {
				t.Fatalf("retry-after=%q", resp.Header.Get("Retry-After"))
			}
		},
	)
}

func TestRouterWebSocketUpgradeConnectTimeoutReturns502BadGateway(t *testing.T) {
	netSim := newPipeNetwork(t)
	var logMu sync.Mutex
	var loggedMsgs []string
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://blackhole:3001" },
		UpstreamConnectTimeout: 50 * time.Millisecond,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		Log: func(msg string, _ map[string]any) {
			logMu.Lock()
			loggedMsgs = append(loggedMsgs, msg)
			logMu.Unlock()
		},
	})
	routerAddr := netSim.serve("router:3001", router)

	conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	start := time.Now()
	_, _ = io.WriteString(conn, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	raw, err := io.ReadAll(conn)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("WS connect timeout took too long: %v", time.Since(start))
	}
	if string(raw) != "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n" {
		t.Fatalf("expected 502 Bad Gateway close response, got %q", string(raw))
	}
	logMu.Lock()
	defer logMu.Unlock()
	if len(loggedMsgs) == 0 || loggedMsgs[0] != "[gateway-router] upstream WebSocket proxy failed" {
		t.Fatalf("expected WebSocket failure log, got %v", loggedMsgs)
	}
}

func TestRouterWebSocketUpgradeHandshakeTimeoutReturns502BadGateway(t *testing.T) {
	netSim := newPipeNetwork(t)
	ln := netSim.listen("silent-ws:3001")
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		mu.Lock()
		held = append(held, c)
		mu.Unlock()
		_, _ = io.Copy(io.Discard, c)
	}()
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	})

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://silent-ws:3001" },
		UpstreamConnectTimeout: 50 * time.Millisecond,
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)

	conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, _ = io.WriteString(conn, "GET /g/walter-blue/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	if string(raw) != "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n" {
		t.Fatalf("expected 502 Bad Gateway close response, got %q", string(raw))
	}
}

func TestBuildTargetURLPreservesEscapedSegmentsAndQuery(t *testing.T) {
	origin, _ := url.Parse("http://127.0.0.1:3001")
	u := buildTargetURL(origin, "/api/g/walter/a%2Fb?x=1%262")
	if got := u.RequestURI(); got != "/api/g/walter/a%2Fb?x=1%262" {
		t.Fatalf("got %q", got)
	}
}

func TestRouterRetiresPooledUpstreamConnectionsBeforeTheEdgeIdleClose(t *testing.T) {
	const edgeKeepAlive = 5 * time.Second
	netSim := newPipeNetwork(t)
	ln := netSim.listen("upstream:3001")
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				var lastResponse time.Time
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					if !lastResponse.IsZero() && time.Since(lastResponse) >= edgeKeepAlive {
						return
					}
					_, _ = io.Copy(io.Discard, req.Body)
					if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
						return
					}
					lastResponse = time.Now()
				}
			}()
		}
	}()

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://upstream:3001" },
		DialContext:            netSim.dialContext,
	})
	t.Cleanup(router.CloseIdleConnections)
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()
	post := func() int {
		req, _ := http.NewRequest(http.MethodPost, "http://"+routerAddr+"/g/walter-blue/byosub/health", strings.NewReader("hello"))
		req.Host = "api.example.com"
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}

	if code := post(); code != http.StatusOK {
		t.Fatalf("first POST = %d, want 200", code)
	}
	time.Sleep(edgeKeepAlive + 100*time.Millisecond)
	if code := post(); code != http.StatusOK {
		t.Fatalf("POST after the edge keep-alive = %d, want 200: the router reused a connection the edge had closed", code)
	}
}

func TestRouterAnswersCORSPreflightWithoutDialingUpstream(t *testing.T) {
	netSim := newPipeNetwork(t)
	dialed := false
	router := NewRouter(RouterOptions{
		Namespace:      "octogee",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			dialed = true
			return nil, errors.New("no such host")
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-bc659a577324/chat-model?channelId=ch-1", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if dialed {
		t.Fatal("CORS preflight must not dial upstream gateway")
	}
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want https://app.example.com", got)
	}
	if got := res.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want true", got)
	}
	if got := res.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, "GET") || !strings.Contains(got, "OPTIONS") {
		t.Fatalf("Access-Control-Allow-Methods = %q", got)
	}
	if got := res.Header.Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") || !strings.Contains(got, "Content-Type") {
		t.Fatalf("Access-Control-Allow-Headers = %q", got)
	}
	if !headerContainsToken(res.Header, "Vary", "Origin") {
		t.Fatalf("Vary = %v, want Origin", res.Header.Values("Vary"))
	}

	// Disallowed origin preflight omits Access-Control-Allow-Origin and still does not dial upstream.
	badReq, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-bc659a577324/chat-model", nil)
	badReq.Header.Set("Origin", "https://evil.example.com")
	badReq.Header.Set("Access-Control-Request-Method", "GET")
	badRes, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badRes.Body.Close()
	if dialed {
		t.Fatal("disallowed CORS preflight must not dial upstream gateway")
	}
	if badRes.StatusCode != http.StatusNoContent {
		t.Fatalf("disallowed preflight status = %d, want 204", badRes.StatusCode)
	}
	if got := badRes.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed preflight leaked Access-Control-Allow-Origin = %q", got)
	}
	if !headerContainsToken(badRes.Header, "Vary", "Origin") {
		t.Fatalf("disallowed preflight Vary = %v, want Origin", badRes.Header.Values("Vary"))
	}
}

func TestRouterNonPreflightOptionsStillProxiesToUpstream(t *testing.T) {
	netSim := newPipeNetwork(t)
	var seenMethod string
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		AllowedOrigins:         []string{"https://app.example.com"},
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/walter/openclaw/rpc", nil)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if seenMethod != http.MethodOptions || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("seenMethod=%q status=%d, want OPTIONS 405", seenMethod, res.StatusCode)
	}
}

func TestRouterEmitsCORSHeadersOnUnreachableAndRouterErrorResponses(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		AllowedOrigins:         []string{"https://app.example.com"},
		TargetOriginForGateway: func(string, string) string { return "http://closed-port:1" },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	// Allowed origin gets CORS headers on 502 gateway_unreachable.
	req, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/shared-bc659a577324/chat-model", nil)
	req.Header.Set("Origin", "https://app.example.com")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	_ = json.NewDecoder(res.Body).Decode(&payload)
	res.Body.Close()

	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", res.StatusCode)
	}
	if payload["reason"] != "gateway_unreachable" || payload["gatewayId"] != "shared-bc659a577324" {
		t.Fatalf("unexpected payload: %v", payload)
	}
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("502 Access-Control-Allow-Origin = %q", got)
	}
	if got := res.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("502 Access-Control-Allow-Credentials = %q", got)
	}

	// Disallowed origin omits Access-Control-Allow-Origin on 502.
	badReq, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/shared-bc659a577324/chat-model", nil)
	badReq.Header.Set("Origin", "https://evil.example.com")
	badRes, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badRes.Body.Close()
	if badRes.StatusCode != http.StatusBadGateway {
		t.Fatalf("disallowed status = %d, want 502", badRes.StatusCode)
	}
	if got := badRes.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed 502 leaked Access-Control-Allow-Origin = %q", got)
	}

	// Router-generated 400 invalid_revision and 404 revision_gone also carry CORS for allowed origins.
	for _, tc := range []struct {
		path   string
		status int
		errKey string
	}{
		{"/g/shared-bc659a577324/r/bad/chat-model", http.StatusBadRequest, "invalid_revision"},
		{"/g/shared-bc659a577324/r/2/chat-model", http.StatusNotFound, "revision_gone"},
		{"/not-a-gateway-route", http.StatusNotFound, "gateway route not found"},
	} {
		r, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+tc.path, nil)
		r.Header.Set("Origin", "https://app.example.com")
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != tc.status || body["error"] != tc.errKey {
			t.Fatalf("%s -> status=%d body=%v", tc.path, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
			t.Fatalf("%s Access-Control-Allow-Origin = %q", tc.path, got)
		}
	}
}

func TestRouterAddsFallbackCORSHeadersOnUpstream5xxWithoutCORS(t *testing.T) {
	netSim := newPipeNetwork(t)
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/g/gw-1/bare-503":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"service_unavailable"}`)
		case "/api/g/gw-1/cors-503":
			w.Header().Set("Access-Control-Allow-Origin", "https://app.example.com")
			w.Header().Set("Vary", "Origin")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		AllowedOrigins:         []string{"https://app.example.com"},
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	// Bare upstream 503 gets fallback CORS headers for allowed origin.
	req1, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/gw-1/bare-503", nil)
	req1.Header.Set("Origin", "https://app.example.com")
	res1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	res1.Body.Close()
	if res1.StatusCode != http.StatusServiceUnavailable || res1.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("bare 503: status=%d allow-origin=%q", res1.StatusCode, res1.Header.Get("Access-Control-Allow-Origin"))
	}

	// Upstream 503 that already set CORS is not duplicated.
	req2, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/gw-1/cors-503", nil)
	req2.Header.Set("Origin", "https://app.example.com")
	res2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if vals := res2.Header.Values("Access-Control-Allow-Origin"); len(vals) != 1 || vals[0] != "https://app.example.com" {
		t.Fatalf("cors 503 duplicated Access-Control-Allow-Origin: %v", vals)
	}

	// Non-5xx upstream response without CORS is left untouched.
	req3, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/gw-1/ok", nil)
	req3.Header.Set("Origin", "https://app.example.com")
	res3, err := client.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	res3.Body.Close()
	if got := res3.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("200 response unexpectedly got Access-Control-Allow-Origin=%q", got)
	}
}

func TestParsePublicAppOrigins(t *testing.T) {
	origins, err := ParsePublicAppOrigins("https://app.example.com, https://alt.example.com https://app.example.com http://localhost:4322")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(origins) != 3 || origins[0] != "https://app.example.com" || origins[1] != "https://alt.example.com" || origins[2] != "http://localhost:4322" {
		t.Fatalf("unexpected origins: %v", origins)
	}
	for _, invalid := range []string{"", "http://app.example.com", "https://app.example.com/path", "not-a-url"} {
		if _, err := ParsePublicAppOrigins(invalid); err == nil {
			t.Fatalf("expected error for %q", invalid)
		}
	}
}

func TestRouterCORSPreflightMergesValidatedRequestedHeaders(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:      "octogee",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			t.Fatal("preflight must not dial upstream")
			return nil, nil
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-retired/chat-model", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization, Last-Event-ID, X-Request-Id, traceparent, bad header, x/invalid")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}
	got := res.Header.Get("Access-Control-Allow-Headers")
	for _, want := range []string{"Content-Type", "Authorization", "Last-Event-ID", "X-Request-Id", "traceparent"} {
		if !headerContainsToken(res.Header, "Access-Control-Allow-Headers", want) {
			t.Fatalf("Access-Control-Allow-Headers = %q, missing %q", got, want)
		}
	}
	for _, forbidden := range []string{"bad header", "x/invalid"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("Access-Control-Allow-Headers = %q, must not include invalid token %q", got, forbidden)
		}
	}
	if !headerContainsToken(res.Header, "Vary", "Origin") || !headerContainsToken(res.Header, "Vary", "Access-Control-Request-Headers") {
		t.Fatalf("Vary = %v, want Origin and Access-Control-Request-Headers", res.Header.Values("Vary"))
	}
}

func TestRouterStripsInternalAuthHeadersAcrossHTTPAndWebSocket(t *testing.T) {
	sensitive := map[string]string{
		"X-Internal-Service-Key":             "secret-key",
		"X-K8s-Sa-Token":                     "sa-jwt",
		"X-Octogee-Gateway-Credential-Token": "cred-tok",
		"X-Octogee-Sidecar-Broker-Token":     "broker-tok",
		"X-Octogee-Control-Secret":           "ctrl-secret",
		"X-Byot-Sync-Token":                  "byot-tok",
		"X-Byot-Sync-Version":                "42",
		"X-Octogee-Agent-Proof-Signature":    "proof-sig",
		"X-Octogee-Agent-Proof-Nonce":        "proof-nonce",
	}

	netSim := newPipeNetwork(t)
	var httpSeen, wsSeen http.Header
	upstreamAddr := netSim.serve("upstream:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			wsSeen = r.Header.Clone()
			for k, v := range sensitive {
				w.Header().Set(k, v)
			}
			w.Header().Set("X-Octogee-Wake-Ticket", "wake-resp")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		httpSeen = r.Header.Clone()
		for k, v := range sensitive {
			w.Header().Set(k, v)
		}
		w.Header().Set("X-Octogee-Wake-Ticket", "wake-resp")
		w.WriteHeader(http.StatusOK)
	}))

	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(string, string) string { return "http://" + upstreamAddr },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	req, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/default/rpc", nil)
	for k, v := range sensitive {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Octogee-Wake-Ticket", "wake-req")
	req.Header.Set("X-Router-Test", "kept")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("http status = %d, want 200", res.StatusCode)
	}
	for k := range sensitive {
		if got := httpSeen.Get(k); got != "" {
			t.Fatalf("HTTP request leaked %s=%q to upstream", k, got)
		}
		if got := res.Header.Get(k); got != "" {
			t.Fatalf("HTTP response leaked %s=%q to client", k, got)
		}
	}
	if httpSeen.Get("X-Octogee-Wake-Ticket") != "wake-req" || httpSeen.Get("X-Router-Test") != "kept" || res.Header.Get("X-Octogee-Wake-Ticket") != "wake-resp" {
		t.Fatalf("expected non-stripped headers preserved: req=%v resp=%v", httpSeen, res.Header)
	}

	wsConn, err := netSim.dialContext(t.Context(), "tcp", routerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()
	var raw strings.Builder
	raw.WriteString("GET /g/default/ws HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nX-Octogee-Wake-Ticket: wake-ws\r\n")
	for k, v := range sensitive {
		fmt.Fprintf(&raw, "%s: %s\r\n", k, v)
	}
	raw.WriteString("\r\n")
	if _, err := io.WriteString(wsConn, raw.String()); err != nil {
		t.Fatal(err)
	}
	wsResp, err := http.ReadResponse(bufio.NewReader(wsConn), nil)
	if err != nil {
		t.Fatal(err)
	}
	wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusForbidden {
		t.Fatalf("ws status = %d, want 403", wsResp.StatusCode)
	}
	for k := range sensitive {
		if got := wsSeen.Get(k); got != "" {
			t.Fatalf("WS upgrade request leaked %s=%q to upstream", k, got)
		}
		if got := wsResp.Header.Get(k); got != "" {
			t.Fatalf("WS non-101 response leaked %s=%q to client", k, got)
		}
	}
	if wsSeen.Get("X-Octogee-Wake-Ticket") != "wake-ws" || wsResp.Header.Get("X-Octogee-Wake-Ticket") != "wake-resp" {
		t.Fatalf("expected WS non-stripped headers preserved: req=%v resp=%v", wsSeen, wsResp.Header)
	}
}

func TestRouterCORSExcludesInternalServiceKeyAndStrippedHeaders(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewRouter(RouterOptions{
		Namespace:      "octogee",
		AllowedOrigins: []string{"https://app.example.com"},
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			t.Fatal("preflight must not dial upstream")
			return nil, nil
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	for _, reqHeaders := range []string{"", "X-Internal-Service-Key, X-K8s-Sa-Token, X-Octogee-Control-Secret, X-Byot-Sync-Token, X-Octogee-Agent-Proof-Sig, X-Request-Id"} {
		req, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-retired/chat-model", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "GET")
		if reqHeaders != "" {
			req.Header.Set("Access-Control-Request-Headers", reqHeaders)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		got := strings.ToLower(res.Header.Get("Access-Control-Allow-Headers"))
		for _, forbidden := range []string{"x-internal-service-key", "x-k8s-sa-token", "x-octogee-control-secret", "x-byot-sync-token", "x-octogee-agent-proof-sig"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("Access-Control-Allow-Headers=%q must not include %q", res.Header.Get("Access-Control-Allow-Headers"), forbidden)
			}
		}
		if reqHeaders != "" && !headerContainsToken(res.Header, "Access-Control-Allow-Headers", "X-Request-Id") {
			t.Fatalf("Access-Control-Allow-Headers=%q missing X-Request-Id", res.Header.Get("Access-Control-Allow-Headers"))
		}
	}
}

func TestRouterWebSocketPreUpgradeBufferLimit(t *testing.T) {
	t.Run("exact 64 KiB forwards intact", func(t *testing.T) {
		netSim := newPipeNetwork(t)
		ln := netSim.listen("upstream:3001")
		clientSentAll := make(chan struct{})
		upstreamGot := make(chan []byte, 1)
		upstreamErr := make(chan error, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				upstreamErr <- err
				return
			}
			defer conn.Close()
			br := bufio.NewReader(conn)
			if _, err := http.ReadRequest(br); err != nil {
				upstreamErr <- err
				return
			}
			<-clientSentAll
			if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err != nil {
				upstreamErr <- err
				return
			}
			got := make([]byte, maxEarlyClientBytes)
			if _, err := io.ReadFull(br, got); err != nil {
				upstreamErr <- err
				return
			}
			upstreamGot <- got
		}()

		router := NewRouter(RouterOptions{
			Namespace:              "octogee",
			TargetOriginForGateway: func(string, string) string { return "http://upstream:3001" },
			DialContext:            netSim.dialContext,
		})
		routerAddr := netSim.serve("router:3001", router)

		conn, err := netSim.dialContext(t.Context(), "tcp", routerAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		payload := make([]byte, maxEarlyClientBytes)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		_, err = io.WriteString(conn, "GET /g/walter-blue/ws HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer close(clientSentAll)
			_, _ = conn.Write(payload)
		}()

		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("ReadResponse failed: %v", err)
		}
		if resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("status = %d, want 101", resp.StatusCode)
		}
		select {
		case err := <-upstreamErr:
			t.Fatalf("upstream error: %v", err)
		case got := <-upstreamGot:
			if string(got) != string(payload) {
				t.Fatalf("forwarded pre-upgrade payload mismatch (len=%d)", len(got))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for upstream payload")
		}
	})

	t.Run("overflow aborts cleanly with 413", func(t *testing.T) {
		netSim := newPipeNetwork(t)
		ln := netSim.listen("upstream:3001")
		upstreamClosed := make(chan struct{})
		go func() {
			defer close(upstreamClosed)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = http.ReadRequest(bufio.NewReader(conn))
			_, _ = io.Copy(io.Discard, conn)
		}()

		var logMu sync.Mutex
		var loggedOverflow bool
		router := NewRouter(RouterOptions{
			Namespace:              "octogee",
			TargetOriginForGateway: func(string, string) string { return "http://upstream:3001" },
			DialContext:            netSim.dialContext,
			Log: func(_ string, meta map[string]any) {
				if msg, _ := meta["error"].(string); strings.Contains(msg, errEarlyClientOverflow.Error()) {
					logMu.Lock()
					loggedOverflow = true
					logMu.Unlock()
				}
			},
		})
		routerAddr := netSim.serve("router:3001", router)

		conn, err := netSim.dialContext(t.Context(), "tcp", routerAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		if _, err := io.WriteString(conn, "GET /g/walter-blue/ws HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		go func() {
			overflow := make([]byte, maxEarlyClientBytes+1)
			_, _ = conn.Write(overflow)
		}()

		raw, err := io.ReadAll(conn)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if string(raw) != "HTTP/1.1 413 Request Entity Too Large\r\nConnection: close\r\n\r\n" {
			t.Fatalf("expected 413 response, got %q", string(raw))
		}
		select {
		case <-upstreamClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream connection was not closed after pre-upgrade overflow")
		}
		logMu.Lock()
		gotLog := loggedOverflow
		logMu.Unlock()
		if !gotLog {
			t.Fatal("expected overflow error to be logged")
		}

		health, err := netSim.httpClient().Get("http://" + routerAddr + "/health")
		if err != nil {
			t.Fatal(err)
		}
		health.Body.Close()
		if health.StatusCode != http.StatusOK {
			t.Fatalf("expected router healthy after overflow, got %d", health.StatusCode)
		}
	})
}
