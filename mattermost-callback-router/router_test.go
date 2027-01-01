package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const proofWindowMs int64 = 30_000

var (
	goldenSeedHex = "a5e02d70bc1a7cc31e67683561afe8d6dde8c8cd33c8279f9397c511a11fd134"
	sigHexRe      = regexp.MustCompile(`^[a-fA-F0-9]{128}$`)
	digitsRe      = regexp.MustCompile(`^\d+$`)
)

func testKeyPairFromSeed(t *testing.T, seed []byte) (string, ed25519.PublicKey) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(seed)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return string(pemBytes), priv.Public().(ed25519.PublicKey)
}

func generateTestKeyPair(t *testing.T) (string, ed25519.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return string(pemBytes), priv.Public().(ed25519.PublicKey)
}

func verifyMattermostCommandProof(body []byte, command, timestamp, signature string, pub ed25519.PublicKey, nowMs int64) bool {
	if command != controlUICommand || !digitsRe.MatchString(timestamp) {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || absInt64(nowMs-ts) > proofWindowMs {
		return false
	}
	if !sigHexRe.MatchString(signature) {
		return false
	}
	sig, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, mattermostCommandProofPayload(body, command, timestamp), sig)
}

func verifyAgentControlProof(body []byte, gatewayID, timestamp, signature string, pub ed25519.PublicKey, nowMs int64) bool {
	if !isValidGatewayID(gatewayID) || !digitsRe.MatchString(timestamp) {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || absInt64(nowMs-ts) > proofWindowMs {
		return false
	}
	if !sigHexRe.MatchString(signature) {
		return false
	}
	sig, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, agentControlProofPayload(body, gatewayID, timestamp), sig)
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func TestGoldenEd25519SignaturesMatchNodeShared(t *testing.T) {
	seed, err := hex.DecodeString(goldenSeedHex)
	if err != nil {
		t.Fatalf("decode seed: %v", err)
	}
	signingKeyPEM, pub := testKeyPairFromSeed(t, seed)
	key, err := parseSigningKey(signingKeyPEM)
	if err != nil {
		t.Fatalf("parseSigningKey: %v", err)
	}

	gatewayBody := []byte(`{"context":{"action":"approve"}}`)
	gatewaySig := signAgentControlRouterRequest(gatewayBody, "walter", "1000", key)
	const expectedGatewaySig = "fe5d8fc057ee30ec219fa8d490cbe57fc9af4820873d3d5a330ea9a38ffa8c0ee044aea4e7e2f88d92d43f6b5bfea3294fd4d257548134274c1fc32dfa075400"
	if gatewaySig != expectedGatewaySig {
		t.Fatalf("gateway signature mismatch:\n got: %s\nwant: %s", gatewaySig, expectedGatewaySig)
	}
	if !verifyAgentControlProof(gatewayBody, "walter", "1000", gatewaySig, pub, 1000) {
		t.Fatal("gateway golden signature failed verification")
	}

	commandBody := []byte("token=command-token&team_id=t&user_id=u&command=%2Fui")
	commandSig := signMattermostCommandRequest(commandBody, "control-ui", "1000", key)
	const expectedCommandSig = "c64643396667ec2c5f968d4d21349e5f88dc2137d13144055e94563d1bbd6d73dc091f9defd31282e8caab4d9b571fbf82adf27c583e67c9f9ec04b4701d150f"
	if commandSig != expectedCommandSig {
		t.Fatalf("command signature mismatch:\n got: %s\nwant: %s", commandSig, expectedCommandSig)
	}
	if !verifyMattermostCommandProof(commandBody, "control-ui", "1000", commandSig, pub, 1000) {
		t.Fatal("command golden signature failed verification")
	}
}

func TestForwardsUISlashCommandToAPIWithCommandProof(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, pub := generateTestKeyPair(t)

	type recordedRequest struct {
		url     string
		body    []byte
		headers http.Header
	}
	var mu sync.Mutex
	var seen []recordedRequest
	api := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, recordedRequest{
			url:     r.URL.RequestURI(),
			body:    body,
			headers: r.Header.Clone(),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"response_type":"ephemeral","text":"hi"}`))
	}))

	gatewayCalled := false
	routerHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:  "octogee-local",
		signingKey: signingKey,
		now:        func() time.Time { return time.UnixMilli(1_000) },
		targetOrigin: func(string) string {
			gatewayCalled = true
			return "http://127.0.0.1:1"
		},
		apiOrigin: api.URL,
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newAgentControlCallbackRouter: %v", err)
	}
	routerSrv := pn.serve(t, routerHandler)

	form := "token=command-token&team_id=t&user_id=u&command=%2Fui"
	req, err := http.NewRequest(http.MethodPost, routerSrv.URL+"/internal/mattermost/commands/control-ui", strings.NewReader(form))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("x-octogee-mattermost-command-signature", strings.Repeat("f", 128))

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload["response_type"] != "ephemeral" || payload["text"] != "hi" {
		t.Fatalf("unexpected response payload: %#v", payload)
	}
	if gatewayCalled {
		t.Fatal("expected targetOrigin not to be called for /ui slash command")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("seen len = %d, want 1", len(seen))
	}
	delivery := seen[0]
	if delivery.url != "/internal/mattermost/commands/control-ui" {
		t.Fatalf("delivery url = %q", delivery.url)
	}
	if string(delivery.body) != form {
		t.Fatalf("delivery body = %q, want %q", string(delivery.body), form)
	}
	if delivery.headers.Get("x-octogee-agent-control-signature") != "" {
		t.Fatal("expected no x-octogee-agent-control-signature on command delivery")
	}
	cmd := delivery.headers.Get("x-octogee-mattermost-command")
	ts := delivery.headers.Get("x-octogee-mattermost-command-timestamp")
	sig := delivery.headers.Get("x-octogee-mattermost-command-signature")
	if sig == strings.Repeat("f", 128) {
		t.Fatal("forged signature header was not stripped")
	}
	if !verifyMattermostCommandProof(delivery.body, cmd, ts, sig, pub, 1_000) {
		t.Fatal("expected command proof to verify")
	}
	if verifyMattermostCommandProof([]byte(form+"&x=1"), cmd, ts, sig, pub, 1_000) {
		t.Fatal("expected tampered body to fail verification")
	}
	if verifyMattermostCommandProof(delivery.body, cmd, ts, sig, pub, 1_000+31_000) {
		t.Fatal("expected expired timestamp to fail verification")
	}
}

func TestCommandAndGatewayProofsAreDomainSeparated(t *testing.T) {
	signingKey, pub := generateTestKeyPair(t)
	key, err := parseSigningKey(signingKey)
	if err != nil {
		t.Fatalf("parseSigningKey: %v", err)
	}
	body := []byte("token=t")
	gatewaySig := signAgentControlRouterRequest(body, "walter", "1000", key)
	commandSig := signMattermostCommandRequest(body, "control-ui", "1000", key)

	if verifyMattermostCommandProof(body, "control-ui", "1000", gatewaySig, pub, 1_000) {
		t.Fatal("gateway signature must not verify as command proof")
	}
	if verifyAgentControlProof(body, "walter", "1000", commandSig, pub, 1_000) {
		t.Fatal("command signature must not verify as gateway proof")
	}
	if verifyMattermostCommandProof(body, "other", "1000", commandSig, pub, 1_000) {
		t.Fatal("unexpected command name must not verify")
	}
}

func TestRoutesToVMEntriesAndFallsBackToSharedAfterRemoval(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, pub := generateTestKeyPair(t)

	var mu sync.Mutex
	var deliveries []string
	vm := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ok := verifyAgentControlProof(
			body,
			r.Header.Get("x-octogee-agent-control-gateway"),
			r.Header.Get("x-octogee-agent-control-timestamp"),
			r.Header.Get("x-octogee-agent-control-signature"),
			pub,
			1_000,
		)
		if !ok {
			http.Error(w, "unverified", http.StatusForbidden)
			return
		}
		mu.Lock()
		deliveries = append(deliveries, r.URL.RequestURI())
		mu.Unlock()
		_, _ = w.Write([]byte("vm"))
	}))

	shared := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("shared"))
	}))

	routesJSON := `{"walter":"127.0.0.1"}`
	mtime := time.Unix(1, 0)
	resolver := &vmRoutesResolver{
		filePath: "/routes.json",
		edgePort: vm.Port,
		readFile: func(string) ([]byte, error) { return []byte(routesJSON), nil },
		mtimeOf:  func(string) (time.Time, bool) { return mtime, true },
		routes:   make(map[string]string),
	}

	var lastSharedGateway string
	sharedCalls := 0
	routerHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:       "octogee-local",
		signingKey:      signingKey,
		now:             func() time.Time { return time.UnixMilli(1_000) },
		resolveVmOrigin: resolver.resolve,
		targetOrigin: func(gatewayID string) string {
			sharedCalls++
			lastSharedGateway = gatewayID
			return shared.URL
		},
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newAgentControlCallbackRouter: %v", err)
	}
	routerSrv := pn.serve(t, routerHandler)

	send := func(gatewayID string) string {
		resp, err := client.Post(
			routerSrv.URL+"/internal/openclaw/mattermost/"+gatewayID+"/mattermost/interactions/default",
			"application/json",
			strings.NewReader(`{"context":{"action":"approve"}}`),
		)
		if err != nil {
			t.Fatalf("POST %s: %v", gatewayID, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if got := send("walter"); got != "vm" {
		t.Fatalf("walter = %q, want vm", got)
	}
	if sharedCalls != 0 {
		t.Fatalf("sharedCalls = %d, want 0", sharedCalls)
	}
	mu.Lock()
	if len(deliveries) != 1 || deliveries[0] != "/api/g/walter/internal/openclaw/mattermost/interactions/default" {
		mu.Unlock()
		t.Fatalf("unexpected deliveries: %#v", deliveries)
	}
	mu.Unlock()

	if got := send("shared-0"); got != "shared" {
		t.Fatalf("shared-0 = %q, want shared", got)
	}
	if lastSharedGateway != "shared-0" {
		t.Fatalf("lastSharedGateway = %q, want shared-0", lastSharedGateway)
	}

	routesJSON = "{}"
	mtime = mtime.Add(time.Second)
	if got := send("walter"); got != "shared" {
		t.Fatalf("walter after removal = %q, want shared", got)
	}
	if lastSharedGateway != "walter" {
		t.Fatalf("lastSharedGateway = %q, want walter", lastSharedGateway)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(deliveries))
	}
}

func TestForwardsOnlyBoundedRoutesAndStripsForgedAndHopHeaders(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	upstream := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/api/g/walter/internal/openclaw/mattermost/interactions/default" {
			t.Errorf("upstream url = %q", r.URL.RequestURI())
		}
		if r.Header.Get("x-octogee-forged") != "" {
			t.Errorf("expected x-octogee-forged stripped")
		}
		if r.Header.Get("x-custom-hop") != "" {
			t.Errorf("expected connection-named header x-custom-hop stripped")
		}
		if r.Header.Get("proxy-authorization") != "" {
			t.Errorf("expected hop header proxy-authorization stripped")
		}
		if r.Header.Get("x-octogee-agent-control-signature") == "" {
			t.Errorf("expected signature header")
		}
		if r.Header.Get("x-forwarded-for-test") != "keep" {
			t.Errorf("expected non-hop header preserved, got %q", r.Header.Get("x-forwarded-for-test"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "x-upstream-hop")
		w.Header().Set("Proxy-Authenticate", "forged")
		w.Header().Set("X-Upstream-Hop", "drop-me")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))

	routerHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:    "octogee-local",
		signingKey:   signingKey,
		now:          func() time.Time { return time.UnixMilli(1_000) },
		targetOrigin: func(string) string { return upstream.URL },
		transport:    pn.transport(),
	})
	if err != nil {
		t.Fatalf("newAgentControlCallbackRouter: %v", err)
	}
	routerSrv := pn.serve(t, routerHandler)

	req, err := http.NewRequest(
		http.MethodPost,
		routerSrv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default?foo=bar",
		strings.NewReader(`{"post_id":"post-1"}`),
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-octogee-forged", "yes")
	req.Header.Set("Connection", "X-Custom-Hop")
	req.Header.Set("X-Custom-Hop", "secret")
	req.Header.Set("Proxy-Authorization", "secret")
	req.Header.Set("X-Forwarded-For-Test", "keep")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var payload map[string]bool
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !payload["ok"] {
		t.Fatalf("unexpected payload: %#v", payload)
	}
	if resp.Header.Get("Proxy-Authenticate") != "" {
		t.Fatalf("expected Proxy-Authenticate stripped, got %q", resp.Header.Get("Proxy-Authenticate"))
	}
	if resp.Header.Get("X-Upstream-Hop") != "" {
		t.Fatalf("expected X-Upstream-Hop stripped, got %q", resp.Header.Get("X-Upstream-Hop"))
	}

	dst := make(http.Header)
	src := http.Header{
		"Content-Type":       {"application/json"},
		"Content-Length":     {"999"},
		"Connection":         {"close, x-custom-resp"},
		"X-Custom-Resp":      {"secret"},
		"Proxy-Authenticate": {"forged"},
	}
	copyResponseHeaders(dst, src, 11)
	if dst.Get("Content-Length") != "11" || dst.Get("X-Custom-Resp") != "" || dst.Get("Proxy-Authenticate") != "" || dst.Get("Connection") != "" || dst.Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected copyResponseHeaders output: %#v", dst)
	}
}

func TestBoundsUpstreamLatencyAndResponseSize(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, _ := generateTestKeyPair(t)

	oversized := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Repeat("x", 65*1024)))
	}))

	var logged []string
	routerHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:        "octogee-local",
		signingKey:       signingKey,
		targetOrigin:     func(string) string { return oversized.URL },
		upstreamTimeout:  50 * time.Millisecond,
		maxResponseBytes: 64 * 1024,
		transport:        pn.transport(),
		log:              func(msg string, _ map[string]any) { logged = append(logged, msg) },
	})
	if err != nil {
		t.Fatalf("newAgentControlCallbackRouter: %v", err)
	}
	routerSrv := pn.serve(t, routerHandler)

	resp, err := client.Post(routerSrv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST oversized: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("oversized status = %d, want 502", resp.StatusCode)
	}
	if len(logged) == 0 || logged[0] != "[agent-control-router] upstream request failed" {
		t.Fatalf("expected upstream failure log, got %#v", logged)
	}

	done := make(chan struct{})
	defer close(done)
	hanging := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))

	timeoutHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:       "octogee-local",
		signingKey:      signingKey,
		targetOrigin:    func(string) string { return hanging.URL },
		upstreamTimeout: 20 * time.Millisecond,
		transport:       pn.transport(),
	})
	if err != nil {
		t.Fatalf("timeoutRouter: %v", err)
	}
	timeoutSrv := pn.serve(t, timeoutHandler)

	timedOut, err := client.Post(timeoutSrv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST hanging: %v", err)
	}
	timedOut.Body.Close()
	if timedOut.StatusCode != http.StatusBadGateway {
		t.Fatalf("hanging status = %d, want 502", timedOut.StatusCode)
	}
}

func TestRejectsUnknownPathsMethodsInvalidKeysAndVerifiesProofWindow(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, pub := generateTestKeyPair(t)

	routerHandler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:    "octogee-local",
		signingKey:   signingKey,
		now:          func() time.Time { return time.UnixMilli(1_000) },
		targetOrigin: func(string) string { return "http://127.0.0.1:1" },
		transport:    pn.transport(),
	})
	if err != nil {
		t.Fatalf("newAgentControlCallbackRouter: %v", err)
	}
	routerSrv := pn.serve(t, routerHandler)

	for _, path := range []string{
		"/api/openclaw/approval/callback",
		"/internal/openclaw/agent-control/walter/callback",
		"/internal/openclaw/mattermost/-bad/mattermost/interactions/default",
		"/internal/openclaw/mattermost/walter/mattermost/interactions/bad.account",
		"/internal/openclaw/mattermost/" + strings.Repeat("a", 33) + "/mattermost/interactions/default",
		"/internal/openclaw/mattermost/walter/mattermost/interactions/" + strings.Repeat("a", 129),
		"/internal/openclaw/mattermost/walter/mattermost/interactions/default/extra",
		"/health?foo=bar",
	} {
		resp, err := client.Post(routerSrv.URL+path, "application/json", nil)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST %s status = %d, want 404", path, resp.StatusCode)
		}
	}

	getUnknown, err := client.Get(routerSrv.URL + "/unknown")
	if err != nil {
		t.Fatalf("GET /unknown: %v", err)
	}
	getUnknown.Body.Close()
	if getUnknown.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /unknown status = %d, want 404", getUnknown.StatusCode)
	}

	putReq, _ := http.NewRequest(http.MethodPut, routerSrv.URL+"/internal/mattermost/commands/control-ui", nil)
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PUT status = %d, want 405", putResp.StatusCode)
	}

	body := []byte(`{"ok":true}`)
	if verifyAgentControlProof(body, "walter", "1000", "invalid", pub, 1_000) {
		t.Fatal("expected invalid signature to fail verification")
	}
	if verifyAgentControlProof(body, "walter", "969", strings.Repeat("a", 128), pub, 1_000) {
		t.Fatal("expected stale timestamp to fail verification")
	}

	if _, err := newAgentControlCallbackRouter(routerConfig{
		namespace:  "octogee-local",
		signingKey: "short",
	}); err == nil || !strings.Contains(err.Error(), "AGENT_CONTROL_ROUTER_KEY") {
		t.Fatalf("expected AGENT_CONTROL_ROUTER_KEY error, got %v", err)
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa key: %v", err)
	}
	ecDER, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))
	if _, err := newAgentControlCallbackRouter(routerConfig{
		namespace:  "octogee-local",
		signingKey: ecPEM,
	}); err == nil || !strings.Contains(err.Error(), "AGENT_CONTROL_ROUTER_KEY") {
		t.Fatalf("expected non-Ed25519 key to fail, got %v", err)
	}

	if _, err := newAgentControlCallbackRouter(routerConfig{
		namespace:       "octogee-local",
		signingKey:      signingKey,
		upstreamTimeout: -1,
	}); err == nil || !strings.Contains(err.Error(), "upstreamTimeoutMs") {
		t.Fatalf("expected upstreamTimeoutMs error, got %v", err)
	}
	if _, err := newAgentControlCallbackRouter(routerConfig{
		namespace:        "octogee-local",
		signingKey:       signingKey,
		maxResponseBytes: -1,
	}); err == nil || !strings.Contains(err.Error(), "maxResponseBytes") {
		t.Fatalf("expected maxResponseBytes error, got %v", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("broken stream")
}

func (failingReader) Close() error { return nil }

func TestBodyLimitsTimeoutsAndReadErrors(t *testing.T) {
	// On a simulated clock the 30 ms run out only for the body that never ends.
	synctest.Test(t, func(t *testing.T) {
		pn := newPipeNetwork()
		client := pn.client()
		signingKey, _ := generateTestKeyPair(t)

		upstream := pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strconv.Itoa(len(b))))
		}))

		var logs []string
		handler, err := newAgentControlCallbackRouter(routerConfig{
			namespace:    "octogee-local",
			signingKey:   signingKey,
			targetOrigin: func(string) string { return upstream.URL },
			bodyTimeout:  30 * time.Millisecond,
			transport:    pn.transport(),
			log:          func(msg string, _ map[string]any) { logs = append(logs, msg) },
		})
		if err != nil {
			t.Fatalf("newAgentControlCallbackRouter: %v", err)
		}
		srv := pn.serve(t, handler)

		exactBody := bytes.Repeat([]byte("a"), 64*1024)
		respExact, err := client.Post(srv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default", "text/plain", bytes.NewReader(exactBody))
		if err != nil {
			t.Fatalf("POST exact 64KiB: %v", err)
		}
		exactOut, _ := io.ReadAll(respExact.Body)
		respExact.Body.Close()
		if respExact.StatusCode != http.StatusOK || string(exactOut) != strconv.Itoa(64*1024) {
			t.Fatalf("exact 64KiB = (%d, %q)", respExact.StatusCode, string(exactOut))
		}

		tooLargeBody := bytes.Repeat([]byte("a"), 64*1024+1)
		respLarge, err := client.Post(srv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default", "text/plain", bytes.NewReader(tooLargeBody))
		if err != nil {
			t.Fatalf("POST 64KiB+1: %v", err)
		}
		var errPayload map[string]string
		_ = json.NewDecoder(respLarge.Body).Decode(&errPayload)
		respLarge.Body.Close()
		if respLarge.StatusCode != http.StatusRequestEntityTooLarge || errPayload["error"] != "body_too_large" {
			t.Fatalf("oversized body = (%d, %#v)", respLarge.StatusCode, errPayload)
		}

		pr, pw := io.Pipe()
		defer pw.Close()
		slowReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/openclaw/mattermost/walter/mattermost/interactions/default", pr)
		respSlow, err := client.Do(slowReq)
		if err != nil {
			t.Fatalf("POST slow body: %v", err)
		}
		errPayload = nil
		_ = json.NewDecoder(respSlow.Body).Decode(&errPayload)
		respSlow.Body.Close()
		if respSlow.StatusCode != http.StatusBadRequest || errPayload["error"] != "body_read_timeout" {
			t.Fatalf("slow body = (%d, %#v)", respSlow.StatusCode, errPayload)
		}

		rec := httptest.NewRecorder()
		badReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw/mattermost/walter/mattermost/interactions/default", failingReader{})
		handler.ServeHTTP(rec, badReq)
		errPayload = nil
		_ = json.NewDecoder(rec.Body).Decode(&errPayload)
		if rec.Code != http.StatusBadRequest || errPayload["error"] != "invalid_body" {
			t.Fatalf("failing body = (%d, %#v)", rec.Code, errPayload)
		}
		if len(logs) == 0 || logs[0] != "agent control callback body read failed" {
			t.Fatalf("expected body read failure log, got %#v", logs)
		}
	})
}

func TestVmRoutesReloadErrorsMissingAndIPv6(t *testing.T) {
	dir := t.TempDir()
	routesFile := filepath.Join(dir, "routes.json")

	var warns, infos []string
	resolver := newVmRoutesResolver(
		routesFile,
		3001,
		func(msg string, _ map[string]any) { warns = append(warns, msg) },
		func(msg string, _ map[string]any) { infos = append(infos, msg) },
	)

	if got := resolver.resolve("walter"); got != "" {
		t.Fatalf("missing file should resolve empty, got %q", got)
	}
	if len(warns) != 0 {
		t.Fatalf("missing file should not warn, got %#v", warns)
	}

	if err := os.WriteFile(routesFile, []byte(`{"walter":"::1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(routesFile, future, future)

	if got := resolver.resolve("walter"); got != "http://[::1]:3001" {
		t.Fatalf("IPv6 route = %q, want http://[::1]:3001", got)
	}
	if len(infos) != 1 || infos[0] != "[gateway-router] vm routes loaded" {
		t.Fatalf("expected load info log, got %#v", infos)
	}

	if err := os.WriteFile(routesFile, []byte(`not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	future = future.Add(2 * time.Second)
	_ = os.Chtimes(routesFile, future, future)

	if got := resolver.resolve("walter"); got != "http://[::1]:3001" {
		t.Fatalf("unreadable file should keep previous table, got %q", got)
	}
	if len(warns) != 1 || warns[0] != "[gateway-router] vm routes unreadable; keeping the previous table" {
		t.Fatalf("expected warn log, got %#v", warns)
	}

	if err := os.Remove(routesFile); err != nil {
		t.Fatal(err)
	}
	if got := resolver.resolve("walter"); got != "" {
		t.Fatalf("removed file should clear table, got %q", got)
	}
}
