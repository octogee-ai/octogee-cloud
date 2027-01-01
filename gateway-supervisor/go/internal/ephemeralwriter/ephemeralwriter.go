package ephemeralwriter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	DefaultAPIURL                     = "http://octogee-api.octogee.svc.cluster.local:3001"
	DefaultGatewayCredentialTokenPath = "/var/run/secrets/octogee-gateway-credentials/token"
	DefaultProjectedAPITokenPath      = "/var/run/secrets/octogee-api/token"
	GatewayCredentialTokenHeader      = "x-octogee-gateway-credential-token"
	K8sSATokenHeader                  = "x-k8s-sa-token"
	InternalServiceKeyHeader          = "X-Internal-Service-Key"
	DefaultTimeout                    = 60 * time.Second
)

func isLoopbackOrigin(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func readTrimmedToken(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func Claim(ctx context.Context, lookup func(string) string, client *http.Client) error {
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	if gatewayID == "" {
		return errors.New("Ephemeral writer claim requires a gateway ID")
	}

	credPath := lookup("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH")
	if credPath == "" {
		credPath = DefaultGatewayCredentialTokenPath
	}
	credToken := readTrimmedToken(credPath)
	if credToken == "" {
		return errors.New("projected gateway credential token unavailable")
	}

	baseURL := lookup("FLEET_BROKER_URL")
	if baseURL == "" {
		baseURL = lookup("OCTOGEE_API_URL")
	}
	if baseURL == "" {
		baseURL = DefaultAPIURL
	}

	const routePath = "/internal/fleet/ephemeral-writer/claim"
	targetURL := baseURL + routePath
	body, err := json.Marshal(struct {
		GatewayID string `json:"gatewayId"`
	}{GatewayID: gatewayID})
	if err != nil {
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(GatewayCredentialTokenHeader, credToken)

	if key := lookup("INTERNAL_SERVICE_KEY"); key != "" && isLoopbackOrigin(targetURL) {
		req.Header.Set(InternalServiceKeyHeader, key)
	}

	saPath := lookup("OCTOGEE_API_SA_TOKEN_PATH")
	if saPath == "" {
		saPath = DefaultProjectedAPITokenPath
	}
	if saToken := readTrimmedToken(saPath); saToken != "" {
		req.Header.Set(K8sSATokenHeader, saToken)
	}

	if client == nil {
		client = defaultHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	snippet := jstext.Truncate(string(rawBody), 300)
	return fmt.Errorf("fleet-broker POST %s → %d %s", routePath, resp.StatusCode, snippet)
}

var defaultHTTPClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport}
}()

func RunWithEnv(ctx context.Context, lookup func(string) string) int {
	if lookup == nil {
		lookup = os.Getenv
	}
	logger := servicelogger.New("claim-ephemeral-writer")
	if err := Claim(ctx, lookup, defaultHTTPClient); err != nil {
		logger.ErrorWithFields("Ephemeral writer claim failed", map[string]any{
			"error": map[string]any{"message": err.Error()},
		})
		return 1
	}
	return 0
}

func Run(_ []string) int {
	return RunWithEnv(context.Background(), os.Getenv)
}
