package k8sauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	TenantBindingAudience      = "octogee-api"
	DefaultK8sSATokenPath      = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultK8sCAPath           = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	InClusterIdentityTokenPath = "/var/run/secrets/kubernetes-api/token"
	InClusterIdentityCAPath    = "/var/run/secrets/kubernetes-api/ca.crt"

	saJWTMinLength        = 40
	saJWTMaxLength        = 8192
	defaultCacheTTL       = 30 * time.Second
	defaultCacheMaxEntry  = 1000
	defaultReviewTimeout  = 10 * time.Second
	maxTokenReviewBodyLen = 1 << 20
)

func IsWellFormedServiceAccountJWT(token string) bool {
	if len(token) < saJWTMinLength || len(token) > saJWTMaxLength {
		return false
	}
	segments := strings.Split(token, ".")
	if len(segments) != 3 {
		return false
	}
	for _, seg := range segments {
		if len(seg) == 0 {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			isValid := (c >= 'A' && c <= 'Z') ||
				(c >= 'a' && c <= 'z') ||
				(c >= '0' && c <= '9') ||
				c == '_' || c == '-'
			if !isValid {
				return false
			}
		}
	}
	return true
}

type ReviewResult struct {
	Authenticated bool
	SAName        string
	Namespace     string
	Audiences     []string
	PodName       string
	PodUID        string
}

type ReviewOptions struct {
	Fresh bool
}

type TokenReviewHTTPRequest struct {
	URL         string
	BearerToken string
	Body        map[string]any
	CAPEM       string
}

type TokenReviewHTTPResponse struct {
	Status int
	Body   any
}

type TokenReviewTransport func(ctx context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error)

type KubernetesTokenReviewerOptions struct {
	Transport         TokenReviewTransport
	HTTPClient        *http.Client
	Now               func() time.Time
	CacheTTL          time.Duration
	CacheMaxEntries   int
	APIHost           string
	APIPort           string
	ReviewerTokenPath string
	CAPath            string
	Audience          string
	Getenv            func(string) string
}

type cacheEntry struct {
	tokenHash string
	result    ReviewResult
	at        time.Time
}

type inFlightK8sReview struct {
	done   chan struct{}
	result ReviewResult
	err    error
}

type KubernetesTokenReviewer struct {
	transport         TokenReviewTransport
	httpClient        *http.Client
	now               func() time.Time
	cacheTTL          time.Duration
	cacheMaxEntries   int
	apiHost           string
	apiPort           string
	reviewerTokenPath string
	caPath            string
	audience          string
	getenv            func(string) string

	mu         sync.Mutex
	cache      map[string]cacheEntry
	cacheOrder []string
	flights    map[string]*inFlightK8sReview

	clientMu    sync.Mutex
	clientCAPEM string
	caClient    *http.Client
}

func NewKubernetesTokenReviewer(opts KubernetesTokenReviewerOptions) *KubernetesTokenReviewer {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	maxEntries := opts.CacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntry
	}
	audience := opts.Audience
	if audience == "" {
		audience = TenantBindingAudience
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	r := &KubernetesTokenReviewer{
		transport:         opts.Transport,
		httpClient:        opts.HTTPClient,
		now:               now,
		cacheTTL:          ttl,
		cacheMaxEntries:   maxEntries,
		apiHost:           opts.APIHost,
		apiPort:           opts.APIPort,
		reviewerTokenPath: opts.ReviewerTokenPath,
		caPath:            opts.CAPath,
		audience:          audience,
		getenv:            getenv,
		cache:             make(map[string]cacheEntry),
		flights:           make(map[string]*inFlightK8sReview),
	}
	if r.transport == nil {
		r.transport = r.defaultTransport
	}
	return r
}

func (r *KubernetesTokenReviewer) Review(ctx context.Context, jwt string, opts ...ReviewOptions) (ReviewResult, error) {
	fresh := false
	if len(opts) > 0 {
		fresh = opts[0].Fresh
	}

	tokenHash := sha256Hex(jwt)
	flightKey := "cached:" + tokenHash
	if fresh {
		flightKey = "fresh:" + tokenHash
	}

	r.mu.Lock()
	if !fresh {
		if entry, ok := r.cache[tokenHash]; ok && r.now().Sub(entry.at) < r.cacheTTL {
			res := cloneReviewResult(entry.result)
			r.mu.Unlock()
			return res, nil
		}
	}
	r.deleteCachedLocked(tokenHash)
	if flight, ok := r.flights[flightKey]; ok {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return ReviewResult{}, ctx.Err()
		case <-flight.done:
			return cloneReviewResult(flight.result), flight.err
		}
	}
	flight := &inFlightK8sReview{done: make(chan struct{})}
	r.flights[flightKey] = flight
	r.mu.Unlock()

	go func() {
		reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultReviewTimeout)
		defer cancel()

		result, err := r.reviewUncached(reqCtx, jwt)

		r.mu.Lock()
		if err == nil {
			if result.Authenticated {
				r.putCachedLocked(tokenHash, result, r.now())
			} else {
				r.deleteCachedLocked(tokenHash)
			}
		}
		if r.flights[flightKey] == flight {
			delete(r.flights, flightKey)
		}
		flight.result = result
		flight.err = err
		close(flight.done)
		r.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return ReviewResult{}, ctx.Err()
	case <-flight.done:
		return cloneReviewResult(flight.result), flight.err
	}
}

func (r *KubernetesTokenReviewer) reviewUncached(ctx context.Context, jwt string) (ReviewResult, error) {
	apiHost := r.apiHost
	if apiHost == "" {
		apiHost = r.getenv("KUBERNETES_SERVICE_HOST")
	}
	if apiHost == "" {
		apiHost = "kubernetes.default.svc"
	}

	apiPort := r.apiPort
	if apiPort == "" {
		apiPort = r.getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	}
	if apiPort == "" {
		apiPort = "443"
	}

	reviewerTokenPath := r.reviewerTokenPath
	if reviewerTokenPath == "" {
		reviewerTokenPath = DefaultK8sSATokenPath
	}

	caPath := r.caPath
	if caPath == "" {
		caPath = DefaultK8sCAPath
	}

	tokenBytes, err := os.ReadFile(reviewerTokenPath)
	if err != nil {
		return ReviewResult{}, fmt.Errorf("read reviewer token %q: %w", reviewerTokenPath, err)
	}
	bearerToken := strings.TrimSpace(string(tokenBytes))

	var caPEM string
	if caBytes, err := os.ReadFile(caPath); err == nil {
		caPEM = string(caBytes)
	}

	resp, err := r.transport(ctx, TokenReviewHTTPRequest{
		URL:         fmt.Sprintf("https://%s:%s/apis/authentication.k8s.io/v1/tokenreviews", apiHost, apiPort),
		BearerToken: bearerToken,
		CAPEM:       caPEM,
		Body: map[string]any{
			"apiVersion": "authentication.k8s.io/v1",
			"kind":       "TokenReview",
			"spec": map[string]any{
				"token":     jwt,
				"audiences": []string{r.audience},
			},
		},
	})
	if err != nil {
		return ReviewResult{}, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return ReviewResult{}, fmt.Errorf("TokenReview HTTP %d", resp.Status)
	}

	return parseTokenReview(resp.Body, r.audience), nil
}

func (r *KubernetesTokenReviewer) getCached(tokenHash string, at time.Time) (ReviewResult, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.cache[tokenHash]
	if !ok {
		return ReviewResult{}, false
	}
	if at.Sub(entry.at) >= r.cacheTTL {
		return ReviewResult{}, false
	}
	return cloneReviewResult(entry.result), true
}

func (r *KubernetesTokenReviewer) putCached(tokenHash string, result ReviewResult, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.putCachedLocked(tokenHash, result, at)
}

func (r *KubernetesTokenReviewer) putCachedLocked(tokenHash string, result ReviewResult, at time.Time) {
	if _, exists := r.cache[tokenHash]; !exists {
		if len(r.cache) >= r.cacheMaxEntries && len(r.cacheOrder) > 0 {
			oldest := r.cacheOrder[0]
			r.cacheOrder = r.cacheOrder[1:]
			delete(r.cache, oldest)
		}
		r.cacheOrder = append(r.cacheOrder, tokenHash)
	}
	r.cache[tokenHash] = cacheEntry{
		tokenHash: tokenHash,
		result:    cloneReviewResult(result),
		at:        at,
	}
}

func (r *KubernetesTokenReviewer) deleteCached(tokenHash string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteCachedLocked(tokenHash)
}

func (r *KubernetesTokenReviewer) deleteCachedLocked(tokenHash string) {
	if _, exists := r.cache[tokenHash]; !exists {
		return
	}
	delete(r.cache, tokenHash)
	for i, k := range r.cacheOrder {
		if k == tokenHash {
			r.cacheOrder = append(r.cacheOrder[:i], r.cacheOrder[i+1:]...)
			break
		}
	}
}

func cloneReviewResult(in ReviewResult) ReviewResult {
	out := in
	if in.Audiences != nil {
		out.Audiences = slices.Clone(in.Audiences)
	}
	return out
}

func (r *KubernetesTokenReviewer) defaultTransport(ctx context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
	payload, err := json.Marshal(req.Body)
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}

	client := r.httpClient
	if client == nil {
		client = r.clientForCA(req.CAPEM)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(payload))
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+req.BearerToken)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header["Idempotency-Key"] = nil

	httpResp, err := client.Do(httpReq)
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}
	defer httpResp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, maxTokenReviewBodyLen))
	if err != nil {
		return TokenReviewHTTPResponse{}, err
	}

	var parsed any = map[string]any{}
	if len(bodyBytes) > 0 {
		if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
			parsed = map[string]any{"raw": string(bodyBytes)}
		}
	}
	return TokenReviewHTTPResponse{
		Status: httpResp.StatusCode,
		Body:   parsed,
	}, nil
}

func (r *KubernetesTokenReviewer) clientForCA(caPEM string) *http.Client {
	r.clientMu.Lock()
	defer r.clientMu.Unlock()
	if r.caClient != nil && r.clientCAPEM == caPEM {
		return r.caClient
	}
	if r.caClient != nil {
		r.caClient.CloseIdleConnections()
	}
	var tlsConfig *tls.Config
	if caPEM != "" {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM([]byte(caPEM)) {
			tlsConfig = &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			}
		}
	}
	r.clientCAPEM = caPEM
	r.caClient = &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsConfig, IdleConnTimeout: 90 * time.Second},
		Timeout:   defaultReviewTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return r.caClient
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func parseServiceAccountUsername(username any) (namespace string, saName string, ok bool) {
	raw, isStr := username.(string)
	if !isStr {
		return "", "", false
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 4 {
		return "", "", false
	}
	if parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" || parts[3] == "" {
		return "", "", false
	}
	return parts[2], parts[3], true
}

func parseAudiences(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, isStr := item.(string); isStr {
			out = append(out, s)
		}
	}
	return out
}

func tokenReviewExtraString(extra any, key string) string {
	m, ok := extra.(map[string]any)
	if !ok {
		return ""
	}
	vals, ok := m[key].([]any)
	if !ok || len(vals) != 1 {
		return ""
	}
	s, ok := vals[0].(string)
	if !ok {
		return ""
	}
	return s
}

func parseTokenReview(body any, audience string) ReviewResult {
	root, ok := body.(map[string]any)
	if !ok {
		return ReviewResult{Authenticated: false}
	}
	status, ok := root["status"].(map[string]any)
	if !ok {
		return ReviewResult{Authenticated: false}
	}
	authenticated, _ := status["authenticated"].(bool)
	if !authenticated {
		return ReviewResult{Authenticated: false}
	}

	audiences := parseAudiences(status["audiences"])
	if !slices.Contains(audiences, audience) {
		return ReviewResult{Authenticated: false}
	}

	userObj, _ := status["user"].(map[string]any)
	namespace, saName, ok := parseServiceAccountUsername(userObj["username"])
	if !ok {
		return ReviewResult{Authenticated: false}
	}

	podName := tokenReviewExtraString(userObj["extra"], "authentication.kubernetes.io/pod-name")
	podUID := tokenReviewExtraString(userObj["extra"], "authentication.kubernetes.io/pod-uid")

	result := ReviewResult{
		Authenticated: true,
		SAName:        saName,
		Namespace:     namespace,
		Audiences:     audiences,
	}
	if podName != "" && podUID != "" {
		result.PodName = podName
		result.PodUID = podUID
	}
	return result
}
