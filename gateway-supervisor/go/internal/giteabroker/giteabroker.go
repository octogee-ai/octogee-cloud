package giteabroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
)

const (
	DefaultEdgeBrokerURL     = "http://127.0.0.1:3001"
	DefaultGitAPIURL         = "http://gitea-http.octogee.svc.cluster.local:3000/api/v1"
	SystemConfigRepo         = "system_config"
	ProjectAgentRepo         = "project_coaches"
	WorkspaceRepo            = "workspace"
	httpTokenRefreshBufferMs = 30_000
	httpTokenMinRemainingMs  = 5_000
	defaultSyncTokenTimeout  = 5 * time.Second
)

var safeAuthHeaderRe = regexp.MustCompile(`^(?:Basic|Bearer) \S+$`)

type HTTPToken struct {
	Username            string   `json:"username"`
	Token               string   `json:"token"`
	AuthorizationHeader string   `json:"authorizationHeader"`
	RemoteBaseURL       string   `json:"remoteBaseUrl"`
	ExpiresAt           float64  `json:"expiresAt"`
	Scopes              []string `json:"scopes,omitempty"`
}

func hasASCIIControlChar(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x1f || c == 0x7f {
			return true
		}
	}
	return false
}

func parseOriginOnlyURL(raw string) (string, error) {
	if hasASCIIControlChar(raw) {
		return "", errors.New("gitea-broker POST /internal/gitea/http-token → remoteBaseUrl contains control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("gitea-broker POST /internal/gitea/http-token → invalid remoteBaseUrl")
	}
	if (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil ||
		(u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" ||
		u.Fragment != "" {
		return "", errors.New("gitea-broker POST /internal/gitea/http-token → remoteBaseUrl must be an origin-only http(s) URL")
	}
	return u.Scheme + "://" + u.Host, nil
}

func IsReadOnlyGiteaHTTPToken(token *HTTPToken) bool {
	if token == nil || len(token.Scopes) == 0 {
		return false
	}
	for _, scope := range token.Scopes {
		if scope == "write:repository" || scope == "all" {
			return false
		}
	}
	return true
}

func ParseGiteaHTTPToken(rawBytes []byte) (*HTTPToken, error) {
	var raw any
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, errors.New("gitea-broker POST /internal/gitea/http-token → malformed response")
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("gitea-broker POST /internal/gitea/http-token → malformed response")
	}
	username, okU := m["username"].(string)
	token, okT := m["token"].(string)
	authHeader, okA := m["authorizationHeader"].(string)
	remoteBaseURL, okR := m["remoteBaseUrl"].(string)
	expiresAt, okE := m["expiresAt"].(float64)
	if !okU || username == "" || !okT || token == "" || !okA || authHeader == "" || !okR || remoteBaseURL == "" || !okE || math.IsNaN(expiresAt) || math.IsInf(expiresAt, 0) {
		return nil, errors.New("gitea-broker POST /internal/gitea/http-token → missing required token fields")
	}
	if hasASCIIControlChar(username) || hasASCIIControlChar(token) || hasASCIIControlChar(authHeader) || !safeAuthHeaderRe.MatchString(authHeader) {
		return nil, errors.New("gitea-broker POST /internal/gitea/http-token → token field contains forbidden characters")
	}
	var scopes []string
	if rawScopes, exists := m["scopes"]; exists && rawScopes != nil {
		arr, ok := rawScopes.([]any)
		if !ok {
			return nil, errors.New("gitea-broker POST /internal/gitea/http-token → invalid scopes")
		}
		scopes = make([]string, 0, len(arr))
		for _, item := range arr {
			s, ok := item.(string)
			if !ok || s == "" || hasASCIIControlChar(s) {
				return nil, errors.New("gitea-broker POST /internal/gitea/http-token → invalid scopes")
			}
			scopes = append(scopes, s)
		}
	}
	origin, err := parseOriginOnlyURL(remoteBaseURL)
	if err != nil {
		return nil, err
	}
	return &HTTPToken{
		Username:            username,
		Token:               token,
		AuthorizationHeader: authHeader,
		RemoteBaseURL:       origin,
		ExpiresAt:           expiresAt,
		Scopes:              scopes,
	}, nil
}

func BaseURL(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if v := lookup("GITEA_ADMIN_BROKER_URL"); v != "" {
		return v
	}
	if v := lookup("GATEWAY_EDGE_INTERNAL_URL"); v != "" {
		return v
	}
	return DefaultEdgeBrokerURL
}

func GiteaHTTPOrigin(lookup func(string) string) (string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	raw := strings.TrimSpace(lookup("GITEA_URL"))
	if raw == "" {
		raw = strings.TrimSpace(lookup("GIT_API_URL"))
	}
	if raw == "" {
		raw = DefaultGitAPIURL
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return "", errors.New("[git] invalid Gitea HTTP URL configuration")
	}
	return u.Scheme + "://" + u.Host, nil
}

func WorkspaceGiteaOrg(slug string) string {
	return slug
}

func SystemConfigRepoName() string {
	return SystemConfigRepo
}

func GiteaHTTPRemoteURL(lookup func(string) string, org, repoName string) (string, error) {
	origin, err := GiteaHTTPOrigin(lookup)
	if err != nil {
		return "", err
	}
	return origin + "/" + org + "/" + repoName + ".git", nil
}

type EnsureTokenOptions struct {
	ForceRefresh bool
	RequireWrite bool
	Timeout      time.Duration
}

type ClientOptions struct {
	LookupEnv  func(string) string
	HTTPClient *http.Client
	Now        func() int64
}

type Client struct {
	lookupEnv  func(string) string
	httpClient *http.Client
	now        func() int64

	mu          sync.Mutex
	tokens      map[string]*HTTPToken
	generations map[string]uint64
}

var defaultHTTPClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport}
}()

func NewClient(opts ClientOptions) *Client {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	client := opts.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &Client{
		lookupEnv:   lookup,
		httpClient:  client,
		now:         now,
		tokens:      map[string]*HTTPToken{},
		generations: map[string]uint64{},
	}
}

func (c *Client) postJSON(ctx context.Context, routePath string, body any, timeout time.Duration) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodPost,
		URL:        BaseURL(c.lookupEnv) + routePath,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       payload,
		Timeout:    timeout,
		LookupEnv:  c.lookupEnv,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := jstext.Truncate(string(raw), 300)
		return nil, fmt.Errorf("gitea-broker POST %s → %d %s", routePath, resp.StatusCode, snippet)
	}
	return raw, nil
}

func (c *Client) EnsureOwner(ctx context.Context, slug string) error {
	_, err := c.postJSON(ctx, "/internal/gitea/ensure-org", map[string]string{"slug": slug}, fleetbroker.DefaultFetchTimeout)
	return err
}

func (c *Client) EnsureProjectCoachRepo(ctx context.Context, slug string) error {
	_, err := c.postJSON(ctx, "/internal/gitea/ensure-project-coach-repo", map[string]string{"slug": slug}, fleetbroker.DefaultFetchTimeout)
	return err
}

func (c *Client) EnsureSystemConfigRepo(ctx context.Context, slug string) error {
	_, err := c.postJSON(ctx, "/internal/gitea/ensure-system-config-repo", map[string]string{"slug": slug}, fleetbroker.DefaultFetchTimeout)
	return err
}

func (c *Client) IssueHTTPToken(ctx context.Context, slug string, timeout time.Duration) (*HTTPToken, error) {
	if timeout <= 0 {
		timeout = fleetbroker.DefaultFetchTimeout
	}
	raw, err := c.postJSON(ctx, "/internal/gitea/http-token", map[string]string{"slug": slug}, timeout)
	if err != nil {
		return nil, err
	}
	return ParseGiteaHTTPToken(raw)
}

func (c *Client) CachedHTTPToken(slug string) *HTTPToken {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached := c.tokens[slug]
	if cached == nil {
		return nil
	}
	if float64(c.now()) >= cached.ExpiresAt-httpTokenMinRemainingMs {
		delete(c.tokens, slug)
		return nil
	}
	return cached
}

func (c *Client) SeedHTTPToken(slug string, token *HTTPToken) {
	if token == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[slug] = token
}

func (c *Client) ClearCachedHTTPToken(slug string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tokens, slug)
	c.generations[slug]++
}

func (c *Client) FlushAllCachedTokens() {
	if c == nil {
		return
	}
	c.mu.Lock()
	for slug := range c.tokens {
		c.generations[slug]++
	}
	clear(c.tokens)
	c.mu.Unlock()
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func CloseIdleConnections() {
	if defaultHTTPClient != nil {
		defaultHTTPClient.CloseIdleConnections()
	}
}

func (c *Client) BrokerConfigured() bool {
	return c.lookupEnv("GITEA_ADMIN_BROKER_URL") != "" ||
		c.lookupEnv("GATEWAY_EDGE_INTERNAL_URL") != "" ||
		c.lookupEnv("KUBERNETES_SERVICE_HOST") != ""
}

func (c *Client) EnsureHTTPToken(ctx context.Context, slug string, opts EnsureTokenOptions) (*HTTPToken, error) {
	nowMs := float64(c.now())
	c.mu.Lock()
	generation := c.generations[slug]
	c.mu.Unlock()
	if !opts.ForceRefresh {
		c.mu.Lock()
		cached := c.tokens[slug]
		c.mu.Unlock()
		if cached != nil {
			needsWriteRefresh := opts.RequireWrite && IsReadOnlyGiteaHTTPToken(cached)
			if !needsWriteRefresh && nowMs < cached.ExpiresAt-httpTokenRefreshBufferMs {
				return cached, nil
			}
		}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultSyncTokenTimeout
	}
	issued, err := c.IssueHTTPToken(ctx, slug, timeout)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.generations[slug] == generation {
		c.tokens[slug] = issued
	}
	c.mu.Unlock()
	return issued, nil
}
