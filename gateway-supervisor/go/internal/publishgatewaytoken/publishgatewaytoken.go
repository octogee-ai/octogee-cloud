package publishgatewaytoken

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ExitOK              = 0
	ExitTransient       = 1
	ExitSetupIncomplete = 2

	defaultSecretManagerBaseURL = "https://secretmanager.googleapis.com/v1"
	defaultMetadataTokenURL     = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	defaultOAuthTokenURL        = "https://oauth2.googleapis.com/token"
	cloudPlatformScope          = "https://www.googleapis.com/auth/cloud-platform"
	maxResponseBytes            = 4 << 20
	minKeepVersions             = 2
)

var gatewayIDRe = regexp.MustCompile(`^[a-z0-9-]+$`)

type Options struct {
	BaseURL       string
	MetadataURL   string
	HTTPClient    *http.Client
	TokenProvider func(context.Context) (string, error)
	Now           func() time.Time
	Getenv        func(string) string
	Log           func(string)
}

type client struct {
	baseURL       string
	metadataURL   string
	httpClient    *http.Client
	tokenProvider func(context.Context) (string, error)
	now           func() time.Time
	getenv        func(string) string
	tokenMu       sync.Mutex
	cachedToken   string
	tokenExpiry   time.Time
}

type apiError struct {
	status int
	body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Secret Manager HTTP %d: %s", e.status, e.body)
}

type secretVersion struct {
	Name  string `json:"name"`
	State any    `json:"state"`
}

func newClient(opts Options) *client {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = defaultSecretManagerBaseURL
	}
	metadataURL := opts.MetadataURL
	if metadataURL == "" {
		metadataURL = defaultMetadataTokenURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &client{
		baseURL:       baseURL,
		metadataURL:   metadataURL,
		httpClient:    httpClient,
		tokenProvider: opts.TokenProvider,
		now:           now,
		getenv:        getenv,
	}
}

func (c *client) bearerToken(ctx context.Context) (string, error) {
	if c.tokenProvider != nil {
		return c.tokenProvider(ctx)
	}
	c.tokenMu.Lock()
	if c.cachedToken != "" && c.now().Add(30*time.Second).Before(c.tokenExpiry) {
		tok := c.cachedToken
		c.tokenMu.Unlock()
		return tok, nil
	}
	c.tokenMu.Unlock()

	if credsPath := strings.TrimSpace(c.getenv("GOOGLE_APPLICATION_CREDENTIALS")); credsPath != "" {
		tok, exp, err := c.tokenFromServiceAccountFile(ctx, credsPath)
		if err != nil {
			return "", err
		}
		c.tokenMu.Lock()
		c.cachedToken = tok
		c.tokenExpiry = exp
		c.tokenMu.Unlock()
		return tok, nil
	}
	if envTok := strings.TrimSpace(c.getenv("GOOGLE_OAUTH_ACCESS_TOKEN")); envTok != "" {
		return envTok, nil
	}
	tok, exp, err := c.tokenFromMetadata(ctx)
	if err != nil {
		return "", err
	}
	c.tokenMu.Lock()
	c.cachedToken = tok
	c.tokenExpiry = exp
	c.tokenMu.Unlock()
	return tok, nil
}

func (c *client) tokenFromServiceAccountFile(ctx context.Context, path string) (string, time.Time, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, err
	}
	var sa struct {
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if err := json.Unmarshal(raw, &sa); err != nil {
		return "", time.Time{}, err
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return "", time.Time{}, errors.New("GOOGLE_APPLICATION_CREDENTIALS missing client_email or private_key")
	}
	tokenURI := sa.TokenURI
	if tokenURI == "" {
		tokenURI = defaultOAuthTokenURL
	}
	block, _ := pem.Decode([]byte(sa.PrivateKey))
	if block == nil {
		return "", time.Time{}, errors.New("service account private_key is not valid PEM")
	}
	parsedKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", time.Time{}, err
	}
	rsaKey, ok := parsedKey.(*rsa.PrivateKey)
	if !ok {
		return "", time.Time{}, errors.New("service account private_key must be RSA")
	}
	now := c.now()
	headerBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimsBytes, _ := json.Marshal(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": cloudPlatformScope,
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", time.Time{}, err
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, &apiError{status: resp.StatusCode, body: string(body)}
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return "", time.Time{}, errors.New("OAuth token response missing access_token")
	}
	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	return tokenResp.AccessToken, now.Add(ttl), nil
}

func (c *client) tokenFromMetadata(ctx context.Context) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.metadataURL, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, &apiError{status: resp.StatusCode, body: string(body)}
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return "", time.Time{}, errors.New("metadata token response missing access_token")
	}
	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return tokenResp.AccessToken, c.now().Add(ttl), nil
}

func (c *client) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/"+strings.TrimLeft(path, "/"), bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{status: resp.StatusCode, body: string(rawResp)}
	}
	if respBody != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, respBody)
	}
	return nil
}

func classifyError(err error) string {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		switch apiErr.status {
		case http.StatusNotFound, http.StatusForbidden, http.StatusUnauthorized:
			return "setup-incomplete"
		}
	}
	return "transient"
}

func isEnabledVersion(v secretVersion) bool {
	switch s := v.State.(type) {
	case string:
		return s == "ENABLED"
	case float64:
		return int(s) == 1
	case int:
		return s == 1
	default:
		return false
	}
}

func versionNum(name string) int {
	idx := strings.LastIndex(name, "/")
	if idx == -1 {
		return 0
	}
	n, err := strconv.Atoi(name[idx+1:])
	if err != nil {
		return 0
	}
	return n
}

func versionSuffix(name string) string {
	idx := strings.LastIndex(name, "/")
	if idx == -1 {
		return "?"
	}
	return name[idx+1:]
}

func defaultLog(msg string) {
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000+00:00")
	_, _ = fmt.Fprintf(os.Stderr, "%s [publish-gateway-token] %s\n", ts, msg)
}

func Publish(ctx context.Context, opts Options) int {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = defaultLog
	}
	token := getenv("OPENCLAW_GATEWAY_TOKEN")
	if token == "" {
		logFn("OPENCLAW_GATEWAY_TOKEN unset — nothing to publish")
		return ExitOK
	}
	projectID := getenv("GCP_PROJECT_ID")
	if projectID == "" {
		projectID = getenv("GOOGLE_CLOUD_PROJECT")
	}
	if projectID == "" {
		logFn("GCP_PROJECT_ID unset — skipping publish (local dev or misconfigured)")
		return ExitOK
	}
	gatewayID := getenv("GATEWAY_ID")
	if gatewayID == "" || !gatewayIDRe.MatchString(gatewayID) {
		quoted, _ := json.Marshal(gatewayID)
		logFn(fmt.Sprintf("GATEWAY_ID missing or invalid (%s) — skipping publish", string(quoted)))
		return ExitOK
	}
	keepVersions := minKeepVersions
	if rawKeep := getenv("GATEWAY_TOKEN_KEEP_VERSIONS"); rawKeep != "" {
		if parsed, err := strconv.Atoi(rawKeep); err == nil && parsed > minKeepVersions {
			keepVersions = parsed
		}
	}

	secretID := "gateway-auth-token-" + gatewayID
	secretName := "projects/" + projectID + "/secrets/" + secretID
	c := newClient(opts)

	if err := c.doJSON(ctx, http.MethodGet, secretName, nil, nil); err != nil {
		kind := classifyError(err)
		hint := "SM likely transiently unavailable — next boot will retry."
		if kind == "setup-incomplete" {
			hint = "Run setup-secrets.sh --env=... to provision."
		}
		logFn(fmt.Sprintf("GATEWAY_AUTH_PUBLISH_FAILED: cannot fetch secret shell %s in project %s (%s) — %s. %s", secretID, projectID, kind, err.Error(), hint))
		if kind == "setup-incomplete" {
			return ExitSetupIncomplete
		}
		return ExitTransient
	}

	var added secretVersion
	err := c.doJSON(ctx, http.MethodPost, secretName+":addVersion", map[string]any{
		"payload": map[string]string{
			"data": base64.StdEncoding.EncodeToString([]byte(token)),
		},
	}, &added)
	if err != nil {
		kind := classifyError(err)
		logFn(fmt.Sprintf("GATEWAY_AUTH_PUBLISH_FAILED: addSecretVersion on %s (%s) — %s", secretID, kind, err.Error()))
		if kind == "setup-incomplete" {
			return ExitSetupIncomplete
		}
		return ExitTransient
	}
	logFn(fmt.Sprintf("published version %s of %s", versionSuffix(added.Name), secretID))

	var listResp struct {
		Versions []secretVersion `json:"versions"`
	}
	if err := c.doJSON(ctx, http.MethodGet, secretName+"/versions", nil, &listResp); err != nil {
		kind := classifyError(err)
		logFn(fmt.Sprintf("GATEWAY_AUTH_PUBLISH_FAILED: unexpected (%s) — %s", kind, err.Error()))
		if kind == "setup-incomplete" {
			return ExitSetupIncomplete
		}
		return ExitTransient
	}

	var enabled []secretVersion
	for _, v := range listResp.Versions {
		if isEnabledVersion(v) {
			enabled = append(enabled, v)
		}
	}
	sort.SliceStable(enabled, func(i, j int) bool {
		return versionNum(enabled[i].Name) > versionNum(enabled[j].Name)
	})
	if len(enabled) > keepVersions {
		for _, v := range enabled[keepVersions:] {
			if v.Name == "" {
				continue
			}
			if err := c.doJSON(ctx, http.MethodPost, v.Name+":destroy", map[string]any{}, nil); err != nil {
				logFn(fmt.Sprintf("WARN: could not destroy %s: %s", v.Name, err.Error()))
			} else {
				logFn(fmt.Sprintf("destroyed old version %s", versionSuffix(v.Name)))
			}
		}
	}
	return ExitOK
}

func Run(_ []string) int {
	return Publish(context.Background(), Options{})
}
