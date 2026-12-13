package secretresolver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonHTTPResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func setupAgentsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{
		"octogee-alice-coach/agent",
		"octogee-alice-proj-garden-coach/agent",
		"octogee-bob-coach/agent",
		"main",
		"octogee-ops-gw-test",
	} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestExecuteGrammarRosterAuditCapAndFatal(t *testing.T) {
	agentsDir := setupAgentsDir(t)
	cfg := Config{
		BrokerBaseURL:   "http://broker.local",
		KSATokenPath:    "/nonexistent-ksa",
		AgentsDir:       agentsDir,
		ExpiryDir:       t.TempDir(),
		BatchDeadlineMs: 5000,
		LookupEnv:       func(string) string { return "" },
	}

	var stdout, stderr bytes.Buffer
	cfg.Stderr = &stderr
	in := `{"protocolVersion":1,"provider":"gcp-secret-manager","ids":["../../../../etc/passwd","byok-/anthropic","byok-alice-","byok-alice-anthropic-extra","completely-unrelated-secret","byok-eve-anthropic/latest","byok-alice-mistral/latest"]}`
	code := Execute(strings.NewReader(in), &stdout, &stderr, cfg)
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	var resp Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Values) != 0 || len(resp.Errors) != 7 {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	for id, e := range resp.Errors {
		if !strings.HasPrefix(e.Message, "Refused by resolver:") {
			t.Fatalf("id %s error = %q", id, e.Message)
		}
	}
	if !strings.Contains(stderr.String(), "[secret-resolver/audit] reject") {
		t.Fatalf("missing audit log: %s", stderr.String())
	}

	// Reject flood cap (25 -> 10 reject lines + summary)
	stdout.Reset()
	stderr.Reset()
	flood := make([]string, 25)
	for i := range flood {
		flood[i] = fmt.Sprintf("byok-attacker%d-anthropic/latest", i)
	}
	floodBytes, _ := json.Marshal(map[string]any{"protocolVersion": 1, "ids": flood})
	Execute(bytes.NewReader(floodBytes), &stdout, &stderr, cfg)
	rejectLines := strings.Count(stderr.String(), "[secret-resolver/audit] reject id=")
	if rejectLines != 10 || !strings.Contains(stderr.String(), "reject-summary suppressed=15") {
		t.Fatalf("unexpected flood audit: lines=%d stderr=%s", rejectLines, stderr.String())
	}

	// Empty stdin -> fatal sentinel _all, exit 0
	stdout.Reset()
	stderr.Reset()
	if code := Execute(strings.NewReader("   "), &stdout, &stderr, cfg); code != 0 {
		t.Fatalf("fatal code = %d", code)
	}
	var fatalResp Response
	if err := json.Unmarshal(stdout.Bytes(), &fatalResp); err != nil {
		t.Fatal(err)
	}
	if fatalResp.Errors["_all"].Message == "" {
		t.Fatalf("missing _all error: %+v", fatalResp)
	}
}

func TestUserClaimRosterAdmittance(t *testing.T) {
	openclawDir := t.TempDir()
	claim := `{"schemaVersion":1,"gatewayId":"gw-alice","ownerUid":"uid-alice","builderSlug":"alice","leaseId":null,"generation":null,"claimedAt":1,"overlayAppliedAt":null}`
	if err := os.WriteFile(filepath.Join(openclawDir, "builder-claim.json"), []byte(claim), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OPENCLAW_DIR": openclawDir, "GATEWAY_ID": "gw-alice"}
	var stderr bytes.Buffer
	cfg := Config{
		AgentsDir: "/nonexistent/agents",
		LookupEnv: func(k string) string { return env[k] },
		Stderr:    &stderr,
	}
	roster := LoadKnownAgentRoster(cfg)
	if reason := ValidateID("byok-alice-openai/latest", roster); reason != "" {
		t.Fatalf("expected alice accepted, got %q", reason)
	}
	if reason := ValidateID("byok-eve-openai/latest", roster); !strings.Contains(reason, "no provisioned agent dir") {
		t.Fatalf("expected eve rejected, got %q", reason)
	}
}

func TestResolveOneRoutingRetryAndExpiry(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "ksa")
	if err := os.WriteFile(tokenFile, []byte("ksa-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify routing + headers over net.Pipe HTTP server
	pl := newResolverPipeListener()
	var seenPath string
	var seenToken string
	var seenBody map[string]any
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenPath = r.URL.Path
			seenToken = r.Header.Get("x-k8s-sa-token")
			_ = json.NewDecoder(r.Body).Decode(&seenBody)
			_, _ = w.Write([]byte(`{"value":"ogk_shared-1_embed","expiresAt":1700000123456}`))
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() { _ = srv.Close(); _ = pl.Close() }()

	expiryDir := t.TempDir()
	var stderr bytes.Buffer
	cfg := Config{
		BrokerBaseURL: "http://pipe",
		KSATokenPath:  tokenFile,
		ExpiryDir:     expiryDir,
		Stderr:        &stderr,
		HTTPClient:    &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
		Now:           func() int64 { return 1000 },
		Sleep:         func(context.Context, time.Duration) {},
	}

	id := "agent-embedding-token-openai-octogee-tester5-coach"
	val, err := ResolveOne(context.Background(), id, cfg)
	if err != nil || val != "ogk_shared-1_embed" {
		t.Fatalf("ResolveOne = %q, %v", val, err)
	}
	if seenPath != "/internal/byok/agent-model-token" || seenToken != "ksa-tok" ||
		seenBody["agentId"] != "octogee-tester5-coach" || seenBody["provider"] != "openai" || seenBody["purpose"] != "embeddings" {
		t.Fatalf("unexpected request: path=%s token=%s body=%+v", seenPath, seenToken, seenBody)
	}

	expFile := filepath.Join(expiryDir, base64.RawURLEncoding.EncodeToString([]byte(id))+".json")
	info, err := os.Stat(expFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expiry file stat err=%v mode=%o", err, info.Mode().Perm())
	}
	expData, _ := os.ReadFile(expFile)
	if strings.Contains(string(expData), val) {
		t.Fatalf("expiry file leaked token: %s", string(expData))
	}

	// Retry once on 503, no retry on 403 or malformed 200
	attempts := 0
	var slept []time.Duration
	cfgRT := Config{
		BrokerBaseURL: "http://broker",
		KSATokenPath:  tokenFile,
		ExpiryDir:     expiryDir,
		Stderr:        &stderr,
		Now:           func() int64 { return 1000 },
		Sleep:         func(_ context.Context, d time.Duration) { slept = append(slept, d) },
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				attempts++
				if attempts == 1 {
					return jsonHTTPResp(503, `{}`), nil
				}
				return jsonHTTPResp(200, `{"value":"recovered"}`), nil
			}),
		},
	}
	val2, err := ResolveOne(context.Background(), "byok-alice-grok", cfgRT)
	if err != nil || val2 != "recovered" || attempts != 2 || len(slept) != 1 || slept[0] != BrokerRetryBackoffMs*time.Millisecond {
		t.Fatalf("retry failed: val=%q err=%v attempts=%d slept=%v", val2, err, attempts, slept)
	}

	attempts = 0
	cfgRT.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			attempts++
			return jsonHTTPResp(403, `{}`), nil
		}),
	}
	if _, err := ResolveOne(context.Background(), "byok-alice-grok", cfgRT); err == nil || attempts != 1 {
		t.Fatalf("expected 403 no-retry, err=%v attempts=%d", err, attempts)
	}

	attempts = 0
	cfgRT.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			attempts++
			return jsonHTTPResp(200, `{}`), nil
		}),
	}
	if _, err := ResolveOne(context.Background(), "byok-alice-grok", cfgRT); err == nil || attempts != 1 {
		t.Fatalf("expected malformed no-retry, err=%v attempts=%d", err, attempts)
	}
}

func TestResolveBatchConcurrencyCap(t *testing.T) {
	ids := make([]string, 84)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	var active int32
	var peak int32
	var mu sync.Mutex

	vals, errs := ResolveBatch(context.Background(), ids, func(_ context.Context, id string) (string, error) {
		cur := atomic.AddInt32(&active, 1)
		mu.Lock()
		if cur > peak {
			peak = cur
		}
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		atomic.AddInt32(&active, -1)
		if id == "id-83" {
			return "", errors.New("broker refused final id")
		}
		return "value-" + id, nil
	}, 10000)

	if peak != BrokerConcurrency {
		t.Fatalf("peak concurrency = %d, want %d", peak, BrokerConcurrency)
	}
	if len(vals) != 83 || errs["id-83"].Message != "broker refused final id" {
		t.Fatalf("vals=%d errs=%+v", len(vals), errs)
	}
}

type resolverPipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newResolverPipeListener() *resolverPipeListener {
	return &resolverPipeListener{conns: make(chan net.Conn, 8), closed: make(chan struct{})}
}
func (l *resolverPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *resolverPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
func (l *resolverPipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }
func (l *resolverPipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		_ = c.Close()
		_ = s.Close()
		return nil, net.ErrClosed
	}
}
