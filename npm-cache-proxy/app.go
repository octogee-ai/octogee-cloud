package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	NpmCacheCapabilityAudience         = "octogee-npm-cache-proxy"
	maxAuthorizationsInFlight          = 128
	maxCachedAuthorizations            = 2048
	maxRequestsPerCapability           = 4096
	maxConcurrentRequestsPerCapability = 16
	maxGlobalUpstreamRequests          = 128
	maxRequestTargetLength             = 4096
	cacheControlHeader                 = "Cache-Control"
	noStore                            = "no-store"
	requestTargetBase                  = "https://npm-cache-proxy.invalid"
	upstreamRequestTimeout             = 60 * time.Second
)

var (
	capabilityPattern              = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	bearerPattern                  = regexp.MustCompile(`^Bearer ([A-Za-z0-9_-]{43,128})$`)
	dotSegmentPattern              = regexp.MustCompile(`(?i)(?:^|/)(?:\.|%2e)(?:\.|%2e)?(?:/|\?|#|$)`)
	artifactRegistryNPMHostPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*-npm\.pkg\.dev$`)
	artifactRegistryRepoPattern    = regexp.MustCompile(`^/[a-z][a-z0-9-]{4,28}[a-z0-9]/[a-z][a-z0-9-]{0,62}/$`)
	requestTargetBaseURL, _        = url.Parse(requestTargetBase)
)

var forwardedResponseHeaders = []string{
	"Cache-Control",
	"Accept-Ranges",
	"Content-Disposition",
	"Content-Length",
	"Content-Range",
	"Content-Type",
	"Etag",
	"Last-Modified",
	"Vary",
}

type NpmCacheCapabilityAuthorization struct {
	GatewayID   string `json:"gatewayId"`
	UID         string `json:"uid"`
	Slug        string `json:"slug"`
	PodUID      string `json:"podUid"`
	Audience    string `json:"audience"`
	ExpiresAt   string `json:"expiresAt"`
	MaxRequests int    `json:"maxRequests"`
}

type NpmCacheProxyEvent struct {
	Outcome              string   `json:"outcome"`
	Status               int      `json:"status"`
	DurationMs           int64    `json:"durationMs"`
	Reason               string   `json:"reason,omitempty"`
	AuthorizationCache   string   `json:"authorizationCache,omitempty"`
	AuthorizationMs      *int64   `json:"authorizationMs,omitempty"`
	ArtifactCredentialMs *int64   `json:"artifactCredentialMs,omitempty"`
	UpstreamHeadersMs    *int64   `json:"upstreamHeadersMs,omitempty"`
	UpstreamAgeSeconds   *float64 `json:"upstreamAgeSeconds,omitempty"`
}

func (e NpmCacheProxyEvent) fields() map[string]any {
	m := map[string]any{
		"outcome":    e.Outcome,
		"status":     e.Status,
		"durationMs": e.DurationMs,
	}
	if e.Reason != "" {
		m["reason"] = e.Reason
	}
	if e.AuthorizationCache != "" {
		m["authorizationCache"] = e.AuthorizationCache
	}
	if e.AuthorizationMs != nil {
		m["authorizationMs"] = *e.AuthorizationMs
	}
	if e.ArtifactCredentialMs != nil {
		m["artifactCredentialMs"] = *e.ArtifactCredentialMs
	}
	if e.UpstreamHeadersMs != nil {
		m["upstreamHeadersMs"] = *e.UpstreamHeadersMs
	}
	if e.UpstreamAgeSeconds != nil {
		m["upstreamAgeSeconds"] = *e.UpstreamAgeSeconds
	}
	return m
}

type ProxyConfig struct {
	AuthorizeCapability         func(ctx context.Context, token string) (*NpmCacheCapabilityAuthorization, error)
	ArtifactRegistryAccessToken func(ctx context.Context) (string, error)
	UpstreamRegistryURL         string
	UpstreamDo                  func(req *http.Request) (*http.Response, error)
	NowMs                       func() int64
	ReportEvent                 func(event NpmCacheProxyEvent)
}

type cachedAuthorization struct {
	authorization     NpmCacheCapabilityAuthorization
	expiresAtMs       int64
	remainingRequests int
	activeRequests    int
	lastUsedAtMs      int64
}

type pendingAuth struct {
	done   chan struct{}
	record *cachedAuthorization
	err    error
}

type capabilityLease struct {
	authorizationCache string
	mu                 sync.Mutex
	released           bool
	releaseFn          func()
}

func (l *capabilityLease) release() {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return
	}
	l.released = true
	fn := l.releaseFn
	l.mu.Unlock()
	if fn != nil {
		fn()
	}
}

type capabilityGate struct {
	mu             sync.Mutex
	authorizations map[string]*cachedAuthorization
	pending        map[string]*pendingAuth
	authorize      func(ctx context.Context, token string) (*NpmCacheCapabilityAuthorization, error)
	nowMs          func() int64
}

func newCapabilityGate(authorize func(ctx context.Context, token string) (*NpmCacheCapabilityAuthorization, error), nowMs func() int64) *capabilityGate {
	return &capabilityGate{
		authorizations: make(map[string]*cachedAuthorization),
		pending:        make(map[string]*pendingAuth),
		authorize:      authorize,
		nowMs:          nowMs,
	}
}

func capabilityDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func parseExpiresAtMs(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

func validAuthorization(value *NpmCacheCapabilityAuthorization, nowMs int64) (int64, bool) {
	if value == nil || value.Audience != NpmCacheCapabilityAudience {
		return 0, false
	}
	expiresAtMs, ok := parseExpiresAtMs(value.ExpiresAt)
	if !ok || expiresAtMs <= nowMs {
		return 0, false
	}
	if value.MaxRequests <= 0 || value.MaxRequests > maxRequestsPerCapability {
		return 0, false
	}
	if value.GatewayID == "" || value.UID == "" || value.Slug == "" || value.PodUID == "" {
		return 0, false
	}
	return expiresAtMs, true
}

func (g *capabilityGate) removeExpiredLocked(nowMs int64) {
	for digest, cached := range g.authorizations {
		if cached.expiresAtMs <= nowMs && cached.activeRequests == 0 {
			delete(g.authorizations, digest)
		}
	}
}

func (g *capabilityGate) makeRoomLocked(nowMs int64) {
	g.removeExpiredLocked(nowMs)
	if len(g.authorizations) < maxCachedAuthorizations {
		return
	}
	var oldestDigest string
	var oldestAt int64
	found := false
	for digest, cached := range g.authorizations {
		if cached.activeRequests > 0 {
			continue
		}
		if !found || cached.lastUsedAtMs < oldestAt {
			oldestDigest = digest
			oldestAt = cached.lastUsedAtMs
			found = true
		}
	}
	if found {
		delete(g.authorizations, oldestDigest)
	}
}

func (g *capabilityGate) resolve(ctx context.Context, token, digest string, nowMs int64) (*cachedAuthorization, string, string) {
	g.mu.Lock()
	if cached, ok := g.authorizations[digest]; ok {
		if cached.expiresAtMs > nowMs {
			g.mu.Unlock()
			return cached, "warm", ""
		}
		if cached.activeRequests == 0 {
			delete(g.authorizations, digest)
		}
	}

	if p, ok := g.pending[digest]; ok {
		g.mu.Unlock()
		select {
		case <-p.done:
		case <-ctx.Done():
			return nil, "", "authorization-unavailable"
		}
		if p.err != nil {
			return nil, "", "authorization-unavailable"
		}
		if p.record == nil {
			return nil, "", "forbidden"
		}
		return p.record, "warm", ""
	}

	if len(g.pending) >= maxAuthorizationsInFlight {
		g.mu.Unlock()
		return nil, "", "authorization-unavailable"
	}

	p := &pendingAuth{done: make(chan struct{})}
	g.pending[digest] = p
	g.mu.Unlock()

	authorization, err := g.authorize(context.WithoutCancel(ctx), token)

	g.mu.Lock()
	delete(g.pending, digest)
	if err != nil {
		p.err = err
		close(p.done)
		g.mu.Unlock()
		return nil, "", "authorization-unavailable"
	}
	resolvedAtMs := g.nowMs()
	expiresAtMs, valid := validAuthorization(authorization, resolvedAtMs)
	if !valid {
		close(p.done)
		g.mu.Unlock()
		return nil, "", "forbidden"
	}

	g.makeRoomLocked(resolvedAtMs)
	record := &cachedAuthorization{
		authorization:     *authorization,
		expiresAtMs:       expiresAtMs,
		remainingRequests: authorization.MaxRequests,
		activeRequests:    0,
		lastUsedAtMs:      resolvedAtMs,
	}
	g.authorizations[digest] = record
	p.record = record
	close(p.done)
	g.mu.Unlock()

	return record, "cold", ""
}

func (g *capabilityGate) acquire(ctx context.Context, token string) (*capabilityLease, string) {
	if !capabilityPattern.MatchString(token) {
		return nil, "forbidden"
	}
	digest := capabilityDigest(token)
	nowMs := g.nowMs()
	record, cacheStatus, failure := g.resolve(ctx, token, digest, nowMs)
	if failure != "" {
		return nil, failure
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if record.expiresAtMs <= g.nowMs() {
		return nil, "forbidden"
	}
	if record.remainingRequests <= 0 {
		return nil, "request-limit"
	}
	if record.activeRequests >= maxConcurrentRequestsPerCapability {
		return nil, "concurrency-limit"
	}
	record.remainingRequests--
	record.activeRequests++
	record.lastUsedAtMs = g.nowMs()

	return &capabilityLease{
		authorizationCache: cacheStatus,
		releaseFn: func() {
			g.mu.Lock()
			record.activeRequests--
			g.mu.Unlock()
		},
	}, ""
}

type upstreamCapacity struct {
	mu     sync.Mutex
	active int
}

func (c *upstreamCapacity) acquire() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active >= maxGlobalUpstreamRequests {
		return false
	}
	c.active++
	return true
}

func (c *upstreamCapacity) release() {
	c.mu.Lock()
	c.active--
	c.mu.Unlock()
}

func ValidatedUpstreamRegistryURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return nil, errors.New("invalid npm cache upstream registry")
	}
	if u.Port() != "" || strings.Contains(u.Host, ":") || !artifactRegistryNPMHostPattern.MatchString(u.Hostname()) {
		return nil, errors.New("invalid npm cache upstream registry")
	}
	if u.RawPath != "" || !artifactRegistryRepoPattern.MatchString(u.Path) {
		return nil, errors.New("invalid npm cache upstream registry")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("invalid npm cache upstream registry")
	}
	return u, nil
}

func SafeRegistryTarget(rawTarget, upstreamRegistryURL string) (*url.URL, bool) {
	if rawTarget == "" || len(rawTarget) > maxRequestTargetLength || strings.HasPrefix(rawTarget, "//") {
		return nil, false
	}
	if strings.Contains(rawTarget, "\\") || dotSegmentPattern.MatchString(rawTarget) {
		return nil, false
	}
	parsed, err := url.Parse(rawTarget)
	if err != nil {
		return nil, false
	}
	resolved := requestTargetBaseURL.ResolveReference(parsed)
	if resolved.Scheme != "https" || resolved.Host != requestTargetBaseURL.Host {
		return nil, false
	}
	if resolved.User != nil || resolved.Fragment != "" {
		return nil, false
	}

	upstream, err := url.Parse(upstreamRegistryURL)
	if err != nil {
		return nil, false
	}

	escapedPath := resolved.EscapedPath()
	baseEscapedPath := strings.TrimSuffix(upstream.EscapedPath(), "/")
	fullEscapedPath := baseEscapedPath + escapedPath
	unescapedPath, err := url.PathUnescape(fullEscapedPath)
	if err != nil {
		return nil, false
	}

	target := *upstream
	target.Path = unescapedPath
	if fullEscapedPath != unescapedPath {
		target.RawPath = fullEscapedPath
	} else {
		target.RawPath = ""
	}
	target.RawQuery = resolved.RawQuery
	target.ForceQuery = resolved.ForceQuery
	target.Fragment = ""
	return &target, true
}

func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if header == "" {
		return ""
	}
	matches := bearerPattern.FindStringSubmatch(header)
	if len(matches) != 2 {
		return ""
	}
	return matches[1]
}

func proxyStatusForFailure(failure string) int {
	switch failure {
	case "forbidden":
		return http.StatusForbidden
	case "authorization-unavailable":
		return http.StatusServiceUnavailable
	default:
		return http.StatusTooManyRequests
	}
}

func upstreamAgeSeconds(resp *http.Response) *float64 {
	values := resp.Header.Values("Age")
	if len(values) == 0 {
		return nil
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		v := 0.0
		return &v
	}
	age, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(age) || math.IsInf(age, 0) {
		return nil
	}
	return &age
}

func safeErrorReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TimeoutError"
	}
	if errors.Is(err, context.Canceled) {
		return "AbortError"
	}
	return "Error"
}

func NewNpmCacheProxyHandler(cfg ProxyConfig) (http.Handler, error) {
	upstream, err := ValidatedUpstreamRegistryURL(cfg.UpstreamRegistryURL)
	if err != nil {
		return nil, err
	}
	nowMs := cfg.NowMs
	if nowMs == nil {
		nowMs = func() int64 { return time.Now().UnixMilli() }
	}
	report := cfg.ReportEvent
	if report == nil {
		report = func(NpmCacheProxyEvent) {}
	}
	upstreamDo := cfg.UpstreamDo
	if upstreamDo == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConns = 256
		transport.MaxIdleConnsPerHost = 128
		transport.IdleConnTimeout = 90 * time.Second
		transport.ResponseHeaderTimeout = 30 * time.Second
		client := &http.Client{
			Transport: transport,
			Timeout:   upstreamRequestTimeout,
		}
		upstreamDo = client.Do
	}
	gate := newCapabilityGate(cfg.AuthorizeCapability, nowMs)
	capacity := &upstreamCapacity{}
	validatedUpstreamStr := upstream.String()

	reject := func(w http.ResponseWriter, startedAtMs int64, status int, reason string, authorizationMs *int64) {
		w.Header().Set(cacheControlHeader, noStore)
		w.WriteHeader(status)
		report(NpmCacheProxyEvent{
			Outcome:         "rejected",
			Status:          status,
			DurationMs:      nowMs() - startedAtMs,
			Reason:          reason,
			AuthorizationMs: authorizationMs,
		})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set(cacheControlHeader, noStore)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(`{"status":"ok"}`))
			}
			return
		}

		startedAtMs := nowMs()
		readMethod := r.Method == http.MethodGet || r.Method == http.MethodHead
		var target *url.URL
		if readMethod {
			rawTarget := r.RequestURI
			if rawTarget == "" {
				rawTarget = r.URL.RequestURI()
			}
			var ok bool
			target, ok = SafeRegistryTarget(rawTarget, validatedUpstreamStr)
			if !ok {
				target = nil
			}
		}
		if target == nil {
			invalidStatus := http.StatusMethodNotAllowed
			if readMethod {
				invalidStatus = http.StatusNotFound
			}
			reject(w, startedAtMs, invalidStatus, "target", nil)
			return
		}

		token := bearerToken(r)
		if token == "" {
			reject(w, startedAtMs, http.StatusForbidden, "auth", nil)
			return
		}

		authStartedAtMs := nowMs()
		lease, failure := gate.acquire(r.Context(), token)
		authorizationMs := nowMs() - authStartedAtMs
		if failure != "" {
			reject(w, startedAtMs, proxyStatusForFailure(failure), failure, &authorizationMs)
			return
		}

		if !capacity.acquire() {
			lease.release()
			reject(w, startedAtMs, http.StatusTooManyRequests, "capacity", &authorizationMs)
			return
		}

		headersSent := false
		defer func() {
			capacity.release()
			lease.release()
		}()

		credStartedAtMs := nowMs()
		accessToken, err := cfg.ArtifactRegistryAccessToken(r.Context())
		artifactCredentialMs := nowMs() - credStartedAtMs
		if err == nil && accessToken == "" {
			err = errors.New("artifact registry access token unavailable")
		}
		if err != nil {
			w.Header().Set(cacheControlHeader, noStore)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"npm_cache_upstream_unavailable"}`))
			report(NpmCacheProxyEvent{
				Outcome:            "upstream-error",
				Status:             http.StatusBadGateway,
				DurationMs:         nowMs() - startedAtMs,
				AuthorizationCache: lease.authorizationCache,
				AuthorizationMs:    &authorizationMs,
				Reason:             safeErrorReason(err),
			})
			return
		}

		upstreamCtx, cancel := context.WithTimeout(r.Context(), upstreamRequestTimeout)
		defer cancel()

		upstreamReq, err := http.NewRequestWithContext(upstreamCtx, r.Method, target.String(), nil)
		if err != nil {
			w.Header().Set(cacheControlHeader, noStore)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"npm_cache_upstream_unavailable"}`))
			report(NpmCacheProxyEvent{
				Outcome:            "upstream-error",
				Status:             http.StatusBadGateway,
				DurationMs:         nowMs() - startedAtMs,
				AuthorizationCache: lease.authorizationCache,
				AuthorizationMs:    &authorizationMs,
				Reason:             safeErrorReason(err),
			})
			return
		}

		accept := r.Header.Get("Accept")
		if accept == "" {
			accept = "application/json"
		}
		upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
		upstreamReq.Header.Set("Accept", accept)
		upstreamReq.Header.Set("Accept-Encoding", "identity")
		upstreamReq.Header.Set("User-Agent", "octogee-npm-cache-proxy/1")
		for _, header := range []string{"If-Modified-Since", "If-None-Match", "Range"} {
			if value := r.Header.Get(header); value != "" {
				upstreamReq.Header.Set(header, value)
			}
		}

		upstreamStartedAtMs := nowMs()
		upstreamResp, err := upstreamDo(upstreamReq)
		upstreamHeadersMs := nowMs() - upstreamStartedAtMs
		if err != nil {
			w.Header().Set(cacheControlHeader, noStore)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"npm_cache_upstream_unavailable"}`))
			report(NpmCacheProxyEvent{
				Outcome:            "upstream-error",
				Status:             http.StatusBadGateway,
				DurationMs:         nowMs() - startedAtMs,
				AuthorizationCache: lease.authorizationCache,
				AuthorizationMs:    &authorizationMs,
				Reason:             safeErrorReason(err),
			})
			return
		}
		defer upstreamResp.Body.Close()

		for _, header := range forwardedResponseHeaders {
			if values := upstreamResp.Header.Values(header); len(values) > 0 {
				w.Header().Set(header, strings.Join(values, ", "))
			}
		}
		w.WriteHeader(upstreamResp.StatusCode)
		headersSent = true

		if r.Method != http.MethodHead && upstreamResp.Body != nil {
			if _, copyErr := io.Copy(w, upstreamResp.Body); copyErr != nil {
				report(NpmCacheProxyEvent{
					Outcome:            "upstream-error",
					Status:             http.StatusBadGateway,
					DurationMs:         nowMs() - startedAtMs,
					AuthorizationCache: lease.authorizationCache,
					AuthorizationMs:    &authorizationMs,
					Reason:             safeErrorReason(copyErr),
				})
				if headersSent {
					panic(http.ErrAbortHandler)
				}
				return
			}
		}

		report(NpmCacheProxyEvent{
			Outcome:              "success",
			Status:               upstreamResp.StatusCode,
			DurationMs:           nowMs() - startedAtMs,
			AuthorizationCache:   lease.authorizationCache,
			AuthorizationMs:      &authorizationMs,
			ArtifactCredentialMs: &artifactCredentialMs,
			UpstreamHeadersMs:    &upstreamHeadersMs,
			UpstreamAgeSeconds:   upstreamAgeSeconds(upstreamResp),
		})
	}), nil
}
