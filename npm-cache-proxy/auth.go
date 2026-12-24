package main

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

const (
	k8sSATokenHeader             = "x-k8s-sa-token"
	defaultProjectedAPITokenPath = "/var/run/secrets/octogee-api/token"
	internalServiceKeyHeader     = "X-Internal-Service-Key"
	gcpCloudPlatformScope        = "https://www.googleapis.com/auth/cloud-platform"
	defaultMetadataHost          = "metadata.google.internal"
	defaultOAuthTokenURI         = "https://oauth2.googleapis.com/token"
	tokenRefreshMaxWindow        = 5 * time.Minute
	maxAuthResponseBytes         = 1 << 20
)

type capabilityAuthorizeRequest struct {
	Token string `json:"token"`
}

type capabilityAuthorizeResponse struct {
	Authorization *NpmCacheCapabilityAuthorization `json:"authorization"`
}

type CapabilityAuthorizer struct {
	apiURL     string
	tokenPath  string
	httpClient *http.Client
}

var defaultAuthHTTPClient = &http.Client{Timeout: 10 * time.Second}

func NewCapabilityAuthorizer(apiURL, tokenPath string, httpClient *http.Client) *CapabilityAuthorizer {
	if tokenPath == "" {
		tokenPath = defaultProjectedAPITokenPath
	}
	if httpClient == nil {
		httpClient = defaultAuthHTTPClient
	}
	return &CapabilityAuthorizer{
		apiURL:     strings.TrimRight(apiURL, "/"),
		tokenPath:  tokenPath,
		httpClient: httpClient,
	}
}

func isLoopbackOrigin(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func (a *CapabilityAuthorizer) Authorize(ctx context.Context, token string) (*NpmCacheCapabilityAuthorization, error) {
	saTokenBytes, err := os.ReadFile(a.tokenPath)
	if err != nil {
		return nil, errors.New("projected service-account token unavailable")
	}
	saToken := strings.TrimSpace(string(saTokenBytes))
	if saToken == "" {
		return nil, errors.New("projected service-account token unavailable")
	}

	body, err := json.Marshal(capabilityAuthorizeRequest{Token: token})
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	endpoint := a.apiURL + "/internal/fleet/npm-cache-authorize"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(k8sSATokenHeader, saToken)
	if key := os.Getenv("INTERNAL_SERVICE_KEY"); key != "" && isLoopbackOrigin(endpoint) {
		req.Header.Set(internalServiceKeyHeader, key)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("npm cache authorization failed: HTTP %d", resp.StatusCode)
	}

	var payload capabilityAuthorizeResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAuthResponseBytes)).Decode(&payload); err != nil {
		return nil, err
	}
	if payload.Authorization == nil || payload.Authorization.Audience != NpmCacheCapabilityAudience {
		return nil, nil
	}
	return payload.Authorization, nil
}

type gcpTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

type gcpCredentialsFile struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	TokenURI     string `json:"token_uri"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

type ArtifactTokenProvider struct {
	httpClient      *http.Client
	now             func() time.Time
	metadataBaseURL string
	credentialsPath string

	mu        sync.Mutex
	token     string
	refreshAt time.Time
	inFlight  *pendingTokenFetch
}

type pendingTokenFetch struct {
	done  chan struct{}
	token string
	err   error
}

func NewArtifactTokenProvider(httpClient *http.Client) *ArtifactTokenProvider {
	if httpClient == nil {
		httpClient = defaultAuthHTTPClient
	}
	metadataBase := resolveMetadataBaseURL(os.Getenv("GCE_METADATA_HOST"))
	return &ArtifactTokenProvider{
		httpClient:      httpClient,
		now:             time.Now,
		metadataBaseURL: metadataBase,
		credentialsPath: os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"),
	}
}

func resolveMetadataBaseURL(hostOverride string) string {
	host := strings.TrimSpace(hostOverride)
	if host == "" {
		return "http://" + defaultMetadataHost
	}
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return strings.TrimRight(host, "/")
	}
	return "http://" + strings.TrimRight(host, "/")
}

func (p *ArtifactTokenProvider) Token(ctx context.Context) (string, error) {
	for {
		p.mu.Lock()
		now := p.now()
		if p.token != "" && now.Before(p.refreshAt) {
			tok := p.token
			p.mu.Unlock()
			return tok, nil
		}
		if p.inFlight != nil {
			flight := p.inFlight
			p.mu.Unlock()
			select {
			case <-flight.done:
				return flight.token, flight.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		flight := &pendingTokenFetch{done: make(chan struct{})}
		p.inFlight = flight
		p.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		tok, expiresIn, err := p.fetchToken(fetchCtx)
		cancel()

		p.mu.Lock()
		p.inFlight = nil
		if err == nil && tok != "" {
			if expiresIn > 0 {
				ttl := time.Duration(expiresIn) * time.Second
				refreshWindow := tokenRefreshMaxWindow
				if ttl/2 < refreshWindow {
					refreshWindow = ttl / 2
				}
				if refreshWindow < 0 {
					refreshWindow = 0
				}
				p.token = tok
				p.refreshAt = p.now().Add(ttl - refreshWindow)
			} else {
				p.token = ""
				p.refreshAt = time.Time{}
			}
		}
		flight.token = tok
		flight.err = err
		close(flight.done)
		p.mu.Unlock()

		return tok, err
	}
}

func (p *ArtifactTokenProvider) fetchToken(ctx context.Context) (string, int64, error) {
	if p.credentialsPath != "" {
		return p.fetchFromCredentialsFile(ctx, p.credentialsPath)
	}
	return p.fetchFromMetadata(ctx)
}

func (p *ArtifactTokenProvider) fetchFromMetadata(ctx context.Context) (string, int64, error) {
	endpoint := p.metadataBaseURL + "/computeMetadata/v1/instance/service-accounts/default/token?scopes=" + url.QueryEscape(gcpCloudPlatformScope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, errors.New("artifact registry access token unavailable")
	}
	req.Header.Set("Metadata-Flavor", "Google")
	return p.doTokenRequest(req)
}

func (p *ArtifactTokenProvider) fetchFromCredentialsFile(ctx context.Context, path string) (string, int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, errors.New("artifact registry access token unavailable")
	}
	var creds gcpCredentialsFile
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", 0, errors.New("artifact registry access token unavailable")
	}
	tokenURI := creds.TokenURI
	if tokenURI == "" {
		tokenURI = defaultOAuthTokenURI
	}

	switch creds.Type {
	case "service_account":
		assertion, err := signServiceAccountJWT(creds.ClientEmail, creds.PrivateKey, tokenURI, p.now())
		if err != nil {
			return "", 0, errors.New("artifact registry access token unavailable")
		}
		form := url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
			"assertion":  {assertion},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
		if err != nil {
			return "", 0, errors.New("artifact registry access token unavailable")
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return p.doTokenRequest(req)

	case "authorized_user":
		form := url.Values{
			"client_id":     {creds.ClientID},
			"client_secret": {creds.ClientSecret},
			"refresh_token": {creds.RefreshToken},
			"grant_type":    {"refresh_token"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
		if err != nil {
			return "", 0, errors.New("artifact registry access token unavailable")
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return p.doTokenRequest(req)

	default:
		return "", 0, errors.New("artifact registry access token unavailable")
	}
}

func (p *ArtifactTokenProvider) doTokenRequest(req *http.Request) (string, int64, error) {
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, errors.New("artifact registry access token unavailable")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, errors.New("artifact registry access token unavailable")
	}

	var parsed gcpTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAuthResponseBytes)).Decode(&parsed); err != nil {
		return "", 0, errors.New("artifact registry access token unavailable")
	}
	if parsed.AccessToken == "" {
		return "", 0, errors.New("artifact registry access token unavailable")
	}
	return parsed.AccessToken, parsed.ExpiresIn, nil
}

func signServiceAccountJWT(clientEmail, privateKeyPEM, audience string, now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(privateKeyPEM))
	if block == nil {
		return "", errors.New("invalid private key PEM")
	}
	parsedKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		rsaPKCS1, err1 := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err1 != nil {
			return "", err
		}
		parsedKey = rsaPKCS1
	}
	rsaKey, ok := parsedKey.(*rsa.PrivateKey)
	if !ok {
		return "", errors.New("unsupported private key type")
	}

	headerJSON, err := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	if err != nil {
		return "", err
	}
	iat := now.Unix()
	claimsJSON, err := json.Marshal(map[string]any{
		"iss":   clientEmail,
		"scope": gcpCloudPlatformScope,
		"aud":   audience,
		"iat":   iat,
		"exp":   iat + 3600,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
