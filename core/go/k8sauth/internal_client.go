package k8sauth

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	K8sSATokenHeader                  = "x-k8s-sa-token"
	DefaultProjectedAPITokenPath      = "/var/run/secrets/octogee-api/token"
	GatewayCredentialTokenHeader      = "x-octogee-gateway-credential-token"
	GatewayCredentialTokenAudience    = "octogee-api-gateway-credentials"
	DefaultGatewayCredentialTokenPath = "/var/run/secrets/octogee-gateway-credentials/token"
	SidecarBrokerTokenHeader          = "x-octogee-sidecar-broker-token"
	SidecarBrokerTokenAudience        = "octogee-api-sidecar-broker"
	DefaultSidecarBrokerTokenPath     = "/var/run/secrets/octogee-sidecar-broker/token"
	InternalServiceKeyHeader          = "X-Internal-Service-Key"
	DefaultInternalFetchTimeout       = 60 * time.Second
)

func readProjectedToken(tokenPath string) string {
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func GatewayCredentialHeaders(tokenPath string) (http.Header, error) {
	if tokenPath == "" {
		tokenPath = os.Getenv("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH")
	}
	if tokenPath == "" {
		tokenPath = DefaultGatewayCredentialTokenPath
	}
	token := readProjectedToken(tokenPath)
	if token == "" {
		return nil, errors.New("projected gateway credential token unavailable")
	}
	h := make(http.Header)
	h.Set(GatewayCredentialTokenHeader, token)
	return h, nil
}

func SidecarBrokerHeaders(tokenPath string) (http.Header, error) {
	if tokenPath == "" {
		tokenPath = os.Getenv("OCTOGEE_SIDECAR_BROKER_TOKEN_PATH")
	}
	if tokenPath == "" {
		tokenPath = DefaultSidecarBrokerTokenPath
	}
	token := readProjectedToken(tokenPath)
	if token == "" {
		return nil, errors.New("projected sidecar broker token unavailable")
	}
	h := make(http.Header)
	h.Set(SidecarBrokerTokenHeader, token)
	return h, nil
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

type InternalClientOptions struct {
	InternalServiceKey    string
	TokenPath             string
	RequireProjectedToken bool
	SetAuthorization      bool
	Timeout               time.Duration
	Transport             http.RoundTripper
	Getenv                func(string) string
}

type InternalClient struct {
	httpClient            *http.Client
	internalServiceKey    string
	tokenPath             string
	requireProjectedToken bool
	setAuthorization      bool
	getenv                func(string) string
}

func NewInternalClient(opts InternalClientOptions) *InternalClient {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultInternalFetchTimeout
	}
	transport := opts.Transport
	if transport == nil {
		transport = &http.Transport{
			MaxIdleConns:          128,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	return &InternalClient{
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("k8sauth: redirect to %s refused", req.URL.Redacted())
			},
		},
		internalServiceKey:    opts.InternalServiceKey,
		tokenPath:             opts.TokenPath,
		requireProjectedToken: opts.RequireProjectedToken,
		setAuthorization:      opts.SetAuthorization,
		getenv:                getenv,
	}
}

func (c *InternalClient) HTTPClient() *http.Client {
	return c.httpClient
}

func (c *InternalClient) Do(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Del(InternalServiceKeyHeader)

	internalKey := c.internalServiceKey
	if internalKey == "" {
		internalKey = c.getenv("INTERNAL_SERVICE_KEY")
	}
	if internalKey != "" && isLoopbackOrigin(cloned.URL.String()) {
		cloned.Header.Set(InternalServiceKeyHeader, internalKey)
	}

	tokenPath := c.tokenPath
	if tokenPath == "" {
		tokenPath = c.getenv("OCTOGEE_API_SA_TOKEN_PATH")
	}
	if tokenPath == "" {
		tokenPath = DefaultProjectedAPITokenPath
	}

	token := readProjectedToken(tokenPath)
	if c.requireProjectedToken && token == "" {
		return nil, errors.New("projected service-account token unavailable")
	}
	if token != "" {
		cloned.Header.Set(K8sSATokenHeader, token)
		if c.setAuthorization && cloned.Header.Get("Authorization") == "" {
			cloned.Header.Set("Authorization", "Bearer "+token)
		}
	}

	return c.httpClient.Do(cloned)
}
