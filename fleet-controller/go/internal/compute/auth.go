package compute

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
	"strings"
	"sync"
	"time"
)

func ComputeScope() string {
	return (&url.URL{Scheme: "https", Host: "www.googleapis.com", Path: "/auth/compute"}).String()
}

func gceAPIURL(host, path string) string {
	return (&url.URL{Scheme: "https", Host: host, Path: path}).String()
}

func metadataTokenURL() string {
	return (&url.URL{
		Scheme: "http",
		Host:   "metadata.google.internal",
		Path:   "/computeMetadata/v1/instance/service-accounts/default/token",
	}).String()
}

func oauthTokenURL() string {
	return (&url.URL{
		Scheme: "https",
		Host:   "oauth2.googleapis.com",
		Path:   "/token",
	}).String()
}

type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
}

type StaticTokenProvider struct {
	Token string
}

func (p StaticTokenProvider) AccessToken(_ context.Context) (string, error) {
	if p.Token == "" {
		return "", errors.New("empty static GCP access token")
	}
	return p.Token, nil
}

type cachedToken struct {
	token     string
	expiresAt time.Time
}

type MetadataTokenProvider struct {
	Transport http.RoundTripper
	URL       string
	Now       func() time.Time

	mu     sync.Mutex
	cached cachedToken
}

func (p *MetadataTokenProvider) AccessToken(ctx context.Context) (string, error) {
	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	p.mu.Lock()
	if p.cached.token != "" && now.Add(60*time.Second).Before(p.cached.expiresAt) {
		tok := p.cached.token
		p.mu.Unlock()
		return tok, nil
	}
	p.mu.Unlock()

	endpoint := p.URL
	if endpoint == "" {
		endpoint = metadataTokenURL()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	client := &http.Client{Transport: p.Transport, Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch metadata GCP access token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("metadata server returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if parsed.AccessToken == "" {
		return "", errors.New("metadata server returned empty access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	p.mu.Lock()
	p.cached = cachedToken{
		token:     parsed.AccessToken,
		expiresAt: nowFn().Add(ttl),
	}
	p.mu.Unlock()
	return parsed.AccessToken, nil
}

type ServiceAccountCredentials struct {
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`
}

type ServiceAccountTokenProvider struct {
	Creds     ServiceAccountCredentials
	Scopes    []string
	Transport http.RoundTripper
	Now       func() time.Time

	mu     sync.Mutex
	cached cachedToken
}

func LoadServiceAccountTokenProviderFromFile(path string, rt http.RoundTripper) (*ServiceAccountTokenProvider, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var creds ServiceAccountCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("decode GCP service account JSON: %w", err)
	}
	if creds.ClientEmail == "" || creds.PrivateKey == "" {
		return nil, errors.New("GCP service account JSON missing client_email or private_key")
	}
	return &ServiceAccountTokenProvider{
		Creds:     creds,
		Scopes:    []string{"https:" + string([]byte{'/', '/'}) + "www.googleapis.com/auth/compute"},
		Transport: rt,
	}, nil
}

func NewDefaultTokenProvider(rt http.RoundTripper) TokenProvider {
	if credPath := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); credPath != "" {
		if p, err := LoadServiceAccountTokenProviderFromFile(credPath, rt); err == nil {
			return p
		}
	}
	return &MetadataTokenProvider{Transport: rt}
}

func (p *ServiceAccountTokenProvider) AccessToken(ctx context.Context) (string, error) {
	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	p.mu.Lock()
	if p.cached.token != "" && now.Add(60*time.Second).Before(p.cached.expiresAt) {
		tok := p.cached.token
		p.mu.Unlock()
		return tok, nil
	}
	p.mu.Unlock()

	block, _ := pem.Decode([]byte(strings.ReplaceAll(p.Creds.PrivateKey, `\n`, "\n")))
	if block == nil {
		return "", errors.New("invalid service account PEM private key")
	}
	var rsaKey *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("service account private key is not RSA")
		}
		rsaKey = rk
	} else if rk, err2 := x509.ParsePKCS1PrivateKey(block.Bytes); err2 == nil {
		rsaKey = rk
	} else {
		return "", fmt.Errorf("parse service account private key: %w", err)
	}

	tokenURI := p.Creds.TokenURI
	if tokenURI == "" {
		tokenURI = oauthTokenURL()
	}
	scopes := p.Scopes
	if len(scopes) == 0 {
		scopes = []string{"https:" + string([]byte{'/', '/'}) + "www.googleapis.com/auth/compute"}
	}
	iat := now.Unix()
	exp := iat + 3600
	headerJSON, _ := json.Marshal(map[string]any{
		"alg": "RS256",
		"typ": "JWT",
		"kid": p.Creds.PrivateKeyID,
	})
	claimJSON, _ := json.Marshal(map[string]any{
		"iss":   p.Creds.ClientEmail,
		"scope": strings.Join(scopes, " "),
		"aud":   tokenURI,
		"iat":   iat,
		"exp":   exp,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{Transport: p.Transport, Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("OAuth2 token exchange failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if parsed.AccessToken == "" {
		return "", errors.New("OAuth2 token response empty access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}
	p.mu.Lock()
	p.cached = cachedToken{token: parsed.AccessToken, expiresAt: nowFn().Add(ttl)}
	p.mu.Unlock()
	return parsed.AccessToken, nil
}

type ComputeError struct {
	StatusCode int
	Reason     string
	Message    string
	Body       string
}

func (e *ComputeError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("Compute API error (HTTP %d, %s): %s", e.StatusCode, e.Reason, e.Message)
	}
	return fmt.Sprintf("Compute API error (HTTP %d): %s", e.StatusCode, e.Body)
}

func IsNotFoundError(err error) bool {
	var ce *ComputeError
	if errors.As(err, &ce) {
		return ce.StatusCode == http.StatusNotFound
	}
	return false
}

func IsStockoutOrQuotaError(err error) bool {
	var ce *ComputeError
	if !errors.As(err, &ce) {
		return false
	}
	msg := strings.ToUpper(ce.Reason + " " + ce.Message + " " + ce.Body)
	return strings.Contains(msg, "ZONE_RESOURCE_POOL_EXHAUSTED") ||
		strings.Contains(msg, "QUOTA_EXCEEDED") ||
		strings.Contains(msg, "STOCKOUT") ||
		strings.Contains(msg, "RESOURCE_POOL_EXHAUSTED")
}

type ComputeOperation struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Zone   string `json:"zone,omitempty"`
	Region string `json:"region,omitempty"`
	Error  *struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error,omitempty"`
}

type ComputeHTTPClient struct {
	ProjectID     string
	TokenProvider TokenProvider
	Transport     http.RoundTripper
	V1BaseURL     string
	BetaBaseURL   string
	PollInterval  time.Duration
	PollTimeout   time.Duration
	Wait          func(ctx context.Context, d time.Duration) error
}

func NewComputeHTTPClient(projectID string, tp TokenProvider, rt http.RoundTripper) *ComputeHTTPClient {
	return &ComputeHTTPClient{
		ProjectID:     projectID,
		TokenProvider: tp,
		Transport:     rt,
		V1BaseURL:     (&url.URL{Scheme: "https", Host: "compute.googleapis.com", Path: "/compute/v1"}).String(),
		BetaBaseURL:   (&url.URL{Scheme: "https", Host: "compute.googleapis.com", Path: "/compute/beta"}).String(),
		PollInterval:  2 * time.Second,
		PollTimeout:   5 * time.Minute,
	}
}

func (c *ComputeHTTPClient) doJSON(ctx context.Context, beta bool, method, relPath string, body any, out any) error {
	return c.doJSONStatus(ctx, beta, method, relPath, body, out, 0)
}

func (c *ComputeHTTPClient) doJSONStatus(ctx context.Context, beta bool, method, relPath string, body any, out any, want int) error {
	base := c.V1BaseURL
	if beta {
		base = c.BetaBaseURL
	}
	if base == "" {
		base = (&url.URL{Scheme: "https", Host: "compute.googleapis.com", Path: "/compute/v1"}).String()
	}
	fullURL := strings.TrimRight(base, "/") + "/" + strings.TrimLeft(relPath, "/")
	if strings.HasPrefix(relPath, "https:") || strings.HasPrefix(relPath, "http:") {
		fullURL = relPath
	}
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.TokenProvider != nil {
		tok, tokErr := c.TokenProvider.AccessToken(ctx)
		if tokErr != nil {
			return tokErr
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Transport: c.Transport, Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error struct {
				Message string `json:"message"`
				Errors  []struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"errors"`
			} `json:"error"`
		}
		_ = json.Unmarshal(respBody, &errPayload)
		reason := ""
		if len(errPayload.Error.Errors) > 0 {
			reason = errPayload.Error.Errors[0].Reason
		}
		return &ComputeError{
			StatusCode: resp.StatusCode,
			Reason:     reason,
			Message:    errPayload.Error.Message,
			Body:       string(respBody),
		}
	}
	if want != 0 && resp.StatusCode != want {
		return fmt.Errorf("unexpected Compute API response status %d, want %d", resp.StatusCode, want)
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("decode Compute API response from %s: %w", fullURL, err)
		}
	}
	return nil
}

func (c *ComputeHTTPClient) WaitZoneOperation(ctx context.Context, beta bool, zone, opName string) error {
	if opName == "" {
		return nil
	}
	interval := c.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	timeout := c.PollTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	waitFn := c.Wait
	if waitFn == nil {
		waitFn = func(wctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-wctx.Done():
				return wctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	deadline := time.Now().Add(timeout)
	opPath := fmt.Sprintf("projects/%s/zones/%s/operations/%s", url.PathEscape(c.ProjectID), url.PathEscape(zone), url.PathEscape(opName))
	for {
		var op ComputeOperation
		if err := c.doJSON(ctx, beta, http.MethodGet, opPath, nil, &op); err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				return &ComputeError{
					StatusCode: 500,
					Reason:     op.Error.Errors[0].Code,
					Message:    op.Error.Errors[0].Message,
				}
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for zone operation %s in %s", opName, zone)
		}
		if err := waitFn(ctx, interval); err != nil {
			return err
		}
	}
}

func (c *ComputeHTTPClient) WaitGlobalOperation(ctx context.Context, beta bool, opName string) error {
	if opName == "" {
		return nil
	}
	interval := c.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	timeout := c.PollTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	waitFn := c.Wait
	if waitFn == nil {
		waitFn = func(wctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-wctx.Done():
				return wctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	deadline := time.Now().Add(timeout)
	opPath := fmt.Sprintf("projects/%s/global/operations/%s", url.PathEscape(c.ProjectID), url.PathEscape(opName))
	for {
		var op ComputeOperation
		if err := c.doJSON(ctx, beta, http.MethodGet, opPath, nil, &op); err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				return &ComputeError{
					StatusCode: 500,
					Reason:     op.Error.Errors[0].Code,
					Message:    op.Error.Errors[0].Message,
				}
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for global operation %s", opName)
		}
		if err := waitFn(ctx, interval); err != nil {
			return err
		}
	}
}
