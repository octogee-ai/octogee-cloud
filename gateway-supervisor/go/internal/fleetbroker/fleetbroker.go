package fleetbroker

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

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const (
	DefaultAPIURL                     = "http://octogee-api.octogee.svc.cluster.local:3001"
	DefaultProjectedAPITokenPath      = "/var/run/secrets/octogee-api/token"
	DefaultGatewayCredentialTokenPath = "/var/run/secrets/octogee-gateway-credentials/token"
	K8sSATokenHeader                  = "x-k8s-sa-token"
	GatewayCredentialTokenHeader      = "x-octogee-gateway-credential-token"
	InternalServiceKeyHeader          = "X-Internal-Service-Key"
	DefaultFetchTimeout               = 60 * time.Second
	RetiredVMBindingDenialReason      = "retired computer bindings may only reach final-checkpoint routes"
	GatewayBindingMismatchReason      = "request names a gatewayId other than the bound gateway"
	tenantDenialPrefix                = "forbidden: "
)

type HTTPError struct {
	Message      string
	Status       int
	DenialReason string
}

func (e *HTTPError) Error() string {
	return e.Message
}

func IsRetiredVMBindingDenial(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) &&
		httpErr.Status == http.StatusForbidden &&
		httpErr.DenialReason == RetiredVMBindingDenialReason
}

func IsGatewayBindingMismatch(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) &&
		httpErr.Status == http.StatusForbidden &&
		httpErr.DenialReason == GatewayBindingMismatchReason
}

func IsLoopbackOrigin(rawURL string) bool {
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

func ReadProjectedToken(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func GatewayCredentialHeaders(lookup func(string) string) (map[string]string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	tokenPath := strings.TrimSpace(lookup("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"))
	if tokenPath == "" {
		tokenPath = DefaultGatewayCredentialTokenPath
	}
	token := ReadProjectedToken(tokenPath)
	if token == "" {
		return nil, errors.New("projected gateway credential token unavailable")
	}
	return map[string]string{GatewayCredentialTokenHeader: token}, nil
}

type FetchOptions struct {
	Method                string
	URL                   string
	Headers               map[string]string
	Body                  []byte
	TokenPath             string
	InternalServiceKey    string
	HasInternalServiceKey bool
	RequireProjectedToken bool
	Timeout               time.Duration
	DisallowRedirects     bool
	LookupEnv             func(string) string
	HTTPClient            *http.Client
}

func InternalFetch(ctx context.Context, opts FetchOptions) (*http.Response, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	method := opts.Method
	if method == "" {
		method = http.MethodGet
	}

	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultFetchTimeout
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
	}

	var bodyReader io.Reader
	if opts.Body != nil {
		bodyReader = bytes.NewReader(opts.Body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, opts.URL, bodyReader)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	for k, v := range opts.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Del(InternalServiceKeyHeader)

	internalKey := opts.InternalServiceKey
	if !opts.HasInternalServiceKey {
		internalKey = lookup("INTERNAL_SERVICE_KEY")
	}
	if internalKey != "" && IsLoopbackOrigin(opts.URL) {
		req.Header.Set(InternalServiceKeyHeader, internalKey)
	}

	tokenPath := opts.TokenPath
	if tokenPath == "" {
		tokenPath = lookup("OCTOGEE_API_SA_TOKEN_PATH")
	}
	if tokenPath == "" {
		tokenPath = DefaultProjectedAPITokenPath
	}
	token := ReadProjectedToken(tokenPath)
	if opts.RequireProjectedToken && token == "" {
		if cancel != nil {
			cancel()
		}
		return nil, errors.New("projected service-account token unavailable")
	}
	if token != "" {
		req.Header.Set(K8sSATokenHeader, token)
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	if opts.DisallowRedirects {
		cloned := *client
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("redirect disallowed")
		}
		client = &cloned
	}

	resp, err := client.Do(req)
	if err != nil {
		timedOut := errors.Is(reqCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		if cancel != nil {
			cancel()
		}
		if timedOut {
			return nil, fmt.Errorf("internal-fetch: %s %s timed out after %dms: %w", method, opts.URL, timeout.Milliseconds(), err)
		}
		return nil, err
	}
	if cancel != nil {
		resp.Body = &cancelCloser{ReadCloser: resp.Body, cancel: cancel}
	}
	return resp, nil
}

type cancelCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func BaseURL(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if v := lookup("FLEET_BROKER_URL"); v != "" {
		return v
	}
	if v := lookup("OCTOGEE_API_URL"); v != "" {
		return v
	}
	return DefaultAPIURL
}

func tenantDenialReason(body string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed == nil {
		return ""
	}
	errVal, ok := parsed["error"].(string)
	if !ok || !strings.HasPrefix(errVal, tenantDenialPrefix) {
		return ""
	}
	return errVal[len(tenantDenialPrefix):]
}

func brokerHTTPError(routePath string, resp *http.Response, redactErrorBody bool) *HTTPError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	snippet := string(raw)
	if len(snippet) > 300 {
		snippet = snippet[:300]
	}
	msg := fmt.Sprintf("fleet-broker POST %s → %d %s", routePath, resp.StatusCode, snippet)
	if redactErrorBody {
		msg = fmt.Sprintf("fleet-broker POST %s → %d", routePath, resp.StatusCode)
	}
	denial := ""
	if resp.StatusCode == http.StatusForbidden {
		denial = tenantDenialReason(snippet)
	}
	return &HTTPError{
		Message:      msg,
		Status:       resp.StatusCode,
		DenialReason: denial,
	}
}

type ClientOptions struct {
	LookupEnv                func(string) string
	HTTPClient               *http.Client
	GatewayCredentialHeaders func() (map[string]string, error)
}

type Client struct {
	gatewayID                string
	revisionID               string
	lookupEnv                func(string) string
	httpClient               *http.Client
	gatewayCredentialHeaders func() (map[string]string, error)
}

func NewClient(gatewayID string, revisionID string, opts ClientOptions) *Client {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	if revisionID == "" {
		revisionID = gatewayID
	}
	credHeaders := opts.GatewayCredentialHeaders
	if credHeaders == nil {
		credHeaders = func() (map[string]string, error) {
			return GatewayCredentialHeaders(lookup)
		}
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{
		gatewayID:                gatewayID,
		revisionID:               revisionID,
		lookupEnv:                lookup,
		httpClient:               httpClient,
		gatewayCredentialHeaders: credHeaders,
	}
}

func (c *Client) postJSON(ctx context.Context, routePath string, body any, headers map[string]string, redactErrorBody bool) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	reqHeaders := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		reqHeaders[k] = v
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method:     http.MethodPost,
		URL:        BaseURL(c.lookupEnv) + routePath,
		Headers:    reqHeaders,
		Body:       payload,
		LookupEnv:  c.lookupEnv,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, brokerHTTPError(routePath, resp, redactErrorBody)
	}
	return io.ReadAll(resp.Body)
}

func (c *Client) postNoContent(ctx context.Context, routePath string, body any, headers map[string]string) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	reqHeaders := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		reqHeaders[k] = v
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method:     http.MethodPost,
		URL:        BaseURL(c.lookupEnv) + routePath,
		Headers:    reqHeaders,
		Body:       payload,
		LookupEnv:  c.lookupEnv,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return brokerHTTPError(routePath, resp, false)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

type BuilderIdentityOptions struct {
	NativeBoot         bool
	DurableRebuildHeld bool
}

func (c *Client) BuilderIdentity(ctx context.Context, opts BuilderIdentityOptions) (*identity.UserIdentity, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return nil, err
	}
	reqBody := map[string]any{"gatewayId": c.gatewayID}
	if opts.NativeBoot {
		reqBody["nativeBoot"] = true
	}
	if opts.DurableRebuildHeld {
		reqBody["durableRebuildHeld"] = true
	}
	raw, err := c.postJSON(ctx, identity.UserIdentityRoute, reqBody, headers, false)
	if err != nil {
		return nil, err
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	parsed, ok := identity.ParseUserIdentity(envelope["identity"], c.gatewayID)
	if !ok {
		return nil, fmt.Errorf("fleet-broker returned a malformed user identity for %s", c.gatewayID)
	}
	return parsed, nil
}

type AssignmentRosterEntry struct {
	UID            string
	State          string
	Epoch          int64
	RestorePending bool
}

func isAssignmentState(state string) bool {
	return state == "serving" || state == "quiescing" || state == "migrating"
}

func (c *Client) AssignmentRoster(ctx context.Context) ([]AssignmentRosterEntry, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return nil, err
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/assignment-roster", map[string]any{
		"gatewayId":  c.gatewayID,
		"revisionId": c.revisionID,
	}, headers, false)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("fleet-broker invalid assignment roster")
	}
	rows, ok := doc["assignments"].([]any)
	if !ok {
		return nil, errors.New("fleet-broker invalid assignment roster")
	}
	seen := make(map[string]struct{}, len(rows))
	out := make([]AssignmentRosterEntry, 0, len(rows))
	for _, v := range rows {
		row, ok := v.(map[string]any)
		if !ok || row == nil {
			return nil, errors.New("fleet-broker invalid assignment roster")
		}
		uid, ok := row["uid"].(string)
		if !ok || uid == "" {
			return nil, errors.New("fleet-broker invalid assignment roster")
		}
		if _, dup := seen[uid]; dup {
			return nil, errors.New("fleet-broker invalid assignment roster")
		}
		state, ok := row["state"].(string)
		if !ok || !isAssignmentState(state) {
			return nil, errors.New("fleet-broker invalid assignment roster")
		}
		epochFloat, ok := row["epoch"].(float64)
		if !ok || epochFloat < 0 || epochFloat != float64(int64(epochFloat)) || epochFloat > 9007199254740991 {
			return nil, errors.New("fleet-broker invalid assignment roster")
		}
		restorePending := false
		if rp, exists := row["restorePending"]; exists {
			b, ok := rp.(bool)
			if !ok || !b {
				return nil, errors.New("fleet-broker invalid assignment roster")
			}
			restorePending = true
		}
		seen[uid] = struct{}{}
		out = append(out, AssignmentRosterEntry{
			UID:            uid,
			State:          state,
			Epoch:          int64(epochFloat),
			RestorePending: restorePending,
		})
	}
	return out, nil
}

type NPMRegistryCredentials struct {
	RegistryURL string `json:"registryUrl"`
	Token       string `json:"token"`
	ExpiresAt   string `json:"expiresAt"`
}

func (c *Client) NPMRegistryCredentials(ctx context.Context, slug string) (NPMRegistryCredentials, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return NPMRegistryCredentials{}, err
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/npm-registry-credentials", map[string]any{
		"gatewayId": c.gatewayID,
		"slug":      slug,
	}, headers, true)
	if err != nil {
		return NPMRegistryCredentials{}, err
	}
	var creds NPMRegistryCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return NPMRegistryCredentials{}, err
	}
	return creds, nil
}

func (c *Client) UIDForSlug(ctx context.Context, slug string) (string, error) {
	raw, err := c.postJSON(ctx, "/internal/fleet/uid-for-slug", map[string]any{
		"gatewayId": c.gatewayID,
		"slug":      slug,
	}, nil, false)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	var doc struct {
		UID string `json:"uid"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	return doc.UID, nil
}

func (c *Client) SetToolchainStatus(ctx context.Context, uid string, status string) error {
	return c.postNoContent(ctx, "/internal/fleet/set-toolchain-status", map[string]any{
		"gatewayId": c.gatewayID,
		"uid":       uid,
		"status":    status,
	}, nil)
}
