package fleetbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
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

func IsNotFound(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound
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
		client = defaultHTTPClient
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

var defaultHTTPClient = newDefaultHTTPClient()

func CloseIdleConnections() {
	if defaultHTTPClient != nil {
		defaultHTTPClient.CloseIdleConnections()
	}
}

func newDefaultHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport}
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
	snippet := jstext.Truncate(string(raw), 300)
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
		httpClient = defaultHTTPClient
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
	CompletedTargetMigrationID  string
	RolledBackTargetMigrationID string
	NativeBoot                  bool
	DurableRebuildHeld          bool
}

func (c *Client) BuilderIdentity(ctx context.Context, opts BuilderIdentityOptions) (*identity.UserIdentity, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return nil, err
	}
	reqBody := map[string]any{"gatewayId": c.gatewayID}
	if opts.NativeBoot {
		reqBody["nativeBoot"] = true
		if opts.CompletedTargetMigrationID != "" {
			reqBody["completedTargetMigrationId"] = opts.CompletedTargetMigrationID
		}
		if opts.RolledBackTargetMigrationID != "" {
			reqBody["rolledBackTargetMigrationId"] = opts.RolledBackTargetMigrationID
		}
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
	if doc.UID == "" {
		return "", errors.New("fleet-broker missing slug owner")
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

type AssignedUserSnapshot struct {
	UID                string
	Slug               string
	ContextTemplateKey string
	PlanInputs         map[string]any
	Persona            map[string]any
}

func parseUserSnapshot(v any) (AssignedUserSnapshot, error) {
	row, ok := v.(map[string]any)
	if !ok || row == nil {
		return AssignedUserSnapshot{}, errors.New("fleet-broker user snapshot carries no planInputs; the API predates this gateway image")
	}
	planInputs, ok := row["planInputs"].(map[string]any)
	if !ok || planInputs == nil {
		return AssignedUserSnapshot{}, errors.New("fleet-broker user snapshot carries no planInputs; the API predates this gateway image")
	}
	ctk, ok := row["contextTemplateKey"].(string)
	if !ok || ctk == "" {
		return AssignedUserSnapshot{}, errors.New("fleet-broker user snapshot carries no contextTemplateKey; the API predates this gateway image")
	}
	rawPersona, hasPersona := row["persona"]
	var persona map[string]any
	if !hasPersona {
		return AssignedUserSnapshot{}, errors.New("fleet-broker user snapshot carries no persona; the API predates this gateway image")
	}
	if rawPersona != nil {
		p, ok := rawPersona.(map[string]any)
		if !ok || p == nil {
			return AssignedUserSnapshot{}, errors.New("fleet-broker user snapshot carries no persona; the API predates this gateway image")
		}
		persona = p
	}
	uid, _ := row["uid"].(string)
	slug, _ := row["slug"].(string)
	return AssignedUserSnapshot{
		UID:                uid,
		Slug:               slug,
		ContextTemplateKey: ctk,
		PlanInputs:         planInputs,
		Persona:            persona,
	}, nil
}

func (c *Client) AssignedUsers(ctx context.Context, completeOnly bool) ([]AssignedUserSnapshot, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return nil, err
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/assigned-users", map[string]any{
		"gatewayId":    c.gatewayID,
		"revisionId":   c.revisionID,
		"completeOnly": completeOnly,
	}, headers, false)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("fleet-broker invalid assigned-user roster")
	}
	rows, ok := doc["users"].([]any)
	if !ok {
		return nil, errors.New("fleet-broker invalid assigned-user roster")
	}
	out := make([]AssignedUserSnapshot, 0, len(rows))
	for _, row := range rows {
		snap, err := parseUserSnapshot(row)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	return out, nil
}

type OpenClawBootClaimInput struct {
	ReleaseKey    string
	OpenClawBuild string
}

type PostgresAgentStoreAnchor struct {
	AgentID string `json:"agentId"`
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

type SourceDoctorRequest struct {
	RequestID              string
	AgentIDs               []string
	HasPostgresAgentStores bool
	PostgresAgentStores    []PostgresAgentStoreAnchor
	HasSchedulerRecovery   bool
	SchedulerStateRecovery bool
}

type OpenClawBootClaim struct {
	Action       string
	SourceDoctor *SourceDoctorRequest
}

type OpenClawDoctorCompleteInput struct {
	ReleaseKey       string
	RequestID        string
	VerifiedAgentIDs []string
}

type OpenClawDoctorAssertInput struct {
	ReleaseKey string
	RequestID  string
}

func parseSourceDoctorClaim(raw any) (*SourceDoctorRequest, error) {
	if raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("invalid source Doctor request")
	}
	reqID, _ := m["requestId"].(string)
	rawIDs, hasIDs := m["agentIds"].([]any)
	var agentIDs []string
	if hasIDs {
		agentIDs = make([]string, 0, len(rawIDs))
		for _, item := range rawIDs {
			s, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid source Doctor request")
			}
			agentIDs = append(agentIDs, s)
		}
	}
	rawStores, hasStoresField := m["postgresAgentStores"]
	var stores []PostgresAgentStoreAnchor
	hasStores := hasStoresField && rawStores != nil
	if hasStores {
		arr, ok := rawStores.([]any)
		if !ok {
			return nil, errors.New("invalid source Doctor request")
		}
		stores = make([]PostgresAgentStoreAnchor, 0, len(arr))
		for _, item := range arr {
			sm, ok := item.(map[string]any)
			if !ok || sm == nil {
				return nil, errors.New("invalid source Doctor request")
			}
			aid, _ := sm["agentId"].(string)
			sid, _ := sm["storeId"].(string)
			sch, _ := sm["schema"].(string)
			stores = append(stores, PostgresAgentStoreAnchor{
				AgentID: aid,
				StoreID: sid,
				Schema:  sch,
			})
		}
	}
	rawSched, hasSched := m["schedulerStateRecovery"]
	schedVal := false
	if hasSched {
		b, ok := rawSched.(bool)
		if !ok {
			return nil, errors.New("invalid source Doctor request")
		}
		schedVal = b
	}
	return &SourceDoctorRequest{
		RequestID:              reqID,
		AgentIDs:               agentIDs,
		HasPostgresAgentStores: hasStores,
		PostgresAgentStores:    stores,
		HasSchedulerRecovery:   hasSched,
		SchedulerStateRecovery: schedVal,
	}, nil
}

func (c *Client) ClaimOpenClawBoot(ctx context.Context, input OpenClawBootClaimInput) (OpenClawBootClaim, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return OpenClawBootClaim{}, err
	}
	body := map[string]any{
		"gatewayId":  c.gatewayID,
		"revisionId": c.revisionID,
		"releaseKey": input.ReleaseKey,
	}
	if input.OpenClawBuild != "" {
		body["openclawBuild"] = input.OpenClawBuild
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/openclaw-boot/claim", body, headers, false)
	if err != nil {
		return OpenClawBootClaim{}, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return OpenClawBootClaim{}, err
	}
	action, _ := doc["action"].(string)
	sd, err := parseSourceDoctorClaim(doc["sourceDoctor"])
	if err != nil {
		return OpenClawBootClaim{}, err
	}
	return OpenClawBootClaim{
		Action:       action,
		SourceDoctor: sd,
	}, nil
}

func (c *Client) CompleteOpenClawDoctor(ctx context.Context, input OpenClawDoctorCompleteInput) error {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return err
	}
	return c.postNoContent(ctx, "/internal/fleet/openclaw-boot/doctor-complete", map[string]any{
		"gatewayId":        c.gatewayID,
		"revisionId":       c.revisionID,
		"releaseKey":       input.ReleaseKey,
		"requestId":        input.RequestID,
		"verifiedAgentIds": input.VerifiedAgentIDs,
	}, headers)
}

func (c *Client) AssertOpenClawDoctor(ctx context.Context, input OpenClawDoctorAssertInput) error {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return err
	}
	return c.postNoContent(ctx, "/internal/fleet/openclaw-boot/doctor-current", map[string]any{
		"gatewayId":  c.gatewayID,
		"revisionId": c.revisionID,
		"releaseKey": input.ReleaseKey,
		"requestId":  input.RequestID,
	}, headers)
}

func (c *Client) CompleteOpenClawBoot(ctx context.Context, input OpenClawBootClaimInput) error {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return err
	}
	body := map[string]any{
		"gatewayId":  c.gatewayID,
		"revisionId": c.revisionID,
		"releaseKey": input.ReleaseKey,
	}
	if input.OpenClawBuild != "" {
		body["openclawBuild"] = input.OpenClawBuild
	}
	return c.postNoContent(ctx, "/internal/fleet/openclaw-boot/healthy", body, headers)
}

type BlobSignedURL struct {
	Storage         string            `json:"storage,omitempty"`
	URL             string            `json:"url"`
	Method          string            `json:"method"`
	GCSPath         string            `json:"gcsPath"`
	ExpiresAt       string            `json:"expiresAt"`
	RequiredHeaders map[string]string `json:"requiredHeaders,omitempty"`
}

type BlobMaterializationReadInput struct {
	Slug      string
	Path      string
	Size      int64
	SHA256    string
	Workspace bool
}

type BlobMaterialization struct {
	Download   BlobSignedURL `json:"download"`
	Generation string        `json:"generation"`
	Size       int64         `json:"size"`
	MD5Hash    string        `json:"md5Hash"`
}

func (c *Client) WorkspaceManifestReadURL(ctx context.Context, slug, projectSlug string) (BlobSignedURL, error) {
	routePath := "/internal/fleet/blob/manifest/read-url"
	body := map[string]any{
		"gatewayId": c.gatewayID,
		"slug":      slug,
	}
	var headers map[string]string
	if projectSlug != "" {
		routePath = "/internal/fleet/blob/materialization/manifest/read-url"
		body["projectSlug"] = projectSlug
		var err error
		headers, err = c.gatewayCredentialHeaders()
		if err != nil {
			return BlobSignedURL{}, err
		}
	}
	raw, err := c.postJSON(ctx, routePath, body, headers, false)
	if err != nil {
		return BlobSignedURL{}, err
	}
	var res BlobSignedURL
	if err := json.Unmarshal(raw, &res); err != nil {
		return BlobSignedURL{}, err
	}
	return res, nil
}

func (c *Client) BlobMaterializationReadURL(ctx context.Context, input BlobMaterializationReadInput) (BlobMaterialization, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return BlobMaterialization{}, err
	}
	body := map[string]any{
		"gatewayId": c.gatewayID,
		"slug":      input.Slug,
		"path":      input.Path,
		"size":      input.Size,
	}
	if input.SHA256 != "" {
		body["sha256"] = input.SHA256
	}
	if input.Workspace {
		body["workspace"] = true
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/blob/materialization/read-url", body, headers, false)
	if err != nil {
		return BlobMaterialization{}, err
	}
	var res BlobMaterialization
	if err := json.Unmarshal(raw, &res); err != nil {
		return BlobMaterialization{}, err
	}
	return res, nil
}

type ConfiguredUserProjectCredential struct {
	ProjectID string `json:"projectId"`
	AgentID   string `json:"agentId"`
	AccountID string `json:"accountId"`
	Token     string `json:"token"`
}

type AgentLook struct {
	Style string `json:"style"`
	Color string `json:"color"`
}

type ConfiguredUserDesk struct {
	BuilderName string    `json:"builderName"`
	AgentName   string    `json:"agentName"`
	Look        AgentLook `json:"look"`
	TimeZone    *string   `json:"timeZone"`
}

type ConfiguredUserBootstrap struct {
	UID                string                            `json:"uid"`
	Slug               string                            `json:"slug"`
	AgentID            string                            `json:"agentId"`
	AccountID          string                            `json:"accountId"`
	CoachToken         string                            `json:"coachToken"`
	ProjectCredentials []ConfiguredUserProjectCredential `json:"projectCredentials"`
	Desk               any                               `json:"desk"`
}

func (c *Client) ConfiguredUserBootstrap(ctx context.Context, slug string) (ConfiguredUserBootstrap, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return ConfiguredUserBootstrap{}, err
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/configured-builder-bootstrap", map[string]any{
		"gatewayId":  c.gatewayID,
		"revisionId": c.revisionID,
		"slug":       slug,
	}, headers, false)
	if err != nil {
		return ConfiguredUserBootstrap{}, err
	}
	var doc struct {
		Bootstrap ConfiguredUserBootstrap `json:"bootstrap"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ConfiguredUserBootstrap{}, err
	}
	return doc.Bootstrap, nil
}

func (c *Client) ProvisionMattermost(ctx context.Context, uid string) (map[string]any, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return nil, err
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/provision-mattermost", map[string]any{
		"gatewayId": c.gatewayID,
		"uid":       uid,
	}, headers, false)
	if err != nil {
		return nil, err
	}
	var doc struct {
		MMUpdate map[string]any `json:"mmUpdate"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc.MMUpdate, nil
}

func (c *Client) SetMattermostFields(ctx context.Context, uid string, mmUpdate map[string]any) error {
	return c.postNoContent(ctx, "/internal/fleet/set-mattermost-fields", map[string]any{
		"gatewayId": c.gatewayID,
		"uid":       uid,
		"mmUpdate":  mmUpdate,
	}, nil)
}

func (c *Client) EnsureAgentIds(ctx context.Context, uid string, agentIds []string) error {
	return c.postNoContent(ctx, "/internal/fleet/set-agent-ids", map[string]any{
		"gatewayId": c.gatewayID,
		"uid":       uid,
		"agentIds":  agentIds,
	}, nil)
}

type AgentAnchor struct {
	AgentID string `json:"agentId"`
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

type GatewayStateAnchor struct {
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

type AuxiliaryAnchor struct {
	Family  string `json:"family"`
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

type FreshRuntimeStoreRestore struct {
	MigrationID     string `json:"migrationId"`
	AssignmentEpoch int64  `json:"assignmentEpoch"`
	AttemptID       string `json:"attemptId"`
}

type AgentAnchorMigration struct {
	MigrationID     string `json:"migrationId"`
	ClaimStartedAt  int64  `json:"claimStartedAt"`
	SourceGatewayID string `json:"sourceGatewayId"`
	SourceEpoch     int64  `json:"sourceEpoch"`
}

type AgentAnchorsResponse struct {
	InactiveProjectAgentIDs  []string               `json:"inactiveProjectAgentIds,omitempty"`
	RemovedProjectAgentIDs   []string               `json:"removedProjectAgentIds,omitempty"`
	ProjectStoreGenerations  map[string]string      `json:"projectStoreGenerations,omitempty"`
	MattermostUserID         string                 `json:"mattermostUserId,omitempty"`
	ArchivedAgentIDs         []string               `json:"archivedAgentIds,omitempty"`
	FreshRuntimeStoreState   string                 `json:"freshRuntimeStoreState,omitempty"`
	SourceAnchorFingerprints []string               `json:"sourceAnchorFingerprints,omitempty"`
	TranscriptSources        []AgentAnchor          `json:"transcriptSources,omitempty"`
	SharedToShared           bool                   `json:"sharedToShared,omitempty"`
	BuilderToShared          bool                   `json:"builderToShared,omitempty"`
	Migration                *AgentAnchorMigration  `json:"migration,omitempty"`
	Anchors                  []AgentAnchor          `json:"anchors"`
	State                    *GatewayStateAnchor    `json:"state,omitempty"`
	Auxiliary                []AuxiliaryAnchor      `json:"auxiliary,omitempty"`
	Assignment               *AssignmentRosterEntry `json:"assignment,omitempty"`
}

type ReadAgentAnchorsInput struct {
	Slug                     string                    `json:"slug"`
	UID                      string                    `json:"uid,omitempty"`
	MigrationID              string                    `json:"migrationId,omitempty"`
	FreshRuntimeStoreRestore *FreshRuntimeStoreRestore `json:"freshRuntimeStoreRestore,omitempty"`
	ConfiguredAgentIDs       []string                  `json:"configuredAgentIds,omitempty"`
}

func (c *Client) ReadAgentAnchors(ctx context.Context, input ReadAgentAnchorsInput) (AgentAnchorsResponse, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return AgentAnchorsResponse{}, err
	}
	body := map[string]any{
		"gatewayId":  c.gatewayID,
		"revisionId": c.revisionID,
		"slug":       input.Slug,
	}
	if input.UID != "" {
		body["uid"] = input.UID
	}
	if input.MigrationID != "" {
		body["migrationId"] = input.MigrationID
	}
	if input.FreshRuntimeStoreRestore != nil {
		body["freshRuntimeStoreRestore"] = input.FreshRuntimeStoreRestore
	}
	if len(input.ConfiguredAgentIDs) > 0 {
		body["configuredAgentIds"] = input.ConfiguredAgentIDs
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/agent-anchors/read", body, headers, false)
	if err != nil {
		return AgentAnchorsResponse{}, err
	}
	var res AgentAnchorsResponse
	if err := json.Unmarshal(raw, &res); err != nil {
		return AgentAnchorsResponse{}, err
	}
	return res, nil
}

type ReportAgentAnchorsInput struct {
	SupportsRemovedProjectAgentIDs bool                      `json:"supportsRemovedProjectAgentIds,omitempty"`
	ProjectStoreBirths             map[string]string         `json:"projectStoreBirths,omitempty"`
	Slug                           string                    `json:"slug"`
	UID                            string                    `json:"uid,omitempty"`
	Migration                      *AgentAnchorMigration     `json:"migration,omitempty"`
	AssignmentEpoch                *int64                    `json:"assignmentEpoch,omitempty"`
	AssignmentState                string                    `json:"assignmentState,omitempty"`
	Anchors                        []AgentAnchor             `json:"anchors"`
	ConfiguredAgentIDs             []string                  `json:"configuredAgentIds"`
	FreshRuntimeStoreRestore       *FreshRuntimeStoreRestore `json:"freshRuntimeStoreRestore,omitempty"`
	State                          *GatewayStateAnchor       `json:"state,omitempty"`
	Auxiliary                      []AuxiliaryAnchor         `json:"auxiliary,omitempty"`
}

func (c *Client) ReportAgentAnchors(ctx context.Context, input ReportAgentAnchorsInput) error {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return err
	}
	body := map[string]any{
		"gatewayId":          c.gatewayID,
		"revisionId":         c.revisionID,
		"slug":               input.Slug,
		"anchors":            input.Anchors,
		"configuredAgentIds": input.ConfiguredAgentIDs,
	}
	if input.UID != "" {
		body["uid"] = input.UID
	}
	if input.Migration != nil {
		body["migration"] = input.Migration
	}
	if input.AssignmentEpoch != nil {
		body["assignmentEpoch"] = *input.AssignmentEpoch
	}
	if input.AssignmentState != "" {
		body["assignmentState"] = input.AssignmentState
	}
	if input.FreshRuntimeStoreRestore != nil {
		body["freshRuntimeStoreRestore"] = input.FreshRuntimeStoreRestore
	}
	if input.State != nil {
		body["state"] = input.State
	}
	if len(input.Auxiliary) > 0 {
		body["auxiliary"] = input.Auxiliary
	}
	if input.SupportsRemovedProjectAgentIDs {
		body["supportsRemovedProjectAgentIds"] = true
	}
	if len(input.ProjectStoreBirths) > 0 {
		body["projectStoreBirths"] = input.ProjectStoreBirths
	}
	return c.postNoContent(ctx, "/internal/fleet/agent-anchors/report", body, headers)
}

type PreStopFlushStep struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

type PreStopFlushResult struct {
	OK                 bool               `json:"ok"`
	DurationMs         int64              `json:"durationMs"`
	SystemConfigCommit string             `json:"systemConfigCommit,omitempty"`
	Steps              []PreStopFlushStep `json:"steps"`
}

type PreStopFlushEvent struct {
	GatewayClass string              `json:"gatewayClass"`
	Phase        string              `json:"phase"`
	Reason       string              `json:"reason"`
	Result       *PreStopFlushResult `json:"result,omitempty"`
}

func (c *Client) RecordPreStopFlush(ctx context.Context, event PreStopFlushEvent, timeout time.Duration) error {
	body := map[string]any{
		"gatewayId":    c.gatewayID,
		"gatewayClass": event.GatewayClass,
		"phase":        event.Phase,
		"reason":       event.Reason,
	}
	if event.Result != nil {
		body["result"] = event.Result
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method:     http.MethodPost,
		URL:        BaseURL(c.lookupEnv) + "/internal/fleet/prestop-flush",
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       payload,
		Timeout:    timeout,
		LookupEnv:  c.lookupEnv,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return brokerHTTPError("/internal/fleet/prestop-flush", resp, false)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (c *Client) ProvisionedUserSlugs(ctx context.Context) ([]string, error) {
	headers, err := c.gatewayCredentialHeaders()
	if err != nil {
		return nil, err
	}
	raw, err := c.postJSON(ctx, "/internal/fleet/assigned-users", map[string]any{
		"gatewayId":    c.gatewayID,
		"revisionId":   c.revisionID,
		"completeOnly": true,
	}, headers, false)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("fleet-broker invalid assigned-user roster")
	}
	rows, ok := doc["users"].([]any)
	if !ok {
		return nil, errors.New("fleet-broker invalid assigned-user roster")
	}
	slugs := make([]string, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok || m == nil {
			return nil, errors.New("fleet-broker assigned-user roster entry carries no slug")
		}
		slug, ok := m["slug"].(string)
		if !ok || slug == "" {
			return nil, errors.New("fleet-broker assigned-user roster entry carries no slug")
		}
		slugs = append(slugs, slug)
	}
	return slugs, nil
}

func (c *Client) BlobDownloadURL(ctx context.Context, slug, relPath string) (BlobSignedURL, error) {
	raw, err := c.postJSON(ctx, "/internal/fleet/blob/download-url", map[string]any{
		"gatewayId": c.gatewayID,
		"slug":      slug,
		"path":      relPath,
	}, nil, false)
	if err != nil {
		return BlobSignedURL{}, err
	}
	var res BlobSignedURL
	if err := json.Unmarshal(raw, &res); err != nil {
		return BlobSignedURL{}, err
	}
	return res, nil
}

func (c *Client) BlobUploadURL(ctx context.Context, slug, relPath, mimeType string, size int64) (BlobSignedURL, error) {
	raw, err := c.postJSON(ctx, "/internal/fleet/blob/upload-url", map[string]any{
		"gatewayId": c.gatewayID,
		"slug":      slug,
		"path":      relPath,
		"mimeType":  mimeType,
		"size":      size,
	}, nil, false)
	if err != nil {
		return BlobSignedURL{}, err
	}
	var res BlobSignedURL
	if err := json.Unmarshal(raw, &res); err != nil {
		return BlobSignedURL{}, err
	}
	return res, nil
}

func (c *Client) WorkspaceManifestWriteURL(ctx context.Context, slug, ifGenerationMatch string, size int64) (BlobSignedURL, error) {
	raw, err := c.postJSON(ctx, "/internal/fleet/blob/manifest/write-url", map[string]any{
		"gatewayId":         c.gatewayID,
		"slug":              slug,
		"ifGenerationMatch": ifGenerationMatch,
		"size":              size,
	}, nil, false)
	if err != nil {
		return BlobSignedURL{}, err
	}
	var res BlobSignedURL
	if err := json.Unmarshal(raw, &res); err != nil {
		return BlobSignedURL{}, err
	}
	return res, nil
}

func namesBrokerError(raw []byte, expected string) bool {
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return false
	}
	v, _ := parsed["error"].(string)
	return v == expected
}

func (c *Client) ReleaseGitKey(ctx context.Context, slug, publicKey string) (string, error) {
	const routePath = "/internal/fleet/git-key/release"
	payload, err := json.Marshal(map[string]string{
		"slug":      slug,
		"publicKey": publicKey,
	})
	if err != nil {
		return "", err
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method:     http.MethodPost,
		URL:        BaseURL(c.lookupEnv) + routePath,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       payload,
		LookupEnv:  c.lookupEnv,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return "released", nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusConflict && namesBrokerError(raw, "provisioning_service_not_configured") {
		return "not-configured", nil
	}
	if resp.StatusCode == http.StatusNotFound && namesBrokerError(raw, "not_found") {
		return "unknown-user", nil
	}
	snippet := jstext.Truncate(string(raw), 300)
	return "", &HTTPError{
		Message: fmt.Sprintf("fleet-broker POST %s → %d %s", routePath, resp.StatusCode, snippet),
		Status:  resp.StatusCode,
	}
}

func byokBrokerBaseURL(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	configured := lookup("FLEET_BROKER_URL")
	if configured == "" {
		configured = lookup("OCTOGEE_API_URL")
	}
	if configured != "" {
		return strings.TrimRight(configured, "/")
	}
	ns := strings.TrimSpace(lookup("CONTROL_PLANE_NAMESPACE"))
	if ns == "" {
		ns = strings.TrimSpace(lookup("K8S_NAMESPACE"))
	}
	if ns == "" {
		ns = "octogee"
	}
	return fmt.Sprintf("http://octogee-api.%s.svc.cluster.local:3001", ns)
}

type ByosubPushResult struct {
	Changed   bool
	Destroyed int64
}

func (c *Client) PushByosubCred(ctx context.Context, agentID, provider, credential string) (ByosubPushResult, error) {
	payload, err := json.Marshal(map[string]string{
		"agentId":    agentID,
		"provider":   provider,
		"credential": credential,
	})
	if err != nil {
		return ByosubPushResult{}, err
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method:     http.MethodPost,
		URL:        byokBrokerBaseURL(c.lookupEnv) + "/internal/byok/byosub-cred-syncback",
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       payload,
		LookupEnv:  c.lookupEnv,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return ByosubPushResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return ByosubPushResult{}, fmt.Errorf("byosub-cred-syncback %d %s", resp.StatusCode, string(raw))
	}
	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return ByosubPushResult{}, errors.New("byosub-cred-syncback: malformed broker response")
	}
	changed, okC := doc["changed"].(bool)
	destroyed, okD := doc["destroyed"].(float64)
	if !okC || !okD || math.IsNaN(destroyed) || math.IsInf(destroyed, 0) {
		return ByosubPushResult{}, errors.New("byosub-cred-syncback: malformed broker response")
	}
	return ByosubPushResult{Changed: changed, Destroyed: int64(destroyed)}, nil
}

func (c *Client) SignalSubscriptionNeedsReauth(ctx context.Context, gatewayID, agentID, provider string, observedAt int64) error {
	payload, err := json.Marshal(map[string]any{
		"gatewayId":  gatewayID,
		"agentId":    agentID,
		"provider":   provider,
		"observedAt": observedAt,
		"state":      "needs_reauth",
	})
	if err != nil {
		return err
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method:                http.MethodPost,
		URL:                   byokBrokerBaseURL(c.lookupEnv) + "/api/model-credentials/subscription/auth-state",
		Headers:               map[string]string{"Content-Type": "application/json"},
		Body:                  payload,
		RequireProjectedToken: true,
		LookupEnv:             c.lookupEnv,
		HTTPClient:            c.httpClient,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("subscription auth-state %d %s", resp.StatusCode, string(raw))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
