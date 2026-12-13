package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testGoogleToken = "google-access-token-secret"
	testUpstreamURL = "https://us-central1-npm.pkg.dev/example-project/npm-cache/"
)

var (
	testCapability = strings.Repeat("c", 43)
	testNowMs      = mustParseTimeMs("2026-08-30T12:00:00.000Z")
)

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "127.0.0.1:0" }

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn),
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

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr{}
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

type pipeServer struct {
	URL      string
	Host     string
	listener *pipeListener
	server   *http.Server
	client   *http.Client
}

func newPipeServer(t *testing.T, handler http.Handler) *pipeServer {
	t.Helper()
	ln := newPipeListener()
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	transport := &http.Transport{
		DialContext: ln.DialContext,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		_ = srv.Close()
	})
	return &pipeServer{
		URL:      "http://127.0.0.1:3005",
		Host:     "127.0.0.1:3005",
		listener: ln,
		server:   srv,
		client:   client,
	}
}

func mustParseTimeMs(iso string) int64 {
	tm, err := time.Parse(time.RFC3339Nano, iso)
	if err != nil {
		panic(err)
	}
	return tm.UnixMilli()
}

func makeAuth(overrides ...func(*NpmCacheCapabilityAuthorization)) *NpmCacheCapabilityAuthorization {
	a := &NpmCacheCapabilityAuthorization{
		GatewayID:   "builder-alice",
		UID:         "uid-alice",
		Slug:        "alice",
		PodUID:      "pod-alice",
		Audience:    NpmCacheCapabilityAudience,
		ExpiresAt:   "2026-08-30T12:10:00.000Z",
		MaxRequests: 4096,
	}
	for _, fn := range overrides {
		fn(a)
	}
	return a
}

func newTestProxyServer(t *testing.T, overrides ...func(*ProxyConfig)) *pipeServer {
	t.Helper()
	cfg := ProxyConfig{
		AuthorizeCapability: func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			return makeAuth(), nil
		},
		ArtifactRegistryAccessToken: func(context.Context) (string, error) {
			return testGoogleToken, nil
		},
		UpstreamRegistryURL: testUpstreamURL,
		UpstreamDo: func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/plain"},
					"Etag":         []string{"cache-hit"},
				},
				Body: io.NopCloser(strings.NewReader("ok")),
			}, nil
		},
		NowMs: func() int64 { return testNowMs },
	}
	for _, fn := range overrides {
		fn(&cfg)
	}
	handler, err := NewNpmCacheProxyHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}
	return newPipeServer(t, handler)
}

func doProxyRequest(t *testing.T, srv *pipeServer, method, path string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := srv.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestHealthzDoesNotEmitRequestEvent(t *testing.T) {
	var events []NpmCacheProxyEvent
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.ReportEvent = func(e NpmCacheProxyEvent) { events = append(events, e) }
	})

	resp, body := doProxyRequest(t, srv, http.MethodGet, "/healthz", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", resp.Header.Get("Cache-Control"))
	}
	if body != `{"status":"ok"}` {
		t.Fatalf("unexpected healthz body: %q", body)
	}
	if len(events) != 0 {
		t.Fatalf("expected no report events for /healthz, got %+v", events)
	}
}

func TestRejectsMissingCapabilitiesAndNonReadMethods(t *testing.T) {
	srv := newTestProxyServer(t)

	resp403, _ := doProxyRequest(t, srv, http.MethodGet, "/@scope%2fpkg", nil)
	if resp403.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", resp403.StatusCode)
	}
	if resp403.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store on 403")
	}

	resp405, _ := doProxyRequest(t, srv, http.MethodPost, "/@scope%2fpkg", map[string]string{
		"Authorization": "Bearer " + testCapability,
	})
	if resp405.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", resp405.StatusCode)
	}

	respShort, _ := doProxyRequest(t, srv, http.MethodGet, "/@scope%2fpkg", map[string]string{
		"Authorization": "Bearer short",
	})
	if respShort.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for malformed bearer token, got %d", respShort.StatusCode)
	}
}

func TestReplacesUserCapabilityWithProxyGoogleTokenAndForwardsHeaders(t *testing.T) {
	var seenCap string
	var capturedReq *http.Request
	var capturedEvents []NpmCacheProxyEvent

	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(_ context.Context, token string) (*NpmCacheCapabilityAuthorization, error) {
			seenCap = token
			return makeAuth(), nil
		}
		c.UpstreamDo = func(req *http.Request) (*http.Response, error) {
			capturedReq = req
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":  []string{"application/json"},
					"Etag":          []string{"remote-cache"},
					"Age":           []string{"42"},
					"Set-Cookie":    []string{"should-be-stripped=1"},
					"Vary":          []string{"Accept-Encoding", "Accept"},
					"Cache-Control": []string{"public, max-age=300"},
				},
				Body: io.NopCloser(strings.NewReader(`{"name":"@scope/pkg"}`)),
			}, nil
		}
		c.ReportEvent = func(e NpmCacheProxyEvent) {
			capturedEvents = append(capturedEvents, e)
		}
	})

	resp, body := doProxyRequest(t, srv, http.MethodGet, "/@scope%2fpkg?write=false", map[string]string{
		"Authorization":     "Bearer " + testCapability,
		"If-None-Match":     "remote-cache",
		"If-Modified-Since": "Wed, 21 Oct 2015 07:28:00 GMT",
		"Range":             "bytes=0-10",
	})

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if body != `{"name":"@scope/pkg"}` {
		t.Fatalf("unexpected body: %s", body)
	}
	if resp.Header.Get("Etag") != "remote-cache" {
		t.Fatalf("expected Etag remote-cache, got %q", resp.Header.Get("Etag"))
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("expected Set-Cookie stripped, got %q", resp.Header.Get("Set-Cookie"))
	}
	if resp.Header.Get("Vary") != "Accept-Encoding, Accept" {
		t.Fatalf("expected Vary joined, got %q", resp.Header.Get("Vary"))
	}
	if seenCap != testCapability {
		t.Fatalf("expected capability %q, got %q", testCapability, seenCap)
	}
	if capturedReq.URL.String() != "https://us-central1-npm.pkg.dev/example-project/npm-cache/@scope%2fpkg?write=false" {
		t.Fatalf("unexpected upstream target: %s", capturedReq.URL.String())
	}
	if capturedReq.Header.Get("Authorization") != "Bearer "+testGoogleToken {
		t.Fatalf("unexpected upstream Authorization: %q", capturedReq.Header.Get("Authorization"))
	}
	if capturedReq.Header.Get("If-None-Match") != "remote-cache" ||
		capturedReq.Header.Get("If-Modified-Since") != "Wed, 21 Oct 2015 07:28:00 GMT" ||
		capturedReq.Header.Get("Range") != "bytes=0-10" ||
		capturedReq.Header.Get("Accept-Encoding") != "identity" ||
		capturedReq.Header.Get("User-Agent") != "octogee-npm-cache-proxy/1" ||
		capturedReq.Header.Get("Accept") != "application/json" {
		t.Fatalf("unexpected forwarded request headers: %+v", capturedReq.Header)
	}
	if len(capturedEvents) != 1 || capturedEvents[0].Outcome != "success" ||
		capturedEvents[0].UpstreamAgeSeconds == nil || *capturedEvents[0].UpstreamAgeSeconds != 42 {
		t.Fatalf("unexpected events: %+v", capturedEvents)
	}
}

func TestDeduplicatesAuthorizationAndEnforcesRequestLimit(t *testing.T) {
	var authCalls atomic.Int32
	var upstreamCalls atomic.Int32
	var mu sync.Mutex
	var events []NpmCacheProxyEvent

	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			authCalls.Add(1)
			return makeAuth(func(a *NpmCacheCapabilityAuthorization) { a.MaxRequests = 2 }), nil
		}
		c.UpstreamDo = func(*http.Request) (*http.Response, error) {
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("ok")),
			}, nil
		}
		c.ReportEvent = func(e NpmCacheProxyEvent) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}
	})

	headers := map[string]string{"Authorization": "Bearer " + testCapability}
	r1, _ := doProxyRequest(t, srv, http.MethodGet, "/a", headers)
	r2, _ := doProxyRequest(t, srv, http.MethodGet, "/b", headers)
	r3, _ := doProxyRequest(t, srv, http.MethodGet, "/c", headers)

	if r1.StatusCode != 200 || r2.StatusCode != 200 || r3.StatusCode != 429 {
		t.Fatalf("expected 200, 200, 429; got %d, %d, %d", r1.StatusCode, r2.StatusCode, r3.StatusCode)
	}
	if authCalls.Load() != 1 {
		t.Fatalf("expected 1 authorize call, got %d", authCalls.Load())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", upstreamCalls.Load())
	}
	if events[0].AuthorizationCache != "cold" || events[1].AuthorizationCache != "warm" || events[2].Reason != "request-limit" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestRejectsExpiredOrWrongAudienceAuthorization(t *testing.T) {
	expiredSrv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			return makeAuth(func(a *NpmCacheCapabilityAuthorization) {
				a.ExpiresAt = "2026-08-30T12:00:00.000Z"
			}), nil
		}
	})
	wrongAudSrv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			return makeAuth(func(a *NpmCacheCapabilityAuthorization) {
				a.Audience = "another-service"
			}), nil
		}
	})

	headers := map[string]string{"Authorization": "Bearer " + testCapability}
	r1, _ := doProxyRequest(t, expiredSrv, http.MethodGet, "/pkg", headers)
	r2, _ := doProxyRequest(t, wrongAudSrv, http.MethodGet, "/pkg", headers)
	if r1.StatusCode != 403 || r2.StatusCode != 403 {
		t.Fatalf("expected [403, 403], got [%d, %d]", r1.StatusCode, r2.StatusCode)
	}
}

func TestReturnsGenericUpstreamFailureWithoutLoggingCredentials(t *testing.T) {
	var events []NpmCacheProxyEvent
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.UpstreamDo = func(*http.Request) (*http.Response, error) {
			return nil, errors.New(testCapability + " " + testGoogleToken)
		}
		c.ReportEvent = func(e NpmCacheProxyEvent) {
			events = append(events, e)
		}
	})

	resp, body := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
		"Authorization": "Bearer " + testCapability,
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store on 502")
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed["error"] != "npm_cache_upstream_unavailable" {
		t.Fatalf("unexpected 502 body: %s", body)
	}
	if strings.Contains(body, testCapability) || strings.Contains(body, testGoogleToken) {
		t.Fatalf("credentials leaked in response body: %s", body)
	}
	eventsJSON, _ := json.Marshal(events)
	if strings.Contains(string(eventsJSON), testCapability) || strings.Contains(string(eventsJSON), testGoogleToken) {
		t.Fatalf("credentials leaked in report events: %s", eventsJSON)
	}
	if len(events) != 1 || events[0].Outcome != "upstream-error" || events[0].Reason != "Error" {
		t.Fatalf("unexpected upstream error event: %+v", events)
	}
}

func TestNeverTurnsAbsoluteOrTraversalTargetIntoUpstreamRequest(t *testing.T) {
	var upstreamCalls atomic.Int32
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.UpstreamDo = func(*http.Request) (*http.Response, error) {
			upstreamCalls.Add(1)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}
	})

	traversalPaths := []string{
		"//example.com/pkg",
		"/%2e%2e/secrets",
		"/%2E%2E/secrets",
		"/a/../secrets",
		"/a/./secrets",
		"/%2e/secrets",
		"/" + strings.Repeat("a", 4096),
	}
	headers := map[string]string{"Authorization": "Bearer " + testCapability}
	for _, path := range traversalPaths {
		resp, _ := doProxyRequest(t, srv, http.MethodGet, path, headers)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for %q, got %d", path, resp.StatusCode)
		}
	}

	rawConn, err := srv.listener.DialContext(context.Background(), "pipe", srv.Host)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(rawConn, "GET /a\\b HTTP/1.1\r\nHost: 127.0.0.1:3005\r\nAuthorization: Bearer "+testCapability+"\r\nConnection: close\r\n\r\n")
	rawRespBytes, _ := io.ReadAll(rawConn)
	_ = rawConn.Close()
	if !strings.HasPrefix(string(rawRespBytes), "HTTP/1.1 404 ") {
		t.Fatalf("expected 404 for raw backslash target, got %q", string(rawRespBytes))
	}

	for _, raw := range []string{"/a\\b", "/%2e%2e/secrets", "https://evil.com/pkg", "/pkg#frag", "https://user:pass@npm-cache-proxy.invalid/pkg"} {
		if _, ok := SafeRegistryTarget(raw, testUpstreamURL); ok {
			t.Fatalf("expected SafeRegistryTarget(%q) to return false", raw)
		}
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls, got %d", upstreamCalls.Load())
	}
}

func TestRefusesInvalidUpstreamRegistriesAndAcceptsValidOnes(t *testing.T) {
	invalid := []string{
		"https://attacker.example/npm/",
		"http://us-central1-npm.pkg.dev/example-project/npm-cache/",
		"https://us-central1-docker.pkg.dev/example-project/npm-cache/",
		"https://us-central1-npm.pkg.dev.attacker.example/example-project/npm-cache/",
		"https://us-central1-npm.pkg.dev/example-project/",
		"https://us-central1-npm.pkg.dev/example-project/npm-cache/nested/",
		"https://us-central1-npm.pkg.dev/example-project/npm-cache",
		"https://us-central1-npm.pkg.dev:8443/example-project/npm-cache/",
		"https://us-central1-npm.pkg.dev/example-project/npm-cache/?x=1",
	}
	for _, candidate := range invalid {
		_, err := NewNpmCacheProxyHandler(ProxyConfig{
			AuthorizeCapability:         func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) { return makeAuth(), nil },
			ArtifactRegistryAccessToken: func(context.Context) (string, error) { return testGoogleToken, nil },
			UpstreamRegistryURL:         candidate,
		})
		if err == nil || err.Error() != "invalid npm cache upstream registry" {
			t.Fatalf("expected invalid upstream error for %q, got %v", candidate, err)
		}
	}

	var seenTarget string
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.UpstreamRegistryURL = "https://europe-west4-npm.pkg.dev/other-project-42/team-npm/"
		c.UpstreamDo = func(req *http.Request) (*http.Response, error) {
			seenTarget = req.URL.String()
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}
	})
	resp, _ := doProxyRequest(t, srv, http.MethodGet, "/@scope%2fpkg", map[string]string{
		"Authorization": "Bearer " + testCapability,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if seenTarget != "https://europe-west4-npm.pkg.dev/other-project-42/team-npm/@scope%2fpkg" {
		t.Fatalf("unexpected target: %s", seenTarget)
	}
}

func TestSingleflightAuthDeduplicatesConcurrentColdLookups(t *testing.T) {
	var authCalls atomic.Int32
	gateOpen := make(chan struct{})
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			authCalls.Add(1)
			<-gateOpen
			return makeAuth(), nil
		}
	})

	const n = 12
	var wg sync.WaitGroup
	statuses := make([]int, n)
	go func() {
		time.Sleep(30 * time.Millisecond)
		close(gateOpen)
	}()
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
				"Authorization": "Bearer " + testCapability,
			})
			statuses[idx] = resp.StatusCode
		}(i)
	}
	wg.Wait()

	if authCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 authorize call under singleflight, got %d", authCalls.Load())
	}
	for i, s := range statuses {
		if s != 200 {
			t.Fatalf("request %d got status %d", i, s)
		}
	}
}

func TestEnforcesMaxAuthorizationsInFlight128(t *testing.T) {
	started := make(chan struct{}, 130)
	release := make(chan struct{})
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			started <- struct{}{}
			<-release
			return makeAuth(), nil
		}
	})

	var wg sync.WaitGroup
	for i := range maxAuthorizationsInFlight {
		tok := fmt.Sprintf("inflight-%03d-%s", i, strings.Repeat("z", 31))
		wg.Add(1)
		go func(capTok string) {
			defer wg.Done()
			resp, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
				"Authorization": "Bearer " + capTok,
			})
			if resp.StatusCode != 200 {
				t.Errorf("expected 200, got %d", resp.StatusCode)
			}
		}(tok)
	}
	for range maxAuthorizationsInFlight {
		<-started
	}

	overflowTok := fmt.Sprintf("inflight-129-%s", strings.Repeat("z", 31))
	resp503, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
		"Authorization": "Bearer " + overflowTok,
	})
	if resp503.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when 128 cold authorizations in flight, got %d", resp503.StatusCode)
	}

	close(release)
	wg.Wait()
}

func TestEnforcesPerCapabilityConcurrencyLimit16(t *testing.T) {
	started := make(chan struct{}, 20)
	release := make(chan struct{})
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.UpstreamDo = func(*http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-release
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}
	})

	headers := map[string]string{"Authorization": "Bearer " + testCapability}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", headers)
			if resp.StatusCode != 200 {
				t.Errorf("expected 200, got %d", resp.StatusCode)
			}
		}()
	}
	for range 16 {
		<-started
	}

	resp17, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", headers)
	if resp17.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 17th concurrent request, got %d", resp17.StatusCode)
	}

	close(release)
	wg.Wait()

	respAfter, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", headers)
	if respAfter.StatusCode != 200 {
		t.Fatalf("expected 200 after release, got %d", respAfter.StatusCode)
	}
}

func TestEnforcesGlobalUpstreamLimit128WithoutRefundingCapabilityBudget(t *testing.T) {
	started := make(chan struct{}, 130)
	release := make(chan struct{})
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			return makeAuth(func(a *NpmCacheCapabilityAuthorization) { a.MaxRequests = 2 }), nil
		}
		c.UpstreamDo = func(*http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-release
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}
	})

	var wg sync.WaitGroup
	for i := range 128 {
		capToken := fmt.Sprintf("cap-%03d-%s", i, strings.Repeat("x", 36))
		wg.Add(1)
		go func(tok string) {
			defer wg.Done()
			resp, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
				"Authorization": "Bearer " + tok,
			})
			if resp.StatusCode != 200 {
				t.Errorf("expected 200, got %d", resp.StatusCode)
			}
		}(capToken)
	}
	for range 128 {
		<-started
	}

	cap129 := fmt.Sprintf("cap-129-%s", strings.Repeat("y", 36))
	resp129, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
		"Authorization": "Bearer " + cap129,
	})
	if resp129.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 at global capacity, got %d", resp129.StatusCode)
	}

	close(release)
	wg.Wait()

	respAfter1, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
		"Authorization": "Bearer " + cap129,
	})
	respAfter2, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
		"Authorization": "Bearer " + cap129,
	})
	if respAfter1.StatusCode != 200 || respAfter2.StatusCode != 429 {
		t.Fatalf("expected unrefunded remainingRequests=1 (200 then 429), got %d then %d", respAfter1.StatusCode, respAfter2.StatusCode)
	}
}

func TestLRUEvictionAt2048Entries(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(testNowMs)

	var authCalls atomic.Int32
	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.NowMs = func() int64 { return nowMs.Load() }
		c.AuthorizeCapability = func(context.Context, string) (*NpmCacheCapabilityAuthorization, error) {
			authCalls.Add(1)
			return makeAuth(), nil
		}
	})

	tok0 := fmt.Sprintf("tok-%04d-%s", 0, strings.Repeat("a", 35))
	for i := range maxCachedAuthorizations {
		nowMs.Add(1)
		tok := fmt.Sprintf("tok-%04d-%s", i, strings.Repeat("a", 35))
		resp, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{
			"Authorization": "Bearer " + tok,
		})
		if resp.StatusCode != 200 {
			t.Fatalf("seed %d failed with %d", i, resp.StatusCode)
		}
	}

	nowMs.Add(1)
	if r, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{"Authorization": "Bearer " + tok0}); r.StatusCode != 200 {
		t.Fatal("expected tok0 warm hit")
	}

	nowMs.Add(1)
	tokExtra := fmt.Sprintf("tok-%04d-%s", maxCachedAuthorizations, strings.Repeat("a", 35))
	if r, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{"Authorization": "Bearer " + tokExtra}); r.StatusCode != 200 {
		t.Fatal("expected extra token 200")
	}

	before := authCalls.Load()
	if r, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{"Authorization": "Bearer " + tok0}); r.StatusCode != 200 {
		t.Fatal("expected tok0 still cached")
	}
	if authCalls.Load() != before {
		t.Fatalf("expected tok0 warm without re-authorizing")
	}

	tok1 := fmt.Sprintf("tok-%04d-%s", 1, strings.Repeat("a", 35))
	if r, _ := doProxyRequest(t, srv, http.MethodGet, "/pkg", map[string]string{"Authorization": "Bearer " + tok1}); r.StatusCode != 200 {
		t.Fatal("expected tok1 200")
	}
	if authCalls.Load() != before+1 {
		t.Fatalf("expected evicted tok1 to trigger re-authorization")
	}
}

func TestHeadRequestAndStreamingAndCrossOriginRedirectStripsAuth(t *testing.T) {
	storageSrv := newPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("expected Authorization stripped on cross-origin redirect, got %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("tarball-bytes"))
	}))

	var upstreamAuth string
	upstreamSrv := newPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAuth = r.Header.Get("Authorization")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "13")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "http://storage.pipe.local/signed-tarball.tgz", http.StatusFound)
	}))

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			switch addr {
			case "us-central1-npm.pkg.dev:443":
				return upstreamSrv.listener.DialContext(ctx, network, addr)
			case "storage.pipe.local:80":
				return storageSrv.listener.DialContext(ctx, network, addr)
			default:
				return nil, fmt.Errorf("unexpected dial addr: %s", addr)
			}
		},
	}
	t.Cleanup(transport.CloseIdleConnections)

	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "us-central1-npm.pkg.dev" {
				cloned := req.Clone(req.Context())
				cloned.URL.Scheme = "http"
				cloned.URL.Host = "us-central1-npm.pkg.dev:443"
				return transport.RoundTrip(cloned)
			}
			return transport.RoundTrip(req)
		}),
	}

	srv := newTestProxyServer(t, func(c *ProxyConfig) {
		c.UpstreamDo = client.Do
	})
	headers := map[string]string{"Authorization": "Bearer " + testCapability}

	headResp, headBody := doProxyRequest(t, srv, http.MethodHead, "/pkg.tgz", headers)
	if headResp.StatusCode != 200 || headBody != "" || headResp.Header.Get("Content-Length") != "13" {
		t.Fatalf("unexpected HEAD response: status=%d body=%q cl=%q", headResp.StatusCode, headBody, headResp.Header.Get("Content-Length"))
	}

	getResp, getBody := doProxyRequest(t, srv, http.MethodGet, "/pkg.tgz", headers)
	if getResp.StatusCode != 200 || getBody != "tarball-bytes" {
		t.Fatalf("unexpected redirected GET response: status=%d body=%q", getResp.StatusCode, getBody)
	}
	if upstreamAuth != "Bearer "+testGoogleToken {
		t.Fatalf("expected Google token sent to initial upstream, got %q", upstreamAuth)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
