package githubcliauth

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, 8), closed: make(chan struct{})}
}
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }
func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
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

func writeTestClaim(t *testing.T, dir, slug string) {
	t.Helper()
	if _, err := identity.WriteUserClaim(dir, identity.UserClaimRecord{
		SchemaVersion: 1,
		GatewayID:     "gw-alice",
		OwnerUID:      "uid-alice",
		BuilderSlug:   slug,
		ClaimedAt:     1000,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHydrateLifecycleOverNetPipe(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestClaim(t, openclawDir, "alice")
	tokenPath := filepath.Join(root, "gateway-token")
	if err := os.WriteFile(tokenPath, []byte("projected-gateway-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostsPath := filepath.Join(root, "gh", "hosts.yml")

	var mu sync.Mutex
	materializeStatus := http.StatusOK
	materializeBody := `{"status":"connected","connectorId":"github","accessToken":"gho_test_owner"}`
	ghUserStatus := http.StatusOK
	ghLogin := "alice-github"
	var seenSAToken string

	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/internal/connectors/github/materialize" {
				seenSAToken = r.Header.Get("x-k8s-sa-token")
				w.WriteHeader(materializeStatus)
				_, _ = w.Write([]byte(materializeBody))
				return
			}
			if r.URL.Path == "/user" {
				w.WriteHeader(ghUserStatus)
				_ = json.NewEncoder(w).Encode(map[string]string{"login": ghLogin})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	env := map[string]string{
		"HOME":                      root,
		"GH_CONFIG_DIR":             filepath.Dir(hostsPath),
		"GATEWAY_CLASS":             "isolated",
		"GATEWAY_ID":                "gw-alice",
		"OPENCLAW_DIR":              openclawDir,
		"OCTOGEE_API_SA_TOKEN_PATH": tokenPath,
		"GATEWAY_EDGE_INTERNAL_URL": "http://pipe",
	}
	setupCalls := 0
	var lastSetupConfigDir string
	deps := Dependencies{
		LookupEnv:    func(k string) string { return env[k] },
		Environ:      func() []string { return nil },
		HTTPClient:   &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
		GithubAPIURL: "http://pipe/user",
		SetupGit: func(_ context.Context, childEnv map[string]string) error {
			setupCalls++
			lastSetupConfigDir = childEnv["GH_CONFIG_DIR"]
			return nil
		},
	}

	res, err := Hydrate(context.Background(), deps)
	if err != nil || res != ResultHydrated {
		t.Fatalf("Hydrate = %q, %v", res, err)
	}
	if seenSAToken != "projected-gateway-token" || setupCalls != 1 || lastSetupConfigDir != filepath.Dir(hostsPath) {
		t.Fatalf("unexpected token/setup: sa=%q calls=%d dir=%s", seenSAToken, setupCalls, lastSetupConfigDir)
	}
	info, err := os.Stat(hostsPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("hosts.yml mode: err=%v mode=%o", err, info.Mode().Perm())
	}

	res2, err := Hydrate(context.Background(), deps)
	if err != nil || res2 != ResultUnchanged {
		t.Fatalf("second Hydrate = %q, %v", res2, err)
	}

	if err := os.WriteFile(hostsPath, []byte("enterprise.example:\n  oauth_token: enterprise-token\ngithub.com:\n  user: old-user\n  oauth_token: old-token\n  users:\n    old-user:\n      oauth_token: old-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	materializeBody = `{"status":"connected","connectorId":"github","accessToken":"gho_rotated"}`
	ghLogin = "new-github-user"
	mu.Unlock()

	res3, err := Hydrate(context.Background(), deps)
	if err != nil || res3 != ResultHydrated {
		t.Fatalf("rotate Hydrate = %q, %v", res3, err)
	}
	parsed, err := readHosts(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed["enterprise.example"]; !ok {
		t.Fatalf("expected enterprise.example preserved: %+v", parsed)
	}
	ghMap, _ := parsed["github.com"].(map[string]any)
	if ghMap["user"] != "new-github-user" || ghMap["oauth_token"] != "gho_rotated" {
		t.Fatalf("unexpected github.com entry: %+v", ghMap)
	}

	mu.Lock()
	materializeStatus = http.StatusNotFound
	materializeBody = `{"status":"disconnected","connectorId":"github","reason":"not_connected"}`
	mu.Unlock()
	setupCalls = 0

	res4, err := Hydrate(context.Background(), deps)
	if err != nil || res4 != ResultCleared || setupCalls != 0 {
		t.Fatalf("clear Hydrate = %q, %v, setupCalls=%d", res4, err, setupCalls)
	}
	parsedAfterClear, err := readHosts(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasGithub := parsedAfterClear["github.com"]; hasGithub {
		t.Fatalf("expected github.com removed: %+v", parsedAfterClear)
	}
	if _, hasEnt := parsedAfterClear["enterprise.example"]; !hasEnt {
		t.Fatalf("expected enterprise.example kept: %+v", parsedAfterClear)
	}
}

func TestHydrateFailuresAndGuards(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hostsPath := filepath.Join(root, "gh", "hosts.yml")
	tokenPath := filepath.Join(root, "gateway-token")

	env := map[string]string{
		"GATEWAY_CLASS":             "shared",
		"OPENCLAW_DIR":              openclawDir,
		"GATEWAY_ID":                "gw-alice",
		"GH_CONFIG_DIR":             filepath.Dir(hostsPath),
		"OCTOGEE_API_SA_TOKEN_PATH": tokenPath,
	}
	deps := Dependencies{LookupEnv: func(k string) string { return env[k] }}

	res, err := Hydrate(context.Background(), deps)
	if err != nil || res != ResultSkipped {
		t.Fatalf("shared gateway = %q, %v", res, err)
	}

	env["GATEWAY_CLASS"] = "isolated"
	if _, err := Hydrate(context.Background(), deps); err == nil || !strings.Contains(err.Error(), "User identity") {
		t.Fatalf("expected user identity error, got %v", err)
	}

	writeTestClaim(t, openclawDir, "alice")
	if _, err := Hydrate(context.Background(), deps); err == nil || !strings.Contains(err.Error(), "projected service-account token") {
		t.Fatalf("expected token unavailable error, got %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(hostsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostsPath, []byte("github.com: [unclosed-sensitive-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHosts(hostsPath); err == nil || err.Error() != "GitHub CLI hosts configuration is invalid YAML" {
		t.Fatalf("expected invalid YAML error without exposing secret, got %v", err)
	}
}

func TestRunConvergenceLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	var logs, warns []string
	err := RunConvergence(ctx, ConvergenceOptions{
		Hydrate: func(context.Context) (Result, error) {
			calls++
			switch calls {
			case 1:
				return "", &GithubCliAuthError{Message: "GitHub materialization failed: HTTP 503"}
			case 2:
				return "", errors.New("raw-provider-secret")
			case 3:
				return ResultHydrated, nil
			default:
				return ResultCleared, nil
			}
		},
		Wait: func(context.Context) error {
			if calls == 5 {
				cancel()
			}
			return nil
		},
		Log:  func(m string) { logs = append(logs, m) },
		Warn: func(m string) { warns = append(warns, m) },
	})
	if err != nil {
		t.Fatalf("RunConvergence = %v", err)
	}
	if calls != 5 || len(logs) != 2 || len(warns) != 2 {
		t.Fatalf("unexpected counts: calls=%d logs=%v warns=%v", calls, logs, warns)
	}
	if !strings.Contains(warns[0], "HTTP 503") || strings.Contains(warns[1], "raw-provider-secret") {
		t.Fatalf("unexpected warns: %v", warns)
	}
}
