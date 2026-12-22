package githubcliauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	githubHost          = "github.com"
	defaultTokenPath    = "/var/run/secrets/octogee-gateway-broker/token"
	defaultEdgeURL      = "http://127.0.0.1:3001"
	defaultGithubAPIURL = "https://api.github.com/user"
	convergenceInterval = 60 * time.Second
)

var githubLoginRe = regexp.MustCompile(`(?i)^[a-z\d][a-z\d-]{0,38}$`)

type Result string

const (
	ResultHydrated  Result = "hydrated"
	ResultUnchanged Result = "unchanged"
	ResultCleared   Result = "cleared"
	ResultSkipped   Result = "skipped"
)

type GithubCliAuthError struct {
	Message string
}

func (e *GithubCliAuthError) Error() string {
	return e.Message
}

type Dependencies struct {
	LookupEnv    func(string) string
	Environ      func() []string
	HTTPClient   *http.Client
	GithubAPIURL string
	SetupGit     func(context.Context, map[string]string) error
}

func ghConfigDir(lookup func(string) string) string {
	if v := strings.TrimSpace(lookup("GH_CONFIG_DIR")); v != "" {
		return v
	}
	xdg := strings.TrimSpace(lookup("XDG_CONFIG_HOME"))
	if xdg == "" {
		home := lookup("HOME")
		if home == "" {
			home = "/home/node"
		}
		xdg = filepath.Join(home, ".config")
	}
	return filepath.Join(xdg, "gh")
}

func readHosts(file string) (map[string]any, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	return parseYAMLHosts(string(raw))
}

func writeHosts(file string, hosts map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFileStrictAtomically(file, []byte(stringifyYAMLHosts(hosts)), 0o600)
}

func setupGithubGitOS(ctx context.Context, env map[string]string) error {
	cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "gh", "auth", "setup-git", "--hostname", githubHost)
	envSlice := make([]string, 0, len(env)+1)
	for k, v := range env {
		if k == "GH_PROMPT_DISABLED" {
			continue
		}
		envSlice = append(envSlice, k+"="+v)
	}
	envSlice = append(envSlice, "GH_PROMPT_DISABLED=1")
	cmd.Env = envSlice
	if err := cmd.Run(); err != nil {
		return &GithubCliAuthError{Message: "GitHub CLI credential helper setup failed"}
	}
	return nil
}

func isDisconnected(status int, body map[string]any) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	if (status == http.StatusNotFound || status == http.StatusConflict) && body != nil {
		st, _ := body["status"].(string)
		conn, _ := body["connectorId"].(string)
		return st == "disconnected" && conn == "github"
	}
	return false
}

func connectedToken(status int, body map[string]any) (string, error) {
	if status < 200 || status >= 300 {
		return "", &GithubCliAuthError{Message: fmt.Sprintf("GitHub materialization failed: HTTP %d", status)}
	}
	if body == nil {
		return "", &GithubCliAuthError{Message: "GitHub materialization returned an invalid response"}
	}
	st, _ := body["status"].(string)
	conn, _ := body["connectorId"].(string)
	tok, _ := body["accessToken"].(string)
	if st != "connected" || conn != "github" || strings.TrimSpace(tok) == "" {
		return "", &GithubCliAuthError{Message: "GitHub materialization returned an invalid response"}
	}
	return tok, nil
}

func readMaterializedGithubToken(ctx context.Context, lookup func(string) string, client *http.Client) (string, bool, error) {
	baseURL := lookup("GATEWAY_EDGE_INTERNAL_URL")
	if baseURL == "" {
		baseURL = defaultEdgeURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	tokenPath := lookup("OCTOGEE_API_SA_TOKEN_PATH")
	if tokenPath == "" {
		tokenPath = defaultTokenPath
	}

	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:                http.MethodGet,
		URL:                   baseURL + "/internal/connectors/github/materialize",
		TokenPath:             tokenPath,
		RequireProjectedToken: true,
		Timeout:               10 * time.Second,
		DisallowRedirects:     true,
		LookupEnv:             lookup,
		HTTPClient:            client,
	})
	if err != nil {
		if err.Error() == "projected service-account token unavailable" {
			return "", false, &GithubCliAuthError{Message: err.Error()}
		}
		return "", false, &GithubCliAuthError{Message: "GitHub materialization request failed"}
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var body map[string]any
	_ = json.Unmarshal(raw, &body)

	if isDisconnected(resp.StatusCode, body) {
		return "", false, nil
	}
	tok, err := connectedToken(resp.StatusCode, body)
	if err != nil {
		return "", false, err
	}
	return tok, true, nil
}

var defaultHTTPClient = &http.Client{Timeout: 15 * time.Second}

func githubAccount(ctx context.Context, accessToken, apiURL string, client *http.Client) (string, error) {
	if apiURL == "" {
		apiURL = defaultGithubAPIURL
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", &GithubCliAuthError{Message: "GitHub account lookup request failed"}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "octogee-github-cli-auth")

	if client == nil {
		client = defaultHTTPClient
	}
	cloned := *client
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirect disallowed")
	}
	resp, err := cloned.Do(req)
	if err != nil {
		return "", &GithubCliAuthError{Message: "GitHub account lookup request failed"}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return "", &GithubCliAuthError{Message: fmt.Sprintf("GitHub account lookup failed: HTTP %d", resp.StatusCode)}
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return "", &GithubCliAuthError{Message: "GitHub account lookup returned an invalid response"}
	}
	login, _ := body["login"].(string)
	if !githubLoginRe.MatchString(login) {
		return "", &GithubCliAuthError{Message: "GitHub account lookup returned an invalid response"}
	}
	return login, nil
}

func envMap(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, kv := range environ {
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			out[kv[:idx]] = kv[idx+1:]
		}
	}
	return out
}

func Hydrate(ctx context.Context, deps Dependencies) (Result, error) {
	lookup := deps.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	if !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		return ResultSkipped, nil
	}
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil || slug == "" {
		return "", &GithubCliAuthError{Message: "User identity is required for GitHub authentication"}
	}
	client := deps.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	accessToken, connected, err := readMaterializedGithubToken(ctx, lookup, client)
	if err != nil {
		return "", err
	}

	configDir := ghConfigDir(lookup)
	file := filepath.Join(configDir, "hosts.yml")
	hosts, err := readHosts(file)
	if err != nil {
		return "", err
	}
	if !connected {
		if _, exists := hosts[githubHost]; exists {
			delete(hosts, githubHost)
			if err := writeHosts(file, hosts); err != nil {
				return "", err
			}
		}
		return ResultCleared, nil
	}

	existing := hosts[githubHost]
	var account string
	if existingMap, ok := existing.(map[string]any); ok {
		if tok, _ := existingMap["oauth_token"].(string); tok == accessToken {
			if u, ok := existingMap["user"].(string); ok {
				account = u
			}
		}
	}
	if account == "" {
		account, err = githubAccount(ctx, accessToken, deps.GithubAPIURL, client)
		if err != nil {
			return "", err
		}
	}

	githubEntry := map[string]any{
		"git_protocol": "https",
		"user":         account,
		"oauth_token":  accessToken,
		"users": map[string]any{
			account: map[string]any{
				"oauth_token": accessToken,
			},
		},
	}

	existingJSON, _ := json.Marshal(existing)
	githubJSON, _ := json.Marshal(githubEntry)
	changed := !bytes.Equal(existingJSON, githubJSON)
	if changed {
		hosts[githubHost] = githubEntry
		if err := writeHosts(file, hosts); err != nil {
			return "", err
		}
	} else {
		if err := os.Chmod(file, 0o600); err != nil {
			return "", err
		}
	}

	environFn := deps.Environ
	if environFn == nil {
		environFn = os.Environ
	}
	childEnv := envMap(environFn())
	childEnv["GH_CONFIG_DIR"] = configDir

	setupGit := deps.SetupGit
	if setupGit == nil {
		setupGit = setupGithubGitOS
	}
	if err := setupGit(ctx, childEnv); err != nil {
		return "", err
	}
	if changed {
		return ResultHydrated, nil
	}
	return ResultUnchanged, nil
}

type ConvergenceOptions struct {
	Hydrate func(context.Context) (Result, error)
	Wait    func(context.Context) error
	Log     func(string)
	Warn    func(string)
}

func RunConvergence(ctx context.Context, opts ConvergenceOptions) error {
	hydrateFn := opts.Hydrate
	if hydrateFn == nil {
		hydrateFn = func(c context.Context) (Result, error) {
			return Hydrate(c, Dependencies{})
		}
	}
	waitFn := opts.Wait
	if waitFn == nil {
		waitFn = func(c context.Context) error {
			t := time.NewTimer(convergenceInterval)
			defer t.Stop()
			select {
			case <-c.Done():
				return c.Err()
			case <-t.C:
				return nil
			}
		}
	}
	logger := servicelogger.New("github-cli-auth-hydrate")
	logFn := opts.Log
	if logFn == nil {
		logFn = logger.Info
	}
	warnFn := opts.Warn
	if warnFn == nil {
		warnFn = logger.Error
	}

	var lastResult Result
	for ctx.Err() == nil {
		res, err := hydrateFn(ctx)
		if err != nil {
			var authErr *GithubCliAuthError
			reason := "local filesystem, gateway credential, or network failure"
			if errors.As(err, &authErr) {
				reason = authErr.Message
			}
			warnFn(fmt.Sprintf("[github-cli-auth] %s; retrying in 60s", reason))
		} else {
			if res == ResultSkipped {
				return nil
			}
			if res == ResultHydrated {
				logFn("[github-cli-auth] refreshed user GitHub CLI authentication")
			}
			if res == ResultCleared && lastResult != res {
				logFn("[github-cli-auth] GitHub authentication disconnected or unavailable to this user")
			}
			lastResult = res
		}
		if err := waitFn(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	return nil
}

func Run(_ []string) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := RunConvergence(ctx, ConvergenceOptions{}); err != nil {
		return 1
	}
	return 0
}
