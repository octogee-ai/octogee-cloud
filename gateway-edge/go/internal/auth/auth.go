package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	GatewayK8sSATokenHeader       = "x-k8s-sa-token"
	GatewayInternalKeyHeader      = "x-internal-service-key"
	DefaultProjectedAPITokenPath  = "/var/run/secrets/octogee-api/token"
	GatewayCredentialTokenHeader  = "x-octogee-gateway-credential-token"
	DefaultGatewayCredTokenPath   = "/var/run/secrets/octogee-gateway-credentials/token"
	SidecarBrokerTokenHeader      = "x-octogee-sidecar-broker-token"
	DefaultSidecarBrokerTokenPath = "/var/run/secrets/octogee-sidecar-broker/token"
	TokenReviewAudience           = "octogee-api"
	DefaultK8sSATokenPath         = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultK8sCAPath              = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	UserIdentityBrokerPath        = "/internal/user-identity/verify"
	UserIdentityBrokerTimeout     = 5 * time.Second
	DefaultInternalFetchTimeout   = 60 * time.Second
	IsolatedGatewaySAPrefix       = "octogee-gw-"
	GatewayIDMaxLength            = 32
	ProofWindowMs                 = 30_000
	ControlUICommand              = "control-ui"
)

type uidCtxKey struct{}
type authTimeCtxKey struct{}

func WithAuthenticatedUser(ctx context.Context, uid string, authTime *int64) context.Context {
	ctx = context.WithValue(ctx, uidCtxKey{}, uid)
	if authTime != nil {
		ctx = context.WithValue(ctx, authTimeCtxKey{}, *authTime)
	}
	return ctx
}

func UIDFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(uidCtxKey{}).(string)
	return v, ok && v != ""
}

func AuthTimeFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(authTimeCtxKey{}).(int64)
	return v, ok
}

func DualReadGatewayClassValue(v string) string {
	if v == "builder" {
		return "isolated"
	}
	return v
}

func IsIsolatedGatewayClassValue(v string) bool {
	return DualReadGatewayClassValue(v) == "isolated"
}

func isGatewayIDEndpoint(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func IsValidGatewayID(id string) bool {
	if len(id) == 0 || len(id) > GatewayIDMaxLength {
		return false
	}
	if !isGatewayIDEndpoint(id[0]) || !isGatewayIDEndpoint(id[len(id)-1]) {
		return false
	}
	for i := 1; i < len(id)-1; i++ {
		if !isGatewayIDEndpoint(id[i]) && id[i] != '-' {
			return false
		}
	}
	return true
}

func IsolatedGatewayServiceAccountName(gatewayID string) string {
	return IsolatedGatewaySAPrefix + gatewayID
}

var validNamespaceLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

func TrustedBrokerBaseURL(raw string, getenv func(string) string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("broker URL must be an absolute http(s) URL")
	}
	host := strings.ToLower(u.Hostname())
	expectedNS := strings.TrimSpace(getenv("CONTROL_PLANE_NAMESPACE"))
	if expectedNS == "" {
		expectedNS = strings.TrimSpace(getenv("K8S_NAMESPACE"))
	}
	namespaced := expectedNS != "" &&
		validNamespaceLabelRe.MatchString(expectedNS) &&
		host == "octogee-api."+expectedNS+".svc.cluster.local"
	if host != "octogee-api" && !namespaced && host != "localhost" && host != "127.0.0.1" {
		return "", errors.New("broker URL must target octogee-api or localhost")
	}
	return trimmed, nil
}

func isLoopbackOrigin(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func readTokenFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

type InternalFetchOptions struct {
	InternalServiceKey    string
	TokenPath             string
	RequireProjectedToken bool
	Timeout               time.Duration
	Client                *http.Client
	Getenv                func(string) string
}

func SidecarBrokerHeaders(tokenPath string, getenv func(string) string) (http.Header, error) {
	if tokenPath == "" {
		if getenv != nil {
			tokenPath = strings.TrimSpace(getenv("OCTOGEE_SIDECAR_BROKER_TOKEN_PATH"))
		}
		if tokenPath == "" {
			tokenPath = DefaultSidecarBrokerTokenPath
		}
	}
	tok := readTokenFile(tokenPath)
	if tok == "" {
		return nil, errors.New("projected sidecar broker token unavailable")
	}
	h := make(http.Header)
	h.Set(SidecarBrokerTokenHeader, tok)
	return h, nil
}

func GatewayCredentialHeaders(tokenPath string, getenv func(string) string) (http.Header, error) {
	if tokenPath == "" {
		if getenv != nil {
			tokenPath = strings.TrimSpace(getenv("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"))
		}
		if tokenPath == "" {
			tokenPath = DefaultGatewayCredTokenPath
		}
	}
	tok := readTokenFile(tokenPath)
	if tok == "" {
		return nil, errors.New("projected gateway credential token unavailable")
	}
	h := make(http.Header)
	h.Set(GatewayCredentialTokenHeader, tok)
	return h, nil
}

func InternalFetch(ctx context.Context, method, rawURL string, headers http.Header, body []byte, opts InternalFetchOptions) (*http.Response, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	hdr := make(http.Header)
	for k, vals := range headers {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	hdr.Del("X-Internal-Service-Key")
	serviceKey := opts.InternalServiceKey
	if serviceKey == "" {
		serviceKey = getenv("INTERNAL_SERVICE_KEY")
	}
	if serviceKey != "" && isLoopbackOrigin(rawURL) {
		hdr.Set("X-Internal-Service-Key", serviceKey)
	}
	tokenPath := opts.TokenPath
	if tokenPath == "" {
		tokenPath = strings.TrimSpace(getenv("OCTOGEE_API_SA_TOKEN_PATH"))
	}
	if tokenPath == "" {
		tokenPath = DefaultProjectedAPITokenPath
	}
	tok := readTokenFile(tokenPath)
	if opts.RequireProjectedToken && tok == "" {
		return nil, errors.New("projected service-account token unavailable")
	}
	if tok != "" {
		hdr.Set(GatewayK8sSATokenHeader, tok)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultInternalFetchTimeout
	}
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header = hdr
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	bounded := *client
	if bounded.Timeout == 0 || bounded.Timeout > timeout {
		bounded.Timeout = timeout
	}
	return bounded.Do(req)
}

var ErrUserCredentialRejected = errors.New("user credential rejected")

type VerifiedUser struct {
	UID      string
	AuthTime *int64
	User     map[string]any
}

type UserIdentityProvider interface {
	VerifyBearer(ctx context.Context, token string) (VerifiedUser, error)
	LoadUser(ctx context.Context, uid string) (map[string]any, error)
}

func FlushGlobalCaches() {
	googleSigningKeys.Flush()
	flushDefaultK8sReviewers()
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func ReloadProjectedTokens(getenv func(string) string) int {
	if getenv == nil {
		getenv = os.Getenv
	}
	seen := make(map[string]struct{}, 5)
	paths := []string{
		strings.TrimSpace(getenv("OCTOGEE_API_SA_TOKEN_PATH")),
		DefaultProjectedAPITokenPath,
		strings.TrimSpace(getenv("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH")),
		DefaultGatewayCredTokenPath,
		strings.TrimSpace(getenv("OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH")),
		strings.TrimSpace(getenv("OCTOGEE_SIDECAR_BROKER_TOKEN_PATH")),
		DefaultSidecarBrokerTokenPath,
		DefaultK8sSATokenPath,
		strings.TrimSpace(getenv("OPENCLAW_GATEWAY_DEVICE_TOKEN_PATH")),
	}
	reloaded := 0
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		if readTokenFile(p) != "" {
			reloaded++
		}
	}
	return reloaded
}

type cachedUserAnswer struct {
	verified    VerifiedUser
	expiresAtMs int64
}

type BrokeredUserIdentityProvider struct {
	brokerURL         string
	gatewayID         string
	client            *http.Client
	tokenPath         string
	credentialHeaders func() (http.Header, error)
	now               func() time.Time
	getenv            func(string) string

	mu          sync.Mutex
	generation  uint64
	byBearer    map[string]cachedUserAnswer
	bearerOrder []string
	byUID       map[string]cachedUserAnswer
	uidOrder    []string
	answerTTL   time.Duration
	maxEntries  int
}

type BrokeredUserIdentityOptions struct {
	BrokerURL         string
	GatewayID         string
	Client            *http.Client
	TokenPath         string
	CredentialHeaders func() (http.Header, error)
	Now               func() time.Time
	AnswerTTL         time.Duration
	Getenv            func(string) string
}

const DefaultUserIdentityCacheTTL = 15 * time.Second

func NewBrokeredUserIdentityProvider(opts BrokeredUserIdentityOptions) (*BrokeredUserIdentityProvider, error) {
	if !IsValidGatewayID(opts.GatewayID) {
		return nil, fmt.Errorf("the gateway id is not valid: %q", opts.GatewayID)
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	credFn := opts.CredentialHeaders
	if credFn == nil {
		credFn = func() (http.Header, error) {
			if getenv("GATEWAY_RUNTIME_KIND") != "gce-vm" {
				return SidecarBrokerHeaders("", getenv)
			}
			// The VM agent refreshes this projection separately from the
			// tenant token. Never substitute the general sidecar credential.
			proof := readTokenFile(strings.TrimSpace(getenv("OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH")))
			if proof == "" {
				return nil, errors.New("VM user identity proof unavailable")
			}
			h := make(http.Header)
			h.Set("x-octogee-vm-user-identity-token", proof)
			return h, nil
		}
	}
	ttl := opts.AnswerTTL
	if ttl <= 0 {
		if raw := strings.TrimSpace(getenv("USER_IDENTITY_CACHE_TTL_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				ttl = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if ttl <= 0 {
		ttl = DefaultUserIdentityCacheTTL
	}
	// The user and workload proofs belong solely to the configured broker.
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	identityClient := *client
	identityClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &BrokeredUserIdentityProvider{
		brokerURL:         strings.TrimRight(opts.BrokerURL, "/"),
		gatewayID:         opts.GatewayID,
		client:            &identityClient,
		tokenPath:         opts.TokenPath,
		credentialHeaders: credFn,
		now:               now,
		getenv:            getenv,
		byBearer:          make(map[string]cachedUserAnswer),
		byUID:             make(map[string]cachedUserAnswer),
		answerTTL:         ttl,
		maxEntries:        5000,
	}, nil
}

func (p *BrokeredUserIdentityProvider) ask(ctx context.Context, token string) (VerifiedUser, error) {
	credHdrs, err := p.credentialHeaders()
	if err != nil {
		return VerifiedUser{}, err
	}
	hdr := make(http.Header)
	hdr.Set("Authorization", "Bearer "+token)
	hdr.Set("Content-Type", "application/json")
	for k, vals := range credHdrs {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	payload, _ := json.Marshal(map[string]string{"gatewayId": p.gatewayID})
	resp, err := InternalFetch(ctx, http.MethodPost, p.brokerURL+UserIdentityBrokerPath, hdr, payload, InternalFetchOptions{
		Client:                p.client,
		TokenPath:             p.tokenPath,
		RequireProjectedToken: p.getenv("GATEWAY_RUNTIME_KIND") == "gce-vm",
		Timeout:               UserIdentityBrokerTimeout,
		Getenv:                p.getenv,
	})
	if err != nil {
		return VerifiedUser{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return VerifiedUser{}, fmt.Errorf("%w: platform API rejected bearer", ErrUserCredentialRejected)
	}
	if resp.StatusCode != http.StatusOK {
		return VerifiedUser{}, fmt.Errorf("user identity broker answered HTTP %d", resp.StatusCode)
	}
	var body struct {
		UID      string         `json:"uid"`
		AuthTime *int64         `json:"authTime"`
		User     map[string]any `json:"user"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return VerifiedUser{}, errors.New("user identity broker returned invalid JSON")
	}
	if body.UID == "" {
		return VerifiedUser{}, errors.New("user identity broker answered without a uid")
	}
	if lifecycle, ok := body.User["accountLifecycle"].(map[string]any); ok {
		if status, _ := lifecycle["status"].(string); status != "" && status != "active" {
			return VerifiedUser{}, fmt.Errorf("%w: account lifecycle is %s", ErrUserCredentialRejected, status)
		}
	}
	return VerifiedUser{
		UID:      body.UID,
		AuthTime: body.AuthTime,
		User:     body.User,
	}, nil
}

func rememberBounded(m map[string]cachedUserAnswer, order *[]string, key string, val cachedUserAnswer, max int) {
	if _, exists := m[key]; !exists {
		*order = append(*order, key)
	}
	m[key] = val
	for len(m) > max && len(*order) > 0 {
		oldest := (*order)[0]
		(*order)[0] = ""
		*order = (*order)[1:]
		delete(m, oldest)
	}
	if cap(*order) > max*2 && len(*order) <= max {
		compacted := make([]string, len(*order))
		copy(compacted, *order)
		*order = compacted
	}
}

func (p *BrokeredUserIdentityProvider) VerifyBearer(ctx context.Context, token string) (VerifiedUser, error) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	nowMs := p.now().UnixMilli()
	p.mu.Lock()
	gen := p.generation
	cached, ok := p.byBearer[key]
	if ok && cached.expiresAtMs <= nowMs {
		delete(p.byBearer, key)
		ok = false
	}
	p.mu.Unlock()
	if ok {
		return cached.verified, nil
	}
	verified, err := p.ask(ctx, token)
	if err != nil {
		if errors.Is(err, ErrUserCredentialRejected) {
			p.mu.Lock()
			delete(p.byBearer, key)
			p.mu.Unlock()
		}
		return VerifiedUser{}, err
	}
	entry := cachedUserAnswer{verified: verified, expiresAtMs: p.now().UnixMilli() + p.answerTTL.Milliseconds()}
	p.mu.Lock()
	if p.generation == gen {
		rememberBounded(p.byBearer, &p.bearerOrder, key, entry, p.maxEntries)
		rememberBounded(p.byUID, &p.uidOrder, verified.UID, entry, p.maxEntries)
	}
	p.mu.Unlock()
	return verified, nil
}

func (p *BrokeredUserIdentityProvider) Flush() {
	p.mu.Lock()
	p.generation++
	clear(p.byBearer)
	p.bearerOrder = nil
	clear(p.byUID)
	p.uidOrder = nil
	p.mu.Unlock()
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
}

func (p *BrokeredUserIdentityProvider) LoadUser(_ context.Context, uid string) (map[string]any, error) {
	nowMs := p.now().UnixMilli()
	p.mu.Lock()
	entry, ok := p.byUID[uid]
	if ok && entry.expiresAtMs <= nowMs {
		delete(p.byUID, uid)
		ok = false
	}
	p.mu.Unlock()
	if !ok {
		return nil, errors.New("user identity broker has not verified this user")
	}
	return entry.verified.User, nil
}

func (p *BrokeredUserIdentityProvider) InvalidateUser(uid string) {
	p.mu.Lock()
	p.generation++
	delete(p.byUID, uid)
	for k, v := range p.byBearer {
		if v.verified.UID == uid {
			delete(p.byBearer, k)
		}
	}
	p.mu.Unlock()
}

func WriteJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func RequireAuthenticatedUID(provider UserIdentityProvider, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticated, outcome := authenticateBearer(provider, w, r); outcome == bearerAccepted {
			next.ServeHTTP(w, authenticated)
		}
	})
}

type bearerOutcome int

const (
	bearerAccepted bearerOutcome = iota
	bearerRejected
	bearerUnavailable
)

func authenticateBearer(provider UserIdentityProvider, w http.ResponseWriter, r *http.Request) (*http.Request, bearerOutcome) {
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "Bearer ") {
		WriteJSONError(w, http.StatusUnauthorized, "Unauthenticated")
		return nil, bearerRejected
	}
	if provider == nil {
		WriteJSONError(w, http.StatusServiceUnavailable, "Authentication unavailable")
		return nil, bearerUnavailable
	}
	tok := strings.TrimPrefix(authz, "Bearer ")
	verified, err := provider.VerifyBearer(r.Context(), tok)
	if err != nil {
		if errors.Is(err, ErrUserCredentialRejected) {
			WriteJSONError(w, http.StatusUnauthorized, "Invalid token")
			return nil, bearerRejected
		}
		WriteJSONError(w, http.StatusServiceUnavailable, "Authentication lookup unavailable")
		return nil, bearerUnavailable
	}
	return r.WithContext(WithAuthenticatedUser(r.Context(), verified.UID, verified.AuthTime)), bearerAccepted
}

type GatewayInternalAuthMode string

const (
	InternalAuthModePlatform       GatewayInternalAuthMode = "platform"
	InternalAuthModeServiceAccount GatewayInternalAuthMode = "gateway-service-account"
)

type GatewayInternalAuthSecret struct {
	Value      string
	Mode       GatewayInternalAuthMode
	HeaderName string
}

type ReviewResult struct {
	Authenticated bool
	SAName        string
	Namespace     string
	Audiences     []string
}

type Reviewer func(ctx context.Context, jwt string) (ReviewResult, error)

type TokenReviewHTTPRequest struct {
	URL         string
	BearerToken string
	Body        map[string]any
	CA          string
}

type TokenReviewHTTPResponse struct {
	Status int
	Body   map[string]any
}

type TokenReviewTransport func(ctx context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error)

type K8sReviewerOptions struct {
	Transport         TokenReviewTransport
	Now               func() time.Time
	CacheTTL          time.Duration
	CacheMaxEntries   int
	APIHost           string
	APIPort           string
	ReviewerTokenPath string
	CAPath            string
	Getenv            func(string) string
}

type cachedReview struct {
	result ReviewResult
	atMs   int64
}

func parseK8sUsername(raw any) (ns, sa string, ok bool) {
	s, isStr := raw.(string)
	if !isStr {
		return "", "", false
	}
	parts := strings.Split(s, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" || parts[3] == "" {
		return "", "", false
	}
	return parts[2], parts[3], true
}

func parseTokenReviewBody(body map[string]any) ReviewResult {
	status, _ := body["status"].(map[string]any)
	if status == nil {
		return ReviewResult{}
	}
	authed, _ := status["authenticated"].(bool)
	if !authed {
		return ReviewResult{}
	}
	rawAud, _ := status["audiences"].([]any)
	auds := make([]string, 0, len(rawAud))
	hasTargetAud := false
	for _, item := range rawAud {
		if s, ok := item.(string); ok {
			auds = append(auds, s)
			if s == TokenReviewAudience {
				hasTargetAud = true
			}
		}
	}
	if !hasTargetAud {
		return ReviewResult{}
	}
	user, _ := status["user"].(map[string]any)
	if user == nil {
		return ReviewResult{}
	}
	ns, sa, ok := parseK8sUsername(user["username"])
	if !ok {
		return ReviewResult{}
	}
	return ReviewResult{
		Authenticated: true,
		Namespace:     ns,
		SAName:        sa,
		Audiences:     auds,
	}
}

type caBoundClient struct {
	mu     sync.Mutex
	ca     string
	client *http.Client
}

func (c *caBoundClient) forCA(ca string) *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil && c.ca == ca {
		return c.client
	}
	if c.client != nil {
		c.client.CloseIdleConnections()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if ca != "" {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM([]byte(ca)) {
			tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
	}
	c.ca = ca
	c.client = &http.Client{Transport: tr, Timeout: 10 * time.Second}
	return c.client
}

func newDefaultTokenReviewTransport() TokenReviewTransport {
	clients := &caBoundClient{}
	return func(ctx context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
		return postTokenReview(ctx, clients.forCA(req.CA), req)
	}
}

func postTokenReview(ctx context.Context, client *http.Client, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
	payload, err := json.Marshal(req.Body)
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(payload))
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+req.BearerToken)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header["Idempotency-Key"] = nil
	resp, err := client.Do(httpReq)
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return TokenReviewHTTPResponse{Status: resp.StatusCode, Body: parsed}, nil
}

type inFlightTokenReview struct {
	done   chan struct{}
	result ReviewResult
	err    error
}

type TokenReviewer struct {
	transport  TokenReviewTransport
	now        func() time.Time
	ttlMs      int64
	maxEntries int
	opts       K8sReviewerOptions
	getenv     func(string) string

	mu         sync.Mutex
	generation uint64
	cache      map[string]cachedReview
	order      []string
	flights    map[string]*inFlightTokenReview
}

func NewTokenReviewer(opts K8sReviewerOptions) *TokenReviewer {
	transport := opts.Transport
	if transport == nil {
		transport = newDefaultTokenReviewTransport()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	maxEntries := opts.CacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = 1000
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	return &TokenReviewer{
		transport:  transport,
		now:        now,
		ttlMs:      ttl.Milliseconds(),
		maxEntries: maxEntries,
		opts:       opts,
		getenv:     getenv,
		cache:      make(map[string]cachedReview),
		order:      make([]string, 0),
		flights:    make(map[string]*inFlightTokenReview),
	}
}

func (r *TokenReviewer) removeOrderKeyLocked(key string) {
	n := 0
	for _, k := range r.order {
		if k != key {
			r.order[n] = k
			n++
		}
	}
	clear(r.order[n:])
	r.order = r.order[:n]
}

func (r *TokenReviewer) Flush() {
	r.mu.Lock()
	r.generation++
	clear(r.cache)
	clear(r.order)
	r.order = r.order[:0]
	clear(r.flights)
	r.mu.Unlock()
}

func resolveK8sReviewerEndpoint(opts K8sReviewerOptions, getenv func(string) string) (apiURL, caPath, tokPath string) {
	if getenv == nil {
		getenv = os.Getenv
	}
	apiHost := strings.TrimSpace(opts.APIHost)
	if apiHost == "" {
		apiHost = strings.TrimSpace(getenv("KUBERNETES_SERVICE_HOST"))
	}
	if apiHost == "" {
		apiHost = "kubernetes.default.svc"
	}
	apiPort := strings.TrimSpace(opts.APIPort)
	if apiPort == "" {
		apiPort = strings.TrimSpace(getenv("KUBERNETES_SERVICE_PORT_HTTPS"))
	}
	if apiPort == "" {
		apiPort = "443"
	}
	tokPath = strings.TrimSpace(opts.ReviewerTokenPath)
	if tokPath == "" {
		tokPath = strings.TrimSpace(getenv("KUBERNETES_SERVICE_ACCOUNT_TOKEN_PATH"))
	}
	if tokPath == "" {
		tokPath = DefaultK8sSATokenPath
	}
	caPath = strings.TrimSpace(opts.CAPath)
	if caPath == "" {
		caPath = strings.TrimSpace(getenv("KUBERNETES_CA_CERT_PATH"))
	}
	if caPath == "" {
		caPath = DefaultK8sCAPath
	}
	apiURL = fmt.Sprintf("https://%s:%s/apis/authentication.k8s.io/v1/tokenreviews", apiHost, apiPort)
	return apiURL, caPath, tokPath
}

func (r *TokenReviewer) Review(ctx context.Context, jwt string) (ReviewResult, error) {
	sum := sha256.Sum256([]byte(jwt))
	key := hex.EncodeToString(sum[:])
	nowMs := r.now().UnixMilli()

	r.mu.Lock()
	if c, ok := r.cache[key]; ok && nowMs >= c.atMs && nowMs-c.atMs < r.ttlMs {
		res := c.result
		r.mu.Unlock()
		return res, nil
	}
	if _, existed := r.cache[key]; existed {
		delete(r.cache, key)
		r.removeOrderKeyLocked(key)
	}
	if flight, ok := r.flights[key]; ok {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return ReviewResult{}, ctx.Err()
		case <-flight.done:
			return flight.result, flight.err
		}
	}
	flight := &inFlightTokenReview{done: make(chan struct{})}
	r.flights[key] = flight
	gen := r.generation
	r.mu.Unlock()

	go func() {
		reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		res, err := r.reviewUncached(reqCtx, jwt)

		r.mu.Lock()
		if r.flights[key] == flight {
			delete(r.flights, key)
		}
		if err == nil && r.generation == gen {
			if res.Authenticated {
				delete(r.cache, key)
				r.removeOrderKeyLocked(key)
				for len(r.cache) >= r.maxEntries && len(r.order) > 0 {
					oldest := r.order[0]
					r.order[0] = ""
					r.order = r.order[1:]
					delete(r.cache, oldest)
				}
				r.order = append(r.order, key)
				if cap(r.order) > r.maxEntries*2 && len(r.order) <= r.maxEntries {
					compacted := make([]string, len(r.order))
					copy(compacted, r.order)
					r.order = compacted
				}
				r.cache[key] = cachedReview{result: res, atMs: r.now().UnixMilli()}
			} else {
				delete(r.cache, key)
				r.removeOrderKeyLocked(key)
			}
		}
		flight.result = res
		flight.err = err
		close(flight.done)
		r.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return ReviewResult{}, ctx.Err()
	case <-flight.done:
		return flight.result, flight.err
	}
}

func (r *TokenReviewer) reviewUncached(ctx context.Context, jwt string) (ReviewResult, error) {
	apiURL, caPath, tokPath := resolveK8sReviewerEndpoint(r.opts, r.getenv)
	bearerBytes, err := os.ReadFile(tokPath)
	if err != nil {
		return ReviewResult{}, err
	}
	bearer := strings.TrimSpace(string(bearerBytes))
	var ca string
	if caBytes, err := os.ReadFile(caPath); err == nil {
		ca = string(caBytes)
	}
	resp, err := r.transport(ctx, TokenReviewHTTPRequest{
		URL:         apiURL,
		BearerToken: bearer,
		CA:          ca,
		Body: map[string]any{
			"apiVersion": "authentication.k8s.io/v1",
			"kind":       "TokenReview",
			"spec": map[string]any{
				"token":     jwt,
				"audiences": []string{TokenReviewAudience},
			},
		},
	})
	if err != nil {
		return ReviewResult{}, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return ReviewResult{}, fmt.Errorf("TokenReview HTTP %d", resp.Status)
	}
	return parseTokenReviewBody(resp.Body), nil
}

type k8sReviewerCacheKey struct {
	apiServerURL string
	caCertPath   string
	saTokenPath  string
}

var (
	defaultK8sReviewersMu sync.Mutex
	defaultK8sReviewers   = make(map[k8sReviewerCacheKey]*TokenReviewer)
)

func cachedDefaultKubernetesTokenReviewer(getenv func(string) string) Reviewer {
	apiURL, caPath, tokPath := resolveK8sReviewerEndpoint(K8sReviewerOptions{}, getenv)
	key := k8sReviewerCacheKey{
		apiServerURL: apiURL,
		caCertPath:   caPath,
		saTokenPath:  tokPath,
	}
	defaultK8sReviewersMu.Lock()
	reviewer, ok := defaultK8sReviewers[key]
	if !ok {
		hostPort := strings.TrimPrefix(apiURL, "https://")
		hostPort, _, _ = strings.Cut(hostPort, "/")
		host, port, splitErr := net.SplitHostPort(hostPort)
		if splitErr != nil {
			host = hostPort
		}
		reviewer = NewTokenReviewer(K8sReviewerOptions{
			APIHost:           host,
			APIPort:           port,
			CAPath:            caPath,
			ReviewerTokenPath: tokPath,
		})
		defaultK8sReviewers[key] = reviewer
	}
	defaultK8sReviewersMu.Unlock()
	return reviewer.Review
}

func flushDefaultK8sReviewers() {
	defaultK8sReviewersMu.Lock()
	for _, r := range defaultK8sReviewers {
		r.Flush()
	}
	clear(defaultK8sReviewers)
	defaultK8sReviewersMu.Unlock()
}

func NewKubernetesTokenReviewer(opts K8sReviewerOptions) Reviewer {
	return NewTokenReviewer(opts).Review
}

type GatewayVMIdentityConfig struct {
	ServiceAccountEmail string
	ProjectID           string
	InstanceID          string
}

var numericRe = regexp.MustCompile(`^\d+$`)

func ParseGatewayVMIdentity(getenv func(string) string) (*GatewayVMIdentityConfig, error) {
	email := strings.TrimSpace(getenv("GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL"))
	proj := strings.TrimSpace(getenv("GATEWAY_COMPUTER_PROJECT_ID"))
	inst := strings.TrimSpace(getenv("GATEWAY_COMPUTER_INSTANCE_ID"))
	if email == "" && proj == "" && inst == "" {
		return nil, nil
	}
	if email == "" || proj == "" || inst == "" {
		return nil, errors.New("GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL, GATEWAY_COMPUTER_PROJECT_ID and GATEWAY_COMPUTER_INSTANCE_ID must be set together")
	}
	if !numericRe.MatchString(inst) {
		return nil, fmt.Errorf("GATEWAY_COMPUTER_INSTANCE_ID must be numeric (got %s)", inst)
	}
	return &GatewayVMIdentityConfig{
		ServiceAccountEmail: email,
		ProjectID:           proj,
		InstanceID:          inst,
	}, nil
}

func ServiceAccountLocalPart(email string) string {
	if idx := strings.IndexByte(email, '@'); idx > 0 {
		return email[:idx]
	}
	return email
}

func JWTIssuer(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var payload struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Iss
}

func IsGoogleIssuedJWT(token string) bool {
	iss := JWTIssuer(token)
	return iss == "https://accounts.google.com" || iss == "accounts.google.com"
}

type VerifyGoogleIDToken func(ctx context.Context, idToken, audience string) (map[string]any, error)

type GceIdentityReviewerOptions struct {
	Config     GatewayVMIdentityConfig
	Audience   string
	Namespace  string
	Verify     VerifyGoogleIDToken
	OnRejected func(reason string)
}

func NewGceIdentityReviewer(opts GceIdentityReviewerOptions) Reviewer {
	saName := ServiceAccountLocalPart(opts.Config.ServiceAccountEmail)
	reject := func(reason string) ReviewResult {
		if opts.OnRejected != nil {
			opts.OnRejected(reason)
		}
		return ReviewResult{}
	}
	return func(ctx context.Context, jwt string) (ReviewResult, error) {
		if opts.Verify == nil {
			return ReviewResult{}, errors.New("VM identity verifier unavailable")
		}
		payload, err := opts.Verify(ctx, jwt, opts.Audience)
		if err != nil {
			if errors.Is(err, errSigningKeysUnavailable) {
				return ReviewResult{}, err
			}
			return reject("token verification failed"), nil
		}
		if payload == nil {
			return reject("token verification returned no payload"), nil
		}
		iss, _ := payload["iss"].(string)
		if iss != "https://accounts.google.com" && iss != "accounts.google.com" {
			return reject("issuer is not Google"), nil
		}
		email, _ := payload["email"].(string)
		emailVerified, _ := payload["email_verified"].(bool)
		if email != opts.Config.ServiceAccountEmail || !emailVerified {
			return reject("token email mismatch"), nil
		}
		googleMap, _ := payload["google"].(map[string]any)
		engine, _ := googleMap["compute_engine"].(map[string]any)
		if engine == nil {
			return reject("missing compute_engine claims"), nil
		}
		proj, _ := engine["project_id"].(string)
		zone, _ := engine["zone"].(string)
		instID, _ := engine["instance_id"].(string)
		instName, _ := engine["instance_name"].(string)
		if proj == "" || zone == "" || instID == "" || instName == "" || proj != opts.Config.ProjectID {
			return reject("token is not the VM service account on a Compute Engine instance in this project"), nil
		}
		if instID != opts.Config.InstanceID {
			return reject("token instance mismatch"), nil
		}
		return ReviewResult{
			Authenticated: true,
			SAName:        saName,
			Namespace:     opts.Namespace,
			Audiences:     []string{opts.Audience},
		}, nil
	}
}

func NewIssuerDispatchingReviewer(k8s, gce Reviewer) Reviewer {
	return func(ctx context.Context, jwt string) (ReviewResult, error) {
		if IsGoogleIssuedJWT(jwt) && gce != nil {
			return gce(ctx, jwt)
		}
		return k8s(ctx, jwt)
	}
}

type InternalAuthOptions struct {
	AllowSharedGateway bool
	Reviewer           Reviewer
	Getenv             func(string) string
}

func expectedNamespace(getenv func(string) string) string {
	if ns := strings.TrimSpace(getenv("K8S_NAMESPACE")); ns != "" {
		return ns
	}
	if ns := strings.TrimSpace(getenv("POD_NAMESPACE")); ns != "" {
		return ns
	}
	return "octogee"
}

func controlPlaneNamespace(getenv func(string) string) string {
	if ns := strings.TrimSpace(getenv("CONTROL_PLANE_NAMESPACE")); ns != "" {
		return ns
	}
	return expectedNamespace(getenv)
}

func ownGatewayServiceAccounts(getenv func(string) string) map[string]bool {
	allowed := map[string]bool{}
	if vm, err := ParseGatewayVMIdentity(getenv); err == nil && vm != nil {
		allowed[ServiceAccountLocalPart(vm.ServiceAccountEmail)] = true
	}
	if own := strings.TrimSpace(getenv("K8S_SERVICE_ACCOUNT_NAME")); own != "" {
		allowed[own] = true
	}
	if gwID := strings.TrimSpace(getenv("GATEWAY_ID")); gwID != "" {
		allowed[IsolatedGatewayServiceAccountName(gwID)] = true
	}
	return allowed
}

func controlPlaneGatewayServiceAccounts(getenv func(string) string) map[string]bool {
	allowed := map[string]bool{"octogee-api": true}
	if configured := strings.TrimSpace(getenv("GATEWAY_ALLOWED_K8S_SERVICE_ACCOUNTS")); configured != "" {
		for _, item := range strings.Split(configured, ",") {
			if sa := strings.TrimSpace(item); sa != "" {
				allowed[sa] = true
			}
		}
	}
	return allowed
}

func ResolveGatewayInternalAuthSecret(opts InternalAuthOptions) *GatewayInternalAuthSecret {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	sharedGw := opts.AllowSharedGateway && getenv("GATEWAY_CLASS") == "shared"
	if !sharedGw {
		if key := strings.TrimSpace(getenv("INTERNAL_SERVICE_KEY")); key != "" {
			return &GatewayInternalAuthSecret{
				Value:      key,
				Mode:       InternalAuthModePlatform,
				HeaderName: GatewayInternalKeyHeader,
			}
		}
	}
	if sharedGw || (IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) && IsIsolatedGatewayClassValue(getenv("GATEWAY_PROFILE"))) {
		tokPath := strings.TrimSpace(getenv("OCTOGEE_API_SA_TOKEN_PATH"))
		if tokPath == "" {
			tokPath = DefaultProjectedAPITokenPath
		}
		if tok := readTokenFile(tokPath); tok != "" {
			return &GatewayInternalAuthSecret{
				Value:      tok,
				Mode:       InternalAuthModeServiceAccount,
				HeaderName: GatewayK8sSATokenHeader,
			}
		}
	}
	return nil
}

func NewGatewayInternalReviewer(getenv func(string) string, kube Reviewer) (Reviewer, error) {
	return gatewayInternalReviewer(getenv, kube)
}

func gatewayInternalReviewer(getenv func(string) string, kube Reviewer) (Reviewer, error) {
	vm, err := ParseGatewayVMIdentity(getenv)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return kube, nil
	}
	gce := NewGceIdentityReviewer(GceIdentityReviewerOptions{
		Config:    *vm,
		Namespace: expectedNamespace(getenv),
		Audience:  TokenReviewAudience,
		Verify:    googleSigningKeys.verify,
	})
	return NewIssuerDispatchingReviewer(kube, gce), nil
}

func IsValidGatewayInternalAuth(ctx context.Context, provided string, opts InternalAuthOptions) (bool, error) {
	if provided == "" {
		return false, nil
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	secret := ResolveGatewayInternalAuthSecret(opts)
	if secret == nil {
		return false, nil
	}
	if secret.Mode == InternalAuthModePlatform {
		return subtle.ConstantTimeCompare([]byte(provided), []byte(secret.Value)) == 1, nil
	}
	reviewer := opts.Reviewer
	if reviewer == nil {
		var err error
		reviewer, err = gatewayInternalReviewer(getenv, cachedDefaultKubernetesTokenReviewer(getenv))
		if err != nil {
			return false, err
		}
	}
	res, err := reviewer(ctx, provided)
	if err != nil {
		return false, err
	}
	if !res.Authenticated {
		return false, nil
	}
	hasAud := false
	for _, a := range res.Audiences {
		if a == TokenReviewAudience {
			hasAud = true
			break
		}
	}
	if !hasAud {
		return false, nil
	}
	podNS := expectedNamespace(getenv)
	ctrlNS := controlPlaneNamespace(getenv)
	if opts.AllowSharedGateway && getenv("GATEWAY_CLASS") == "shared" {
		own := strings.TrimSpace(getenv("K8S_SERVICE_ACCOUNT_NAME"))
		return res.Namespace == podNS && own != "" && res.SAName == own, nil
	}
	if res.Namespace == podNS && ownGatewayServiceAccounts(getenv)[res.SAName] {
		return true, nil
	}
	if res.Namespace == ctrlNS && controlPlaneGatewayServiceAccounts(getenv)[res.SAName] {
		return true, nil
	}
	return false, nil
}

func RequireGatewayInternalAuth(opts InternalAuthOptions, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := ResolveGatewayInternalAuthSecret(opts)
		if secret == nil {
			WriteJSONError(w, http.StatusServiceUnavailable, "Internal auth unavailable")
			return
		}
		provided := r.Header.Get(secret.HeaderName)
		if provided == "" {
			WriteJSONError(w, http.StatusUnauthorized, secret.HeaderName+" header required")
			return
		}
		valid, err := IsValidGatewayInternalAuth(r.Context(), provided, opts)
		if err != nil {
			WriteJSONError(w, http.StatusServiceUnavailable, "Internal auth unavailable")
			return
		}
		if !valid {
			WriteJSONError(w, http.StatusUnauthorized, "Invalid internal service key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type AgentControlRouterProof struct {
	GatewayID string
	Timestamp string
	Signature string
}

type MattermostCommandProof struct {
	Command   string
	Timestamp string
	Signature string
}

var sigHexRe = regexp.MustCompile(`^[a-fA-F0-9]{128}$`)

func ParseEd25519PublicKeyPEM(pemStr string) (ed25519.PublicKey, bool) {
	if !strings.Contains(pemStr, "BEGIN PUBLIC KEY") {
		return nil, false
	}
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, false
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, false
	}
	ed, ok := pub.(ed25519.PublicKey)
	return ed, ok
}

func ParseEd25519PrivateKeyPEM(pemStr string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("AGENT_CONTROL_ROUTER_KEY must be an Ed25519 private key")
	}
	priv, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("AGENT_CONTROL_ROUTER_KEY must be an Ed25519 private key")
	}
	ed, ok := priv.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("AGENT_CONTROL_ROUTER_KEY must be an Ed25519 private key")
	}
	return ed, nil
}

func bodySHA256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func freshTimestampMs(ts string, nowMs int64) bool {
	if !numericRe.MatchString(ts) {
		return false
	}
	v, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	diff := nowMs - v
	if diff < 0 {
		diff = -diff
	}
	return diff <= ProofWindowMs
}

func SignAgentControlRouterRequest(body []byte, gatewayID, timestamp, privKeyPEM string) (string, error) {
	priv, err := ParseEd25519PrivateKeyPEM(privKeyPEM)
	if err != nil {
		return "", err
	}
	payload := fmt.Sprintf("v1\n%s\n%s\n%s", gatewayID, timestamp, bodySHA256Hex(body))
	return hex.EncodeToString(ed25519.Sign(priv, []byte(payload))), nil
}

func VerifyAgentControlRouterRequest(body []byte, proof AgentControlRouterProof, pubKeyPEM string, nowMs int64) bool {
	pub, ok := ParseEd25519PublicKeyPEM(pubKeyPEM)
	if !ok || !IsValidGatewayID(proof.GatewayID) || !freshTimestampMs(proof.Timestamp, nowMs) {
		return false
	}
	if !sigHexRe.MatchString(proof.Signature) {
		return false
	}
	sig, err := hex.DecodeString(proof.Signature)
	if err != nil {
		return false
	}
	payload := fmt.Sprintf("v1\n%s\n%s\n%s", proof.GatewayID, proof.Timestamp, bodySHA256Hex(body))
	return ed25519.Verify(pub, []byte(payload), sig)
}

func SignMattermostCommandRequest(body []byte, command, timestamp, privKeyPEM string) (string, error) {
	priv, err := ParseEd25519PrivateKeyPEM(privKeyPEM)
	if err != nil {
		return "", err
	}
	payload := fmt.Sprintf("v1-mattermost-command\n%s\n%s\n%s", command, timestamp, bodySHA256Hex(body))
	return hex.EncodeToString(ed25519.Sign(priv, []byte(payload))), nil
}

func VerifyMattermostCommandRequest(body []byte, proof MattermostCommandProof, pubKeyPEM string, nowMs int64) bool {
	pub, ok := ParseEd25519PublicKeyPEM(pubKeyPEM)
	if !ok || proof.Command != ControlUICommand || !freshTimestampMs(proof.Timestamp, nowMs) {
		return false
	}
	if !sigHexRe.MatchString(proof.Signature) {
		return false
	}
	sig, err := hex.DecodeString(proof.Signature)
	if err != nil {
		return false
	}
	payload := fmt.Sprintf("v1-mattermost-command\n%s\n%s\n%s", proof.Command, proof.Timestamp, bodySHA256Hex(body))
	return ed25519.Verify(pub, []byte(payload), sig)
}

var (
	localhostOriginRe = regexp.MustCompile(`^http://localhost:\d+$`)
	wsLocalhostRe     = regexp.MustCompile(`^https?://localhost(:\d+)?$`)
)

func ParsePublicAppOrigins(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(fields) == 0 {
		return nil, errors.New("PUBLIC_APP_ORIGINS must list at least one origin")
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(fields))
	for _, entry := range fields {
		u, err := url.Parse(entry)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("PUBLIC_APP_ORIGINS entry is not a URL: %q", entry)
		}
		origin := u.Scheme + "://" + u.Host
		allowedProto := u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost")
		if !allowedProto || origin != entry {
			return nil, fmt.Errorf("PUBLIC_APP_ORIGINS entry must be a bare https or http://localhost origin: %q", entry)
		}
		if !seen[origin] {
			seen[origin] = true
			out = append(out, origin)
		}
	}
	return out, nil
}

func IsAllowedLocalhostOrigin(origin string, getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv("OCTOGEE_ALLOW_LOCAL_ORIGINS") == "true" && localhostOriginRe.MatchString(origin)
}

func IsAllowedWSOrigin(origin string, hasOrigin bool, getenv func(string) string) bool {
	if !hasOrigin || origin == "" {
		return false
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := getenv("OCTOGEE_ALLOWED_WS_ORIGINS")
	var configured []string
	for _, part := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(part); t != "" {
			configured = append(configured, t)
		}
	}
	if len(configured) == 0 {
		return wsLocalhostRe.MatchString(origin)
	}
	for _, c := range configured {
		if c == origin {
			return true
		}
	}
	return false
}

func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Origin-Agent-Cluster", "?1")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-DNS-Prefetch-Control", "off")
		h.Set("X-Download-Options", "noopen")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("X-Permitted-Cross-Domain-Policies", "none")
		h.Set("X-XSS-Protection", "0")
		next.ServeHTTP(w, r)
	})
}

func CorsMiddleware(allowedOrigins []string, getenv func(string) string, next http.Handler) http.Handler {
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && (allowed[origin] || IsAllowedLocalhostOrigin(origin, getenv)) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Internal-Service-Key, X-Requested-With, X-Firebase-AppCheck")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func TrustProxyHopsFromEnv(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 2, nil
	}
	if !numericRe.MatchString(trimmed) {
		return 0, fmt.Errorf("OCTOGEE_TRUST_PROXY_HOPS must be a non-negative integer, got %q", raw)
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("OCTOGEE_TRUST_PROXY_HOPS must be a non-negative integer, got %q", raw)
	}
	return v, nil
}

func ClientIP(r *http.Request, trustProxyHops int) string {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteHost = r.RemoteAddr
	}
	if trustProxyHops <= 0 {
		return remoteHost
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return remoteHost
	}
	idx := strings.Count(xff, ",") + 1 - trustProxyHops
	if idx < 0 {
		idx = 0
	}
	part := xff
	for ; idx > 0; idx-- {
		part = part[strings.IndexByte(part, ',')+1:]
	}
	if end := strings.IndexByte(part, ','); end >= 0 {
		part = part[:end]
	}
	ip := strings.TrimSpace(part)
	if ip == "" {
		return remoteHost
	}
	return ip
}

func ClientAddressKey(r *http.Request, trustProxyHops int) string {
	addr := ClientIP(r, trustProxyHops)
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return addr
	}
	if ip.Is6() && !ip.Is4In6() {
		prefix, _ := ip.WithZone("").Prefix(56)
		return prefix.String()
	}
	return ip.Unmap().String()
}

var (
	dashboardAssetPathRe = regexp.MustCompile(`^/api/g/[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?/openclaw/assets/(?:[A-Za-z0-9@+_-][A-Za-z0-9@+._-]*/)*[A-Za-z0-9@+_-][A-Za-z0-9@+._-]*[.]([a-z]+)$`)
	dashboardAssetExts   = map[string]bool{
		"css": true, "gif": true, "ico": true, "jpeg": true, "jpg": true,
		"js": true, "json": true, "map": true, "png": true, "svg": true,
		"txt": true, "wasm": true, "webmanifest": true, "webp": true,
	}
)

func IsDashboardAssetRequest(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	m := dashboardAssetPathRe.FindStringSubmatch(path)
	return len(m) == 2 && dashboardAssetExts[m[1]]
}

type assetBucket struct {
	tokens      float64
	updatedAtMs int64
}

type DashboardAssetLimiter struct {
	mu            sync.Mutex
	buckets       map[string]*assetBucket
	nextSweepAtMs int64
	maxKeys       int
	burst         float64
	refillPerS    float64
	now           func() time.Time
	trustHops     int
}

func NewDashboardAssetLimiter(trustHops int) *DashboardAssetLimiter {
	return &DashboardAssetLimiter{
		buckets:    make(map[string]*assetBucket),
		maxKeys:    10_000,
		burst:      180,
		refillPerS: 2.0,
		now:        time.Now,
		trustHops:  trustHops,
	}
}

func (l *DashboardAssetLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsDashboardAssetRequest(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		ip := ClientAddressKey(r, l.trustHops)
		nowMs := l.now().UnixMilli()
		l.mu.Lock()
		if nowMs >= l.nextSweepAtMs {
			for k, b := range l.buckets {
				elapsedS := float64(nowMs-b.updatedAtMs) / 1000.0
				if elapsedS < 0 || b.tokens+elapsedS*l.refillPerS >= l.burst {
					delete(l.buckets, k)
				}
			}
			l.nextSweepAtMs = nowMs + int64((30*time.Second)/time.Millisecond)
		}
		b := l.buckets[ip]
		if b == nil {
			if len(l.buckets) >= l.maxKeys {
				retry := int((l.nextSweepAtMs-nowMs)/1000) + 1
				if retry < 1 {
					retry = 1
				}
				l.mu.Unlock()
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "dashboard-asset-limiter-capacity",
					"retryable":         true,
					"retryAfterSeconds": retry,
				})
				return
			}
			b = &assetBucket{tokens: l.burst, updatedAtMs: nowMs}
			l.buckets[ip] = b
		}
		elapsed := float64(nowMs-b.updatedAtMs) / 1000.0
		if elapsed > 0 {
			b.tokens += elapsed * l.refillPerS
			if b.tokens > l.burst {
				b.tokens = l.burst
			}
		}
		b.updatedAtMs = nowMs
		if b.tokens < 1 {
			retry := int((1.0-b.tokens)/l.refillPerS) + 1
			l.mu.Unlock()
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "dashboard-assets-rate-limited",
				"retryable":         true,
				"retryAfterSeconds": retry,
			})
			return
		}
		b.tokens -= 1
		l.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

type rateWindow struct {
	count     int
	resetAtMs int64
}

type RateLimiter struct {
	mu            sync.Mutex
	windows       map[string]*rateWindow
	limit         int
	window        time.Duration
	maxKeys       int
	nextSweepAtMs int64
	now           func() time.Time
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return &RateLimiter{
		windows: make(map[string]*rateWindow),
		limit:   limit,
		window:  window,
		maxKeys: 10_000,
		now:     time.Now,
	}
}

func (rl *RateLimiter) Allow(key string) bool {
	nowMs := rl.now().UnixMilli()
	winMs := rl.window.Milliseconds()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if nowMs >= rl.nextSweepAtMs {
		for k, v := range rl.windows {
			if nowMs >= v.resetAtMs {
				delete(rl.windows, k)
			}
		}
		rl.nextSweepAtMs = nowMs + winMs
	}
	w := rl.windows[key]
	if w == nil || nowMs >= w.resetAtMs {
		if w == nil && len(rl.windows) >= rl.maxKeys {
			return true
		}
		rl.windows[key] = &rateWindow{count: 1, resetAtMs: nowMs + winMs}
		return true
	}
	if w.count >= rl.limit {
		return false
	}
	w.count++
	return true
}

func (rl *RateLimiter) Exhausted(key string) bool {
	nowMs := rl.now().UnixMilli()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	w := rl.windows[key]
	return w != nil && nowMs < w.resetAtMs && w.count >= rl.limit
}

func (rl *RateLimiter) Middleware(keyFn func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rl.Allow(keyFn(r)) {
			WriteJSONError(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
			return
		}
		next.ServeHTTP(w, r)
	})
}
