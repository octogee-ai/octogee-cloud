package broker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	defaultAnthropicUpstreamBaseURL  = "https://api.anthropic.com"
	defaultOpenRouterUpstreamBaseURL = "https://openrouter.ai/api"
	defaultOpenAIUpstreamBaseURL     = "https://api.openai.com"
	defaultHouseModel                = "claude-haiku-4-5"
	defaultOpenRouterHouseModel      = "z-ai/glm-5.2"
	defaultOpenAIHouseModel          = "gpt-6-luna"
	defaultVertexHouseModel          = "claude-haiku-4-5@20251001"
	defaultVertexGeminiHouseModel    = "gemini-3.1-flash-lite"
	platformOpenAIEmbeddingModel     = "text-embedding-3-small"
	defaultBodyLimitBytes            = int64(32 * 1024 * 1024)
	defaultUpstreamHeaderTimeoutMs   = 120_000
	defaultPreAuthCapacity           = 300.0
	defaultPreAuthRefillPerSecond    = 100.0
	defaultPreAuthInvalidCapacity    = 30.0
	defaultPreAuthInvalidRefill      = 1.0
	defaultPreAuthMaxBuckets         = 10_000
	chatCompletionsPath              = "/v1/chat/completions"
	defaultProjectedAPITokenPath     = "/var/run/secrets/octogee-api/token"
	k8sSATokenHeader                 = "x-k8s-sa-token"
	maxLoggedPathSegments            = 6
	refusalLogsPerMinute             = 60
)

var (
	// The catalog exposes route order. Keep the declarations in wire order.
	allowedEndpointsByProvider = map[model.ModelBrokerProvider][]string{
		model.ProviderAnthropic:  {"GET /v1/models", "POST /v1/messages", "POST /v1/messages/count_tokens"},
		model.ProviderOpenRouter: {"GET /v1/models", "POST " + chatCompletionsPath},
		model.ProviderVertex:     {"GET /v1/models", "POST /v1/messages", "POST " + chatCompletionsPath},
		model.ProviderOpenAI:     {"GET /v1/models", "POST " + chatCompletionsPath, "POST /v1/responses"},
		model.ProviderMeta:       {"POST /v1/responses"},
	}
	allowedOpenAIEmbeddingEndpoints = []string{"POST /v1/embeddings"}
	knownMethods                    = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}
	knownPathSegments               = []string{"v1", "models", "messages", "count_tokens", "chat", "completions", "responses", "embeddings", "catalog"}

	forbiddenResponseHeaders = map[string]struct{}{
		"connection":          {},
		"content-encoding":    {},
		"content-length":      {},
		"keep-alive":          {},
		"proxy-authenticate":  {},
		"proxy-authorization": {},
		"te":                  {},
		"trailer":             {},
		"transfer-encoding":   {},
		"upgrade":             {},
	}

	passthroughRequestHeaders = map[string]struct{}{
		"accept":            {},
		"anthropic-beta":    {},
		"anthropic-version": {},
		"content-type":      {},
		"user-agent":        {},
	}

	providerLabels = map[model.ModelBrokerProvider]string{
		model.ProviderAnthropic:  "Anthropic",
		model.ProviderVertex:     "Vertex AI",
		model.ProviderOpenAI:     "OpenAI",
		model.ProviderMeta:       "Meta",
		model.ProviderOpenRouter: "OpenRouter",
	}
)

type PreAuthRateLimitConfig struct {
	Capacity               float64
	RefillPerSecond        float64
	InvalidCapacity        float64
	InvalidRefillPerSecond float64
	MaxBuckets             int
}

type AppDeps struct {
	Store                     pgstore.TokenStore
	UsageStore                UsageStore
	ProviderKeys              map[model.ModelBrokerProvider]string
	ProviderKeyResolver       ProviderKeyResolver
	Vertex                    *VertexBrokerConfig
	UpstreamBaseURL           string
	ProviderUpstreamBaseURLs  map[model.ModelBrokerProvider]string
	HouseModel                string
	ProviderHouseModels       map[model.ModelBrokerProvider]string
	VertexGeminiHouseModel    string
	ResolveHouseModel         func(ctx context.Context) (*ResolvedHouseModel, error)
	RequireHouseModelProvider bool
	HTTPClient                *http.Client
	UpstreamHeaderTimeoutMs   int64
	Now                       func() int64
	BodyLimitBytes            int64
	OnMeteringError           func(err error)
	GrantResolver             *CachedOwnerGrantResolver
	RequireOwnerGrants        bool
	OwnerResolver             *OwnerResolver
	SleepStateReader          pgstore.GatewaySleepStateReader
	Log                       func(msg string, fields map[string]any)
	Warn                      func(msg string, fields map[string]any)
	OnBudgetInterruption      FundedBudgetInterruptionHandler
	Rails                     ModelBrokerRailRegistry
	ControlHandler            http.Handler
	ControlPathMatcher        func(pathname string) bool
	InFlightReservations      *InFlightSpendReservationTracker
	SpendLeaseStore           SpendLeaseStore
	PreAuthRateLimit          *PreAuthRateLimitConfig
}

type upstreamHeaderTimeoutError struct{}

func (e *upstreamHeaderTimeoutError) Error() string {
	return "llm broker upstream timed out"
}

func DefaultOutboundTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func BudgetInterruptionWebhookHandler(getenv func(string) string, httpClient *http.Client, tokenPathOverride string) FundedBudgetInterruptionHandler {
	webhookURL := strings.TrimSpace(getenv("LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL"))
	if webhookURL == "" {
		return nil
	}
	if httpClient == nil {
		httpClient = &http.Client{Transport: DefaultOutboundTransport(), Timeout: 60 * time.Second}
	}
	tokPath := tokenPathOverride
	if tokPath == "" {
		tokPath = strings.TrimSpace(getenv("OCTOGEE_API_SA_TOKEN_PATH"))
	}
	if tokPath == "" {
		tokPath = defaultProjectedAPITokenPath
	}
	return func(uid string, reason model.FundedBudgetInterruption) error {
		tokBytes, err := os.ReadFile(tokPath)
		if err != nil {
			return errors.New("projected service-account token unavailable")
		}
		token := strings.TrimSpace(string(tokBytes))
		if token == "" {
			return errors.New("projected service-account token unavailable")
		}
		payload, _ := json.Marshal(map[string]any{"uid": uid, "reason": string(reason)})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(k8sSATokenHeader, token)
		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("budget interruption webhook failed (%d)", resp.StatusCode)
		}
		return nil
	}
}

type BrokerHandler struct {
	deps                    AppDeps
	httpClient              *http.Client
	upstreamBaseURLs        map[model.ModelBrokerProvider]string
	houseModels             map[model.ModelBrokerProvider]string
	vertexGeminiHouseModel  string
	now                     func() int64
	upstreamHeaderTimeoutMs int64
	bodyLimitBytes          int64
	reservations            *InFlightSpendReservationTracker
	spendLeaseStore         SpendLeaseStore
	meteringHolds           *meteringHolds
	v1RateLimiter           *FixedWindowRateLimiter
	catalogUnauthLimiter    *FixedWindowRateLimiter
	catalogAuthLimiter      *FixedWindowRateLimiter
	refusalLogLimiter       *FixedWindowRateLimiter
	ipRequestBucket         *BoundedTokenBucket
	invalidAuthBucket       *BoundedTokenBucket
	metrics                 *metrics.BrokerMetrics
	draining                atomic.Bool
}

func configuredStr(values ...string) string {
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func NewBrokerHandler(deps AppDeps) (*BrokerHandler, error) {
	if deps.RequireOwnerGrants && (deps.GrantResolver == nil || deps.OwnerResolver == nil) {
		return nil, errors.New("model broker owner grant enforcement requires grant and owner resolution")
	}
	now := deps.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	cli := deps.HTTPClient
	if cli == nil {
		cli = &http.Client{Transport: DefaultOutboundTransport()}
	}
	cloneCli := *cli
	cloneCli.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	upstreamHeaderTimeoutMs := deps.UpstreamHeaderTimeoutMs
	if upstreamHeaderTimeoutMs <= 0 {
		upstreamHeaderTimeoutMs = defaultUpstreamHeaderTimeoutMs
	}
	bodyLimit := deps.BodyLimitBytes
	if bodyLimit <= 0 {
		bodyLimit = defaultBodyLimitBytes
	}
	reservations := deps.InFlightReservations
	if reservations == nil {
		reservations = NewInFlightSpendReservationTracker()
	}
	spendLeaseStore := deps.SpendLeaseStore
	if spendLeaseStore == nil {
		spendLeaseStore = NewInMemorySpendLeaseStore(now)
	}

	preCfg := deps.PreAuthRateLimit
	capVal := defaultPreAuthCapacity
	refillVal := defaultPreAuthRefillPerSecond
	invCap := defaultPreAuthInvalidCapacity
	invRefill := defaultPreAuthInvalidRefill
	maxBuckets := defaultPreAuthMaxBuckets
	if preCfg != nil {
		if preCfg.Capacity > 0 {
			capVal = preCfg.Capacity
		}
		if preCfg.RefillPerSecond > 0 {
			refillVal = preCfg.RefillPerSecond
		}
		if preCfg.InvalidCapacity > 0 {
			invCap = preCfg.InvalidCapacity
		}
		if preCfg.InvalidRefillPerSecond > 0 {
			invRefill = preCfg.InvalidRefillPerSecond
		}
		if preCfg.MaxBuckets > 0 {
			maxBuckets = preCfg.MaxBuckets
		}
	}

	baseURLs := map[model.ModelBrokerProvider]string{
		model.ProviderAnthropic:  strings.TrimRight(configuredStr(deps.ProviderUpstreamBaseURLs[model.ProviderAnthropic], deps.UpstreamBaseURL, defaultAnthropicUpstreamBaseURL), "/"),
		model.ProviderOpenRouter: strings.TrimRight(configuredStr(deps.ProviderUpstreamBaseURLs[model.ProviderOpenRouter], defaultOpenRouterUpstreamBaseURL), "/"),
		model.ProviderOpenAI:     strings.TrimRight(configuredStr(deps.ProviderUpstreamBaseURLs[model.ProviderOpenAI], defaultOpenAIUpstreamBaseURL), "/"),
		model.ProviderVertex:     "",
		model.ProviderMeta:       "https://api.meta.ai",
	}
	houseModels := map[model.ModelBrokerProvider]string{
		model.ProviderAnthropic:  configuredStr(deps.ProviderHouseModels[model.ProviderAnthropic], deps.HouseModel, defaultHouseModel),
		model.ProviderOpenRouter: configuredStr(deps.ProviderHouseModels[model.ProviderOpenRouter], defaultOpenRouterHouseModel),
		model.ProviderOpenAI:     configuredStr(deps.ProviderHouseModels[model.ProviderOpenAI], defaultOpenAIHouseModel),
		model.ProviderVertex:     configuredStr(deps.ProviderHouseModels[model.ProviderVertex], defaultVertexHouseModel),
		model.ProviderMeta:       "muse-ember-1.0",
	}

	h := &BrokerHandler{
		deps:                    deps,
		httpClient:              &cloneCli,
		upstreamBaseURLs:        baseURLs,
		houseModels:             houseModels,
		vertexGeminiHouseModel:  configuredStr(deps.VertexGeminiHouseModel, defaultVertexGeminiHouseModel),
		now:                     now,
		upstreamHeaderTimeoutMs: upstreamHeaderTimeoutMs,
		bodyLimitBytes:          bodyLimit,
		reservations:            reservations,
		spendLeaseStore:         spendLeaseStore,
		v1RateLimiter:           NewFixedWindowRateLimiter(60_000, 60_000, now),
		catalogUnauthLimiter:    NewFixedWindowRateLimiter(60_000, 2_400, now),
		catalogAuthLimiter:      NewFixedWindowRateLimiter(60_000, 120, now),
		refusalLogLimiter:       NewFixedWindowRateLimiter(60_000, refusalLogsPerMinute, now),
		ipRequestBucket:         NewBoundedTokenBucket(capVal, refillVal, maxBuckets),
		invalidAuthBucket:       NewBoundedTokenBucket(invCap, invRefill, maxBuckets),
		metrics:                 metrics.NewBrokerMetrics(),
	}
	h.meteringHolds = &meteringHolds{
		pending:    make(map[string][]ModelBrokerUsageRecordInput),
		leaseStore: spendLeaseStore,
		holdTTL:    defaultMeteringHoldTTL,
		onError:    h.reportError,
	}
	return h, nil
}

func (h *BrokerHandler) BeginDrain() {
	h.draining.Store(true)
}

func (h *BrokerHandler) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *BrokerHandler) writeJSONError(w http.ResponseWriter, status int, msg string) {
	h.writeJSON(w, status, map[string]any{"error": msg})
}

func (h *BrokerHandler) reportError(err error) {
	if err != nil {
		if h.metrics != nil {
			h.metrics.MeteringErrorsTotal.Inc(nil)
		}
		if h.deps.OnMeteringError != nil {
			h.deps.OnMeteringError(err)
		}
	}
}

func (h *BrokerHandler) reportRequestError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Canceled) {
		if h.deps.Log != nil {
			h.deps.Log("llm-broker request canceled by client", map[string]any{"err": err.Error()})
		}
		return
	}
	h.reportError(err)
}

func clientIPKey(r *http.Request) string {
	if r.RemoteAddr == "" {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func extractBrokerAuthToken(r *http.Request) string {
	if xKey := strings.TrimSpace(r.Header.Get("x-api-key")); xKey != "" {
		return xKey
	}
	auth := r.Header.Get("authorization")
	if auth == "" {
		return ""
	}
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

func isAllowedEndpoint(method, pathname string) bool {
	key := strings.ToUpper(method) + " " + pathname
	for _, set := range allowedEndpointsByProvider {
		if slices.Contains(set, key) {
			return true
		}
	}
	return slices.Contains(allowedOpenAIEmbeddingEndpoints, key)
}

func isProviderAllowedEndpoint(record model.ModelBrokerTokenRecord, method, pathname string) bool {
	key := strings.ToUpper(method) + " " + pathname
	if record.Purpose == model.PurposeEmbeddings {
		return record.Provider == model.ProviderOpenAI && slices.Contains(allowedOpenAIEmbeddingEndpoints, key)
	}
	return slices.Contains(allowedEndpointsByProvider[record.Provider], key)
}

func (h *BrokerHandler) providerConfigured(p model.ModelBrokerProvider) bool {
	if p == model.ProviderVertex {
		return h.deps.Vertex != nil
	}
	return strings.TrimSpace(h.deps.ProviderKeys[p]) != ""
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusCaptureWriter) WriteHeader(code int) {
	if s.Header().Get("Content-Type") == "" && code >= 200 && code != 204 && code != 304 {
		s.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusCaptureWriter) Write(p []byte) (int, error) {
	if s.Header().Get("Content-Type") == "" {
		s.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	if !s.wroteHeader {
		s.status = http.StatusOK
		s.wroteHeader = true
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusCaptureWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

func statusClassLabel(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500:
		return "5xx"
	default:
		return "other"
	}
}

func boundedMethodLabel(method string) string {
	switch strings.ToUpper(method) {
	case http.MethodGet:
		return http.MethodGet
	case http.MethodHead:
		return http.MethodHead
	case http.MethodPost:
		return http.MethodPost
	case http.MethodPut:
		return http.MethodPut
	case http.MethodPatch:
		return http.MethodPatch
	case http.MethodDelete:
		return http.MethodDelete
	case http.MethodOptions:
		return http.MethodOptions
	default:
		return "OTHER"
	}
}

func canonicalProviderLabel(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic":
		return "anthropic"
	case "openrouter":
		return "openrouter"
	case "openai":
		return "openai"
	case "vertex":
		return "vertex"
	case "meta":
		return "meta"
	default:
		return "other"
	}
}

func (h *BrokerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	pathname := r.URL.Path
	if pathname == "/metrics" && r.Method == http.MethodGet {
		metrics.Handler(h.metrics.Registry).ServeHTTP(w, r)
		return
	}
	if (pathname == "/healthz" || pathname == "/health" || pathname == "/readyz") && r.Method == http.MethodGet {
		if pathname == "/readyz" && !h.draining.Load() {
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			defer cancel()
			if err := h.spendLeaseStore.Ready(ctx); err != nil {
				h.writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "status": "spend store unavailable"})
				return
			}
		}
		h.handleHealthz(w)
		return
	}
	started := time.Now()
	route := "other"
	switch {
	case pathname == "/v1/catalog" && r.Method == http.MethodGet:
		route = "catalog"
	case h.deps.ControlHandler != nil && h.deps.ControlPathMatcher != nil && h.deps.ControlPathMatcher(pathname):
		route = "control"
	case pathname == "/v1" || strings.HasPrefix(pathname, "/v1/"):
		route = "v1"
	}
	h.metrics.InflightRequests.Inc(map[string]string{"route": route})
	rec := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		h.metrics.InflightRequests.Dec(map[string]string{"route": route})
		sc := statusClassLabel(rec.status)
		h.metrics.RequestsTotal.Inc(map[string]string{"route": route, "method": boundedMethodLabel(r.Method), "status_class": sc})
		h.metrics.RequestDurationSeconds.Observe(map[string]string{"route": route, "status_class": sc}, time.Since(started).Seconds())
	}()

	if route == "catalog" {
		h.handleCatalog(rec, r)
		return
	}
	if route == "control" {
		h.deps.ControlHandler.ServeHTTP(rec, r)
		return
	}
	if route == "v1" {
		h.handleV1Proxy(rec, r)
		return
	}
	h.refuseEndpoint(rec, r, nil)
}

func (h *BrokerHandler) refuseEndpoint(w http.ResponseWriter, r *http.Request, record *model.ModelBrokerTokenRecord) {
	if logAllowed, _, _ := h.refusalLogLimiter.CheckAndIncrement(clientIPKey(r)); logAllowed && h.deps.Log != nil {
		method := r.Method
		if !slices.Contains(knownMethods, method) {
			method = "*"
		}
		fields := map[string]any{"method": method, "pathShape": endpointPathShape(r.URL.Path)}
		if record != nil {
			fields["provider"] = string(record.Provider)
			fields["purpose"] = string(record.Purpose)
			fields["gatewayId"] = record.GatewayID
		}
		h.deps.Log("llm-broker endpoint refused", fields)
	}
	h.writeJSONError(w, http.StatusNotFound, "unsupported LLM broker endpoint")
}

func endpointPathShape(pathname string) string {
	segments := strings.SplitN(strings.Trim(pathname, "/"), "/", maxLoggedPathSegments+1)
	for i, segment := range segments {
		switch {
		case i == maxLoggedPathSegments:
			segments[i] = "..."
		case !slices.Contains(knownPathSegments, segment):
			segments[i] = "*"
		}
	}
	return "/" + strings.Join(segments, "/")
}

func (h *BrokerHandler) handleHealthz(w http.ResponseWriter) {
	if h.draining.Load() {
		h.writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":      false,
			"status":  "draining",
			"service": "llm-broker",
		})
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": "llm-broker",
		"providers": map[string]bool{
			"anthropic":  h.providerConfigured(model.ProviderAnthropic),
			"openrouter": h.providerConfigured(model.ProviderOpenRouter),
			"openai":     h.providerConfigured(model.ProviderOpenAI),
			"vertex":     h.providerConfigured(model.ProviderVertex),
			"meta":       h.providerConfigured(model.ProviderMeta),
		},
	})
}

func (h *BrokerHandler) rejectBrokerToken(w http.ResponseWriter, pathname string, lookup model.ModelBrokerTokenLookup) {
	rejection := string(lookup.Outcome)
	if lookup.Outcome == model.TokenLookupValid {
		rejection = "uncapped"
	}
	if h.deps.Log != nil {
		var fields map[string]any
		if lookup.Outcome == model.TokenLookupUnknown || lookup.Record == nil {
			fields = map[string]any{"path": pathname}
		} else {
			fields = map[string]any{
				"path":      pathname,
				"gatewayId": lookup.Record.GatewayID,
				"ownerUid":  lookup.Record.OwnerUID,
				"provider":  string(lookup.Record.Provider),
				"expiresAt": lookup.Record.ExpiresAt,
			}
		}
		h.deps.Log("broker token rejected: "+rejection, fields)
	}
	msg := "invalid broker token"
	switch lookup.Outcome {
	case model.TokenLookupExpired:
		msg = "broker token expired"
	case model.TokenLookupRevoked:
		msg = "broker token revoked"
	}
	h.writeJSONError(w, http.StatusUnauthorized, msg)
}

func (h *BrokerHandler) rejectSleepingGateway(w http.ResponseWriter, record model.ModelBrokerTokenRecord) {
	if h.deps.OwnerResolver != nil {
		h.deps.OwnerResolver.Invalidate(record.GatewayID, record.OwnerUID)
	}
	if h.deps.ProviderKeyResolver != nil {
		h.deps.ProviderKeyResolver.Invalidate(record.GatewayID, record.OwnerUID)
	}
	if h.deps.Log != nil {
		h.deps.Log("broker request rejected: gateway_sleeping", map[string]any{
			"gatewayId": record.GatewayID,
			"ownerUid":  record.OwnerUID,
			"provider":  string(record.Provider),
		})
	}
	h.writeJSON(w, http.StatusForbidden, map[string]any{
		"error": "gateway_sleeping",
		"code":  "gateway_sleeping",
	})
}

func (h *BrokerHandler) authorizeBrokerOwner(ctx context.Context, record model.ModelBrokerTokenRecord, w http.ResponseWriter, bypassCache bool) (*model.ModelBrokerTokenRecord, bool) {
	if h.deps.OwnerResolver == nil {
		if h.deps.SleepStateReader != nil {
			sleepState, err := h.deps.SleepStateReader.GetGatewaySleepState(ctx, record.GatewayID)
			if err != nil {
				h.reportRequestError(ctx, err)
				h.writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "gateway sleep state unavailable",
					"code":  "gateway_sleeping",
				})
				return nil, false
			}
			if IsGatewaySleepBlocked(sleepState) {
				h.rejectSleepingGateway(w, record)
				return nil, false
			}
		}
		cp := record
		return &cp, true
	}
	var traceSource *model.ModelBrokerTokenTraceSource
	if record.Trace != nil {
		src := record.Trace.Source
		traceSource = &src
	}
	ownerUID, allowed, err := h.deps.OwnerResolver.Resolve(ctx, OwnerAccessInput{
		GatewayID:   record.GatewayID,
		OwnerUID:    record.OwnerUID,
		TraceSource: traceSource,
		SecretName:  record.SecretName,
		BypassCache: bypassCache,
	})
	if err != nil {
		if errors.Is(err, ErrGatewaySleeping) {
			h.rejectSleepingGateway(w, record)
			return nil, false
		}
		h.reportRequestError(ctx, err)
		h.writeJSONError(w, http.StatusServiceUnavailable, "model broker owner resolution failed")
		return nil, false
	}
	if allowed {
		if !h.deps.RequireOwnerGrants || record.Purpose != model.PurposeModel {
			cp := record
			return &cp, true
		}
		if ownerUID != "" {
			cp := record
			cp.OwnerUID = &ownerUID
			return &cp, true
		}
	}
	h.deps.OwnerResolver.Invalidate(record.GatewayID, record.OwnerUID)
	if h.deps.ProviderKeyResolver != nil {
		h.deps.ProviderKeyResolver.Invalidate(record.GatewayID, record.OwnerUID)
	}
	h.writeJSONError(w, http.StatusForbidden, "model broker owner is not active")
	return nil, false
}

func (h *BrokerHandler) authorizeBrokerCredential(r *http.Request, w http.ResponseWriter, bypassCache bool, onInvalid func()) (*model.ModelBrokerTokenRecord, bool) {
	rawToken := extractBrokerAuthToken(r)
	nowMs := h.now()
	var lookup model.ModelBrokerTokenLookup
	var err error
	if bypassCache {
		lookup, err = h.deps.Store.LookupTokenUncached(r.Context(), rawToken, nowMs)
	} else {
		lookup, err = h.deps.Store.LookupToken(r.Context(), rawToken, nowMs)
	}
	if err != nil {
		h.reportRequestError(r.Context(), err)
		h.writeJSONError(w, http.StatusServiceUnavailable, "model catalog unavailable")
		return nil, false
	}
	if lookup.Outcome != model.TokenLookupValid || lookup.Record == nil || !lookup.Record.Capped {
		if rawToken != "" {
			h.deps.Store.InvalidateToken(rawToken)
		}
		if lookup.Outcome != model.TokenLookupUnknown && lookup.Record != nil {
			h.deps.Store.InvalidateTokenHash(lookup.Record.TokenHash)
			if h.deps.OwnerResolver != nil {
				h.deps.OwnerResolver.Invalidate(lookup.Record.GatewayID, lookup.Record.OwnerUID)
			}
			if h.deps.ProviderKeyResolver != nil {
				h.deps.ProviderKeyResolver.Invalidate(lookup.Record.GatewayID, lookup.Record.OwnerUID)
			}
		}
		if onInvalid != nil {
			onInvalid()
		}
		h.rejectBrokerToken(w, r.URL.Path, lookup)
		return nil, false
	}
	authorized, ok := h.authorizeBrokerOwner(r.Context(), *lookup.Record, w, bypassCache)
	if !ok {
		h.deps.Store.InvalidateTokenHash(lookup.Record.TokenHash)
		return nil, false
	}
	return authorized, true
}

func (h *BrokerHandler) resolveProviderKey(ctx context.Context, record model.ModelBrokerTokenRecord, bypassCache bool) (*ProviderKey, string) {
	if record.Provider == model.ProviderVertex {
		if h.deps.Vertex == nil {
			return nil, "no_key_configured"
		}
		tok, err := h.deps.Vertex.AccessToken(ctx)
		if err != nil {
			h.reportRequestError(ctx, err)
			return nil, "key_resolution_failed"
		}
		if tok == "" {
			return nil, "no_key_configured"
		}
		return &ProviderKey{APIKey: tok, Source: KeySourcePlatform}, ""
	}
	if h.deps.ProviderKeyResolver != nil {
		key, err := h.deps.ProviderKeyResolver.Resolve(ctx, ResolveProviderKeyInput{
			Provider:    record.Provider,
			Record:      record,
			BypassCache: bypassCache,
		})
		if err != nil {
			h.reportRequestError(ctx, err)
			return nil, "key_resolution_failed"
		}
		if key == nil {
			return nil, "no_key_configured"
		}
		return key, ""
	}
	apiKey := strings.TrimSpace(h.deps.ProviderKeys[record.Provider])
	if apiKey == "" {
		return nil, "no_key_configured"
	}
	return &ProviderKey{APIKey: apiKey, Source: KeySourcePlatform}, ""
}

func (h *BrokerHandler) handleCatalog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ipKey := clientIPKey(r)
	if limited, retry := h.catalogUnauthLimiter.IsLimited(ipKey); limited {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		h.writeJSONError(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
		return
	}

	record, ok := h.authorizeBrokerCredential(r, w, true, nil)
	if !ok {
		_, _, _ = h.catalogUnauthLimiter.CheckAndIncrement(ipKey)
		return
	}
	if record.Purpose != model.PurposeModel {
		_, _, _ = h.catalogUnauthLimiter.CheckAndIncrement(ipKey)
		h.writeJSONError(w, http.StatusForbidden, "model catalog requires a model credential")
		return
	}

	uidStr := ""
	if record.OwnerUID != nil {
		uidStr = *record.OwnerUID
	}
	ownerKeyJSON, _ := json.Marshal([]string{record.GatewayID, uidStr})
	allowed, _, retryAfter := h.catalogAuthLimiter.CheckAndIncrement(string(ownerKeyJSON))
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		h.writeJSONError(w, http.StatusTooManyRequests, "model catalog rate limit exceeded")
		return
	}

	var configured bool
	if record.Provider == model.ProviderVertex {
		configured = h.providerConfigured(model.ProviderVertex)
	} else {
		key, _ := h.resolveProviderKey(r.Context(), *record, true)
		configured = key != nil
	}

	if _, ok := h.authorizeBrokerCredential(r, w, true, nil); !ok {
		return
	}
	if !configured {
		h.writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("%s upstream is not configured", record.Provider))
		return
	}

	type catalogRoute struct {
		Method string `json:"method"`
		Path   string `json:"path"`
	}
	routeSet := allowedEndpointsByProvider[record.Provider]
	routes := make([]catalogRoute, 0, len(routeSet))
	for _, route := range routeSet {
		parts := strings.SplitN(route, " ", 2)
		if len(parts) == 2 {
			routes = append(routes, catalogRoute{Method: parts[0], Path: parts[1]})
		}
	}
	var agentID any
	if record.Trace != nil && record.Trace.AgentID != nil {
		agentID = *record.Trace.AgentID
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"schemaVersion":                1,
		"provider":                     string(record.Provider),
		"purpose":                      string(record.Purpose),
		"agentId":                      agentID,
		"providerCredentialConfigured": true,
		"admission":                    "request-time",
		"routes":                       routes,
		"models":                       ModelCatalogForProvider(string(record.Provider)),
	})
}

func (h *BrokerHandler) handleV1Proxy(w http.ResponseWriter, r *http.Request) {
	ipKey := clientIPKey(r)
	if allowed, _, retry := h.v1RateLimiter.CheckAndIncrement(ipKey); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		h.writeJSONError(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
		return
	}

	pathname := r.URL.Path
	if !isAllowedEndpoint(r.Method, pathname) {
		h.refuseEndpoint(w, r, nil)
		return
	}

	tok := extractBrokerAuthToken(r)
	preAuthKey := "ip:" + ipKey
	if r.Method == http.MethodPost {
		nowMs := h.now()
		if tok != "" && h.deps.Store.HasValidCachedToken(tok, nowMs) {
			preAuthKey = "tok:" + pgstore.HashBrokerToken(tok)
		} else if retry, limited := h.invalidAuthBucket.RetryAfterSeconds(preAuthKey, nowMs); limited {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			h.writeJSONError(w, http.StatusTooManyRequests, "too many invalid broker authentication attempts")
			return
		}
		if ok, retry := h.ipRequestBucket.Take(preAuthKey, nowMs); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			h.writeJSONError(w, http.StatusTooManyRequests, "model broker pre-auth rate limit exceeded")
			return
		}
		if tok == "" {
			h.invalidAuthBucket.Take(preAuthKey, nowMs)
			h.writeJSONError(w, http.StatusUnauthorized, "invalid broker token")
			return
		}
	}

	var rawBody []byte
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		r.Body = http.MaxBytesReader(w, r.Body, h.bodyLimitBytes)
		var err error
		rawBody, err = io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				h.writeJSONError(w, http.StatusRequestEntityTooLarge, "request entity too large")
				return
			}
			h.writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
	}

	recordPtr, ok := h.authorizeBrokerCredential(r, w, false, func() {
		h.invalidAuthBucket.Take(preAuthKey, h.now())
	})
	if !ok {
		return
	}
	record := *recordPtr

	if !isProviderAllowedEndpoint(record, r.Method, pathname) {
		h.refuseEndpoint(w, r, &record)
		return
	}

	meta := readRequestMetadata(rawBody)
	if r.Method == http.MethodPost && pathname == chatCompletionsPath {
		if errMsg, ok := validateChatCompletionsCompletionsCount(rawBody); !ok {
			h.writeJSONError(w, http.StatusBadRequest, errMsg)
			return
		}
	}
	if record.Provider == model.ProviderMeta {
		if meta.Model != "muse-ember-1.0" {
			h.writeJSONError(w, http.StatusBadRequest, "unsupported Meta model")
			return
		}
		var parsed map[string]any
		if err := json.Unmarshal(rawBody, &parsed); err != nil {
			h.writeJSONError(w, http.StatusBadRequest, "invalid Meta request JSON")
			return
		}
		if parsed["previous_response_id"] != nil || parsed["conversation"] != nil || parsed["background"] == true {
			h.writeJSONError(w, http.StatusBadRequest, "Meta broker requires stateless Responses requests")
			return
		}
	}
	if record.Purpose == model.PurposeEmbeddings && meta.Model != platformOpenAIEmbeddingModel {
		h.writeJSONError(w, http.StatusBadRequest, "unsupported embedding model")
		return
	}

	providerKey, refusal := h.resolveProviderKey(r.Context(), record, false)
	if providerKey == nil {
		if h.deps.Log != nil {
			h.deps.Log("llm-broker provider refused", map[string]any{
				"gatewayId":    record.GatewayID,
				"ownerUid":     record.OwnerUID,
				"provider":     string(record.Provider),
				"path":         pathname,
				"requestModel": nullOrString(meta.Model),
				"status":       503,
				"reason":       refusal,
			})
		}
		h.writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("%s upstream is not configured", record.Provider))
		return
	}

	grant, ok := h.resolveGrantForRequest(r.Context(), record, h.now(), w, *providerKey)
	if !ok {
		return
	}
	rail, err := h.deps.Rails.Rail(grant.Rail)
	if err != nil {
		h.reportError(err)
		h.writeJSONError(w, http.StatusServiceUnavailable, "model broker rail unavailable")
		return
	}

	ownerKey := model.WindowOwnerKey(record.GatewayID, record.OwnerUID)
	projectedChargeUsd, requestedChargeUsd := 0.0, 0.0
	if r.Method == http.MethodPost && pathname != "/v1/messages/count_tokens" {
		reservation := EstimateRequestReservationInput{
			Provider:        record.Provider,
			Model:           meta.Model,
			BodyBytes:       meta.BodyBytes,
			MaxOutputTokens: meta.MaxOutputTokens,
			CacheWriteTTL:   meta.CacheWriteTTL,
			Purpose:         record.Purpose,
		}
		requestedChargeUsd = EstimateRequestReservationUsd(reservation)
		if meta.MaxOutputTokens != nil {
			// Clients send the model's own maximum by default. Admit on a
			// bounded share of it, then lower the forwarded limit to the
			// remaining budget.
			reservation.MaxOutputTokens = new(min(*meta.MaxOutputTokens, maxReservedOutputTokens))
		}
		projectedChargeUsd = EstimateRequestReservationUsd(reservation)
	}
	balanceMultiplier := 1.0
	if record.Purpose != model.PurposeEmbeddings && providerKey.Source != KeySourceOwnerModelCredential {
		if mult, merr := grantPriceMultiplier(grant); merr == nil && mult > 1 {
			balanceMultiplier = mult
		}
	}

	var admissionGate GateDecision
	var reservation *InFlightSpendReservation
	var injectedMaxOutputTokens *int64
	defer func() {
		reservation.Release()
	}()

	_ = h.reservations.RunSerialized(ownerKey, func() error {
		wrappedUsage := h.reservations.WrapUsageStoreWithBalance(h.deps.UsageStore, projectedChargeUsd, projectedChargeUsd*balanceMultiplier)
		gate := h.preflightGate(r.Context(), r.Method, pathname, record, grant, rail, providerKey.Source, wrappedUsage, projectedChargeUsd)
		admissionGate = gate
		if !gate.Allowed {
			return nil
		}
		effProjectedUsd := requestedChargeUsd
		capTokens, capProj, capped, err := h.computeAffordableMaxTokens(r.Context(), r.Method, pathname, meta, record, *providerKey, grant, rail, gate, ownerKey)
		if err != nil {
			h.reportError(err)
			admissionGate = balanceGateUnavailable().Decision
			return nil
		}
		if capped {
			if capTokens < 1 || (meta.MaxOutputTokens != nil && float64(capTokens) <= meta.ThinkingBudgetTokens) {
				admissionGate = deniedNoBalancePath().Decision
				return nil
			}
			injectedMaxOutputTokens = &capTokens
			effProjectedUsd = capProj
		}
		leaseID, nextGate, allowed := h.acquireSpendLease(r.Context(), ownerKey, record, *providerKey, grant, rail, gate, effProjectedUsd, wrappedUsage)
		admissionGate = nextGate
		if !allowed {
			return nil
		}
		reservation = reservationForAllowedRequest(h.reservations, ownerKey, record, *providerKey, grant, rail, admissionGate, effProjectedUsd)
		if leaseID != "" {
			if reservation != nil {
				reservation.attachLease(h.spendLeaseStore, leaseID, h.reportError)
			} else {
				relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := h.spendLeaseStore.Release(relCtx, leaseID); err != nil {
					h.reportError(err)
				}
				cancel()
			}
		}
		return nil
	})

	if !admissionGate.Allowed {
		if admissionGate.BudgetInterruption != nil && record.OwnerUID != nil && h.deps.OnBudgetInterruption != nil {
			if err := h.deps.OnBudgetInterruption(*record.OwnerUID, *admissionGate.BudgetInterruption); err != nil {
				h.reportError(err)
			}
		}
		h.sendGateDenied(w, record, *providerKey, grant, rail, meta.Model, pathname, admissionGate)
		return
	}

	h.logAndForwardAllowed(w, r, rawBody, meta, record, *providerKey, grant, rail, admissionGate, injectedMaxOutputTokens)
}

func (h *BrokerHandler) resolveGrantForRequest(ctx context.Context, record model.ModelBrokerTokenRecord, nowMs int64, w http.ResponseWriter, providerKey ProviderKey) (model.OwnerModelBrokerGrant, bool) {
	if record.Purpose == model.PurposeEmbeddings || h.deps.GrantResolver == nil {
		return model.OwnerModelBrokerGrant{
			Limits: record.Limits,
			Policy: record.Policy,
			Rail:   h.deps.Rails.DefaultRailID,
		}, true
	}
	reqStored := h.deps.RequireOwnerGrants && record.Purpose == model.PurposeModel && record.OwnerUID != nil && providerKey.Source == KeySourcePlatform
	grant, err := h.deps.GrantResolver.Resolve(ctx, GrantResolverInput{
		GatewayID:          record.GatewayID,
		OwnerUID:           record.OwnerUID,
		RequireStoredGrant: reqStored,
		NowMs:              nowMs,
	})
	if err != nil {
		var missing *model.MissingOwnerModelBrokerGrantError
		if errors.As(err, &missing) {
			if h.deps.Log != nil {
				h.deps.Log("llm-broker owner grant missing", map[string]any{
					"ownerUid":  record.OwnerUID,
					"gatewayId": record.GatewayID,
					"provider":  string(record.Provider),
				})
			}
			h.writeJSONError(w, http.StatusForbidden, err.Error())
			return model.OwnerModelBrokerGrant{}, false
		}
		h.reportRequestError(ctx, err)
		h.writeJSONError(w, http.StatusServiceUnavailable, "model broker grant resolution failed")
		return model.OwnerModelBrokerGrant{}, false
	}
	return grant, true
}

func requiresPreflightGate(method, pathname string, record model.ModelBrokerTokenRecord, grant model.OwnerModelBrokerGrant, rail ModelBrokerRail, source string) bool {
	if source == KeySourceOwnerModelCredential {
		return false
	}
	if strings.ToUpper(method) == http.MethodGet && pathname == "/v1/models" {
		return false
	}
	return rail.RequiresGate(grant, record.OwnerUID) ||
		grant.Limits.SpendWindowUsd != nil ||
		grant.Limits.SpendWeekUsd != nil ||
		grant.Limits.RequestsPerMinute != nil
}

func (h *BrokerHandler) preflightGate(ctx context.Context, method, pathname string, record model.ModelBrokerTokenRecord, grant model.OwnerModelBrokerGrant, rail ModelBrokerRail, source string, usageStore UsageStore, projectedChargeUsd float64) GateDecision {
	if !requiresPreflightGate(method, pathname, record, grant, rail, source) {
		return GateDecision{Allowed: true}
	}
	if held, err := h.meteringHolds.release(ctx, model.WindowOwnerKey(record.GatewayID, record.OwnerUID), h.deps.UsageStore, h.reportError); held {
		h.reportError(err)
		return GateDecision{Allowed: false, Status: 503, Error: "model broker metering unavailable"}
	}
	gateCtx := RailGateContext{
		Ctx:                ctx,
		Grant:              grant,
		GatewayID:          record.GatewayID,
		OwnerUID:           record.OwnerUID,
		UsageStore:         usageStore,
		Now:                h.now,
		ProjectedChargeUsd: projectedChargeUsd,
	}
	budgets := SpendBudgets{
		SpendWindowUsd: grant.Limits.SpendWindowUsd,
		SpendWeekUsd:   grant.Limits.SpendWeekUsd,
	}
	outcome, err := rail.Gate(gateCtx, budgets)
	if err != nil {
		h.reportRequestError(ctx, err)
		return GateDecision{Allowed: false, Status: 503, Error: "model broker limit check failed"}
	}
	if outcome == nil {
		if budgets.SpendWindowUsd != nil || budgets.SpendWeekUsd != nil {
			degrade, winCost, wkCost, denied, err := SpendWindowGate(gateCtx, budgets.SpendWindowUsd, budgets.SpendWeekUsd, projectedChargeUsd)
			if err != nil {
				h.reportRequestError(ctx, err)
				return GateDecision{Allowed: false, Status: 503, Error: "model broker limit check failed"}
			}
			if denied != nil {
				return *denied
			}
			if degrade && !grant.Policy.HouseFallback {
				exhaustedOutcome, err := rail.BudgetExhausted(gateCtx)
				if err != nil {
					h.reportRequestError(ctx, err)
					return GateDecision{Allowed: false, Status: 503, Error: "model broker limit check failed"}
				}
				outcome = &exhaustedOutcome
			} else {
				var reason *string
				if degrade {
					reason = strPtr("budget")
				}
				outcome = &DegradeOutcome{
					Degrade:       degrade,
					DegradeReason: reason,
					WindowCostUsd: winCost,
					WeekCostUsd:   wkCost,
				}
			}
		} else {
			outcome = &DegradeOutcome{}
		}
	}
	if outcome.Denied {
		return outcome.Decision
	}
	if grant.Limits.RequestsPerMinute != nil {
		if usageStore == nil {
			return GateDecision{Allowed: false, Status: 503, Error: "model broker rate gate unavailable"}
		}
		scope := ""
		if record.Purpose == model.PurposeEmbeddings {
			scope = "embedding"
		}
		rate, err := usageStore.ReserveRateWindow(ctx, record.GatewayID, record.OwnerUID, scope, h.now())
		if err != nil {
			h.reportRequestError(ctx, err)
			return GateDecision{Allowed: false, Status: 503, Error: "model broker limit check failed"}
		}
		if float64(rate.RequestCount) > *grant.Limits.RequestsPerMinute {
			return GateDecision{
				Allowed:           false,
				Status:            429,
				Error:             "model broker rate limit exceeded",
				RetryAfterSeconds: 60,
			}
		}
	}
	return GateDecision{
		Allowed:         true,
		Degrade:         outcome.Degrade,
		DegradeReason:   outcome.DegradeReason,
		HouseModelDial:  outcome.HouseModelDial,
		Decision:        outcome.DecisionName,
		WindowCostUsd:   outcome.WindowCostUsd,
		WeekCostUsd:     outcome.WeekCostUsd,
		BalanceUsd:      outcome.BalanceUsd,
		BudgetFunded:    outcome.BudgetFunded,
		BudgetChargeUsd: outcome.BudgetChargeUsd,
	}
}

func (h *BrokerHandler) spendLeaseTTL() time.Duration {
	ttl := time.Duration(h.upstreamHeaderTimeoutMs)*time.Millisecond + time.Minute
	if ttl < defaultSpendLeaseTTL {
		return defaultSpendLeaseTTL
	}
	return ttl
}

func (h *BrokerHandler) acquireSpendLease(
	ctx context.Context,
	ownerKey string,
	record model.ModelBrokerTokenRecord,
	providerKey ProviderKey,
	grant model.OwnerModelBrokerGrant,
	rail ModelBrokerRail,
	gate GateDecision,
	effProjectedUsd float64,
	wrappedUsage UsageStore,
) (string, GateDecision, bool) {
	if h.spendLeaseStore == nil || h.deps.UsageStore == nil || effProjectedUsd <= 0 || record.Purpose == model.PurposeEmbeddings || providerKey.Source == KeySourceOwnerModelCredential {
		return "", gate, true
	}
	meter, err := rail.Meter(RailMeterInput{Grant: grant, Gate: gate, OwnerUID: record.OwnerUID})
	if err != nil {
		return "", gate, true
	}
	reserve := func(key string, amount float64, remaining func(UsageStore) (float64, error)) (string, bool, error) {
		return h.spendLeaseStore.Reserve(ctx, key, amount, func(ledger pgstore.UsageLedger) (float64, error) {
			if ledger == nil {
				return remaining(h.deps.UsageStore)
			}
			return remaining(NewLedgerUsageStore(ledger, h.now))
		}, h.spendLeaseTTL())
	}
	switch {
	case meter.Charge.BalanceDebit != nil:
		ref := *meter.Charge.BalanceDebit
		leaseID, ok, err := reserve("balance:"+balanceHoldKey(ref), effProjectedUsd*meter.Charge.PriceMultiplier, func(usage UsageStore) (float64, error) {
			bal, err := usage.ReadBalance(ctx, ref)
			return math.Max(0, bal), err
		})
		if err != nil {
			h.reportRequestError(ctx, err)
			return "", balanceGateUnavailable().Decision, false
		}
		if !ok {
			return "", deniedNoBalancePath().Decision, false
		}
		return leaseID, gate, true
	case gate.BudgetFunded && grant.FundedBudget != nil:
		var nowMs int64
		var nextIncrease *int64
		var charge float64
		leaseID, ok, err := reserve("funded:"+grant.FundedBudget.LedgerKey, effProjectedUsd, func(usage UsageStore) (float64, error) {
			ledger, err := usage.ReadFundedBudgetLedger(ctx, *grant.FundedBudget)
			if err != nil {
				return 0, err
			}
			if ledger == nil {
				return 0, pgstore.ErrFundedLedgerMismatch
			}
			nowMs = h.now()
			capUsd, next := grant.FundedBudget.Cap(nowMs, ledger.ResetFloorUsd)
			nextIncrease, charge = next, ledger.ChargeUsd
			return math.Max(0, capUsd-charge), nil
		})
		if err != nil {
			h.reportRequestError(ctx, err)
			return "", GateDecision{Allowed: false, Status: 503, Error: "funded budget gate unavailable"}, false
		}
		if !ok {
			interruption := model.InterruptionExhausted
			errMsg := "funded budget exhausted — add prepaid balance to continue"
			retryAfter := 0
			if nextIncrease != nil && charge < grant.FundedBudget.HardCapUsd {
				interruption = model.InterruptionAwaitingIncrease
				errMsg = "funded budget cap reached — unlocks again soon, or add prepaid balance to continue"
				retryAfter = int(math.Max(1, math.Ceil(float64(*nextIncrease-nowMs)/1000.0)))
			}
			return "", GateDecision{
				Allowed:            false,
				Status:             402,
				Error:              errMsg,
				RetryAfterSeconds:  retryAfter,
				BudgetInterruption: &interruption,
				BudgetChargeUsd:    &charge,
			}, false
		}
		return leaseID, gate, true
	case !gate.BudgetFunded && meter.CountsTowardSpendWindow && (grant.Limits.SpendWindowUsd != nil || grant.Limits.SpendWeekUsd != nil):
		var nowMs int64
		weekRem := math.Inf(1)
		leaseID, ok, err := reserve("spend:"+ownerKey, effProjectedUsd, func(usage UsageStore) (float64, error) {
			nowMs = h.now()
			rem := math.Inf(1)
			if grant.Limits.SpendWindowUsd != nil {
				snap, err := usage.ReadWindowUsage(ctx, record.GatewayID, record.OwnerUID, nowMs)
				if err != nil {
					return 0, err
				}
				rem = math.Max(0, *grant.Limits.SpendWindowUsd-snap.ChargeUsd)
			}
			if grant.Limits.SpendWeekUsd != nil {
				snap, err := usage.ReadWeekUsage(ctx, record.GatewayID, record.OwnerUID, nowMs)
				if err != nil {
					return 0, err
				}
				weekRem = math.Max(0, *grant.Limits.SpendWeekUsd-snap.ChargeUsd)
			}
			return math.Min(rem, weekRem), nil
		})
		if err != nil {
			h.reportRequestError(ctx, err)
			return "", GateDecision{Allowed: false, Status: 503, Error: "model broker spend gate unavailable"}, false
		}
		if ok {
			return leaseID, gate, true
		}
		if servedOnHouseOnly(gate) {
			refillAtMs := model.UsageWindowStartMs(nowMs) + model.ModelBrokerUsageWindowMs
			if grant.Limits.SpendWeekUsd != nil && weekRem < effProjectedUsd {
				refillAtMs = model.WeekWindowStartMs(nowMs) + model.ModelBrokerWeekWindowMs
			}
			retryAfter := int(math.Max(1, math.Ceil(float64(refillAtMs-nowMs)/1000.0)))
			return "", GateDecision{
				Allowed:           false,
				Status:            429,
				Error:             "house-model spend allowance exhausted — resumes at the next refill",
				RetryAfterSeconds: retryAfter,
			}, false
		}
		if grant.Policy.HouseFallback && !gate.Degrade {
			degraded := gate
			degraded.Degrade = true
			degraded.DegradeReason = strPtr("budget")
			return "", degraded, true
		}
		exhausted, err := rail.BudgetExhausted(RailGateContext{
			Ctx:                ctx,
			Grant:              grant,
			GatewayID:          record.GatewayID,
			OwnerUID:           record.OwnerUID,
			UsageStore:         wrappedUsage,
			Now:                h.now,
			ProjectedChargeUsd: effProjectedUsd,
		})
		if err != nil {
			h.reportRequestError(ctx, err)
			return "", GateDecision{Allowed: false, Status: 503, Error: "model broker limit check failed"}, false
		}
		if exhausted.Denied {
			return "", exhausted.Decision, false
		}
		if exhausted.BalanceUsd != nil {
			nextGate := gate
			nextGate.BalanceUsd = exhausted.BalanceUsd
			return h.acquireSpendLease(ctx, ownerKey, record, providerKey, grant, rail, nextGate, effProjectedUsd, wrappedUsage)
		}
		return "", gate, true
	}
	return "", gate, true
}

func reservationForAllowedRequest(
	reservations *InFlightSpendReservationTracker,
	ownerKey string,
	record model.ModelBrokerTokenRecord,
	providerKey ProviderKey,
	grant model.OwnerModelBrokerGrant,
	rail ModelBrokerRail,
	gate GateDecision,
	projectedChargeUsd float64,
) *InFlightSpendReservation {
	if projectedChargeUsd <= 0 || record.Purpose == model.PurposeEmbeddings || providerKey.Source == KeySourceOwnerModelCredential {
		return nil
	}
	meter, err := rail.Meter(RailMeterInput{Grant: grant, Gate: gate, OwnerUID: record.OwnerUID})
	if err != nil {
		return nil
	}
	if meter.Charge.BalanceDebit != nil {
		return reservations.Reserve(ownerKey, projectedChargeUsd*meter.Charge.PriceMultiplier, "", meter.Charge.BalanceDebit)
	}
	if gate.BudgetFunded && grant.FundedBudget != nil {
		return reservations.Reserve(ownerKey, projectedChargeUsd, grant.FundedBudget.LedgerKey, nil)
	}
	if !gate.BudgetFunded && meter.CountsTowardSpendWindow && (grant.Limits.SpendWindowUsd != nil || grant.Limits.SpendWeekUsd != nil) {
		return reservations.Reserve(ownerKey, projectedChargeUsd, "", nil)
	}
	return nil
}

func (h *BrokerHandler) logGate(record model.ModelBrokerTokenRecord, providerKey ProviderKey, grant model.OwnerModelBrokerGrant, rail ModelBrokerRail, requestModel string, pathname string, decision string, served *GateDecision, extra map[string]any) {
	if h.deps.Log == nil {
		return
	}
	fields := map[string]any{
		"decision":          decision,
		"gatewayId":         record.GatewayID,
		"ownerUid":          record.OwnerUID,
		"provider":          string(record.Provider),
		"purpose":           string(record.Purpose),
		"path":              pathname,
		"keySource":         providerKey.Source,
		"spendWindowUsd":    grant.Limits.SpendWindowUsd,
		"spendWeekUsd":      grant.Limits.SpendWeekUsd,
		"requestsPerMinute": grant.Limits.RequestsPerMinute,
		"rail":              grant.Rail,
		"requestModel":      nullOrString(requestModel),
	}
	for k, v := range rail.LogFields(grant, served) {
		fields[k] = v
	}
	for k, v := range extra {
		fields[k] = v
	}
	h.deps.Log("llm-broker gate", fields)
}

func (h *BrokerHandler) sendGateDenied(w http.ResponseWriter, record model.ModelBrokerTokenRecord, providerKey ProviderKey, grant model.OwnerModelBrokerGrant, rail ModelBrokerRail, requestModel string, pathname string, gate GateDecision) {
	if gate.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(gate.RetryAfterSeconds))
	}
	decision := "gate_unavailable"
	if gate.BudgetInterruption != nil {
		if *gate.BudgetInterruption == model.InterruptionAwaitingIncrease {
			decision = "denied_waiting"
		} else {
			decision = "denied_exhausted"
		}
	} else if gate.Status == 402 {
		decision = "denied_no_token_path"
	} else if gate.Status == 429 {
		decision = "rate_limited"
	}
	if h.metrics != nil {
		h.metrics.BudgetRejectionsTotal.Inc(map[string]string{"reason": decision})
	}
	var bi any
	if gate.BudgetInterruption != nil {
		bi = string(*gate.BudgetInterruption)
	}
	h.logGate(record, providerKey, grant, rail, requestModel, pathname, decision, nil, map[string]any{
		"status":             gate.Status,
		"error":              gate.Error,
		"budgetInterruption": bi,
		"budgetChargeUsd":    gate.BudgetChargeUsd,
	})
	h.writeJSONError(w, gate.Status, gate.Error)
}

type requestMetadata struct {
	Model                string
	CacheWriteTTL        model.AnthropicCacheWriteTTL
	MaxOutputTokens      *float64
	ThinkingBudgetTokens float64
	BodyBytes            int
}

func readRequestMetadata(body []byte) requestMetadata {
	meta := requestMetadata{
		CacheWriteTTL: model.CacheWrite5m,
		BodyBytes:     len(body),
	}
	if len(body) == 0 {
		return meta
	}
	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return meta
	}
	rec, ok := parsed.(map[string]any)
	if !ok || rec == nil {
		return meta
	}
	if m, ok := rec["model"].(string); ok {
		meta.Model = m
	}
	for _, field := range outputTokenLimitFields {
		if v, exists := rec[field]; exists {
			if f, ok := model.AsFiniteFloat64(v); ok && f > 0 {
				if meta.MaxOutputTokens == nil || f > *meta.MaxOutputTokens {
					val := f
					meta.MaxOutputTokens = &val
				}
			}
		}
	}
	if thinking, ok := rec["thinking"].(map[string]any); ok {
		meta.ThinkingBudgetTokens, _ = model.AsFiniteFloat64(thinking["budget_tokens"])
	}
	if containsOneHourCacheControl(parsed) {
		meta.CacheWriteTTL = model.CacheWrite1h
	}
	return meta
}

func containsOneHourCacheControl(v any) bool {
	switch cur := v.(type) {
	case map[string]any:
		if cc, ok := cur["cache_control"].(map[string]any); ok {
			if ttl, ok := cc["ttl"].(string); ok && ttl == "1h" {
				return true
			}
		}
		for _, child := range cur {
			if containsOneHourCacheControl(child) {
				return true
			}
		}
	case []any:
		for _, child := range cur {
			if containsOneHourCacheControl(child) {
				return true
			}
		}
	}
	return false
}

func (h *BrokerHandler) effectiveHouseModel(ctx context.Context, gate GateDecision, provider model.ModelBrokerProvider, pathname string) (string, *GateDecision) {
	houseModel := h.houseModels[provider]
	if provider == model.ProviderVertex && pathname == chatCompletionsPath {
		houseModel = h.vertexGeminiHouseModel
	}
	if !gate.Degrade || !gate.HouseModelDial {
		return houseModel, nil
	}
	var dial *ResolvedHouseModel
	if h.deps.ResolveHouseModel != nil {
		resolved, err := h.deps.ResolveHouseModel(ctx)
		if err != nil {
			h.reportRequestError(ctx, err)
		} else {
			dial = resolved
		}
	}
	if dial != nil && dial.Provider == string(provider) {
		if provider != model.ProviderVertex || vertexDialMatchesEndpoint(*dial, pathname) {
			return dial.UpstreamModelID, nil
		}
	}
	if !h.deps.RequireHouseModelProvider {
		return houseModel, nil
	}
	if dial == nil {
		return "", &GateDecision{Allowed: false, Status: 503, Error: "Allowance model temporarily unavailable"}
	}
	return "", &GateDecision{Allowed: false, Status: 402, Error: "Use the configured allowance model for this request"}
}

func vertexDialMatchesEndpoint(dial ResolvedHouseModel, pathname string) bool {
	entry := ModelCatalogEntryFor("vertex", dial.UpstreamModelID)
	api := "anthropic-messages"
	if entry != nil && entry.API != "" {
		api = entry.API
	}
	if pathname == chatCompletionsPath {
		return api == "openai-completions"
	}
	return api == "anthropic-messages"
}

func validateChatCompletionsCompletionsCount(body []byte) (string, bool) {
	if len(body) == 0 {
		return "", true
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil || parsed == nil {
		return "", true
	}
	rawN, exists := parsed["n"]
	if !exists || rawN == nil {
		return "", true
	}
	f, ok := model.AsFiniteFloat64(rawN)
	if !ok || f != math.Trunc(f) || f < 1 {
		return "chat completions n must be a positive integer", false
	}
	if f > 1 {
		return "chat completions n > 1 is not supported", false
	}
	return "", true
}

func maxOmittedOutputTokens(provider model.ModelBrokerProvider, modelID string) int64 {
	ceiling := int64(maxReservedOutputTokens)
	if entry := ModelCatalogEntryFor(string(provider), strings.TrimSpace(modelID)); entry != nil && entry.MaxOutputTokens != nil && *entry.MaxOutputTokens > 0 {
		if modelMax := int64(*entry.MaxOutputTokens); modelMax < ceiling {
			ceiling = modelMax
		}
	}
	return ceiling
}

// computeAffordableMaxTokens returns the output limit to forward when the
// remaining budget cannot cover the one requested, or when none was sent.
// Zero means the budget no longer covers any output.
func (h *BrokerHandler) computeAffordableMaxTokens(
	ctx context.Context,
	method string,
	pathname string,
	meta requestMetadata,
	record model.ModelBrokerTokenRecord,
	providerKey ProviderKey,
	grant model.OwnerModelBrokerGrant,
	rail ModelBrokerRail,
	gate GateDecision,
	ownerKey string,
) (int64, float64, bool, error) {
	requested := meta.MaxOutputTokens
	if method != http.MethodPost || (requested == nil && gate.Degrade) || (requested != nil && *requested <= maxReservedOutputTokens) || record.Purpose == model.PurposeEmbeddings || providerKey.Source == KeySourceOwnerModelCredential || h.deps.UsageStore == nil {
		return 0, 0, false, nil
	}
	if pathname != "/v1/messages" && pathname != chatCompletionsPath && pathname != "/v1/responses" {
		return 0, 0, false, nil
	}
	remainingCostUsd := 0.0
	if !gate.Degrade {
		remaining, bounded, err := h.remainingBudgetUsd(ctx, record, grant, rail, gate, ownerKey)
		if err != nil || !bounded {
			return 0, 0, false, err
		}
		remainingCostUsd = remaining
	}

	var vPrices *VertexModelPriceTable
	if h.deps.Vertex != nil {
		vPrices = &h.deps.Vertex.Prices
	}
	inCost, perOutTok, ok := EstimateOutputTokenCostBounds(record.Provider, meta.Model, meta.BodyBytes, meta.CacheWriteTTL, vPrices)
	if !ok || perOutTok <= 0 {
		return 0, 0, false, nil
	}
	affordable := math.Floor(math.Max(0, remainingCostUsd-inCost) / perOutTok)
	if requested == nil {
		if affordable < 1 {
			return 0, 0, false, nil
		}
		affordable = math.Min(affordable, float64(maxOmittedOutputTokens(record.Provider, meta.Model)))
	} else {
		if gate.Degrade {
			affordable = maxReservedOutputTokens
		}
		if affordable >= *requested {
			return 0, 0, false, nil
		}
	}
	proj := EstimateRequestReservationUsd(EstimateRequestReservationInput{
		Provider:        record.Provider,
		Model:           meta.Model,
		BodyBytes:       meta.BodyBytes,
		MaxOutputTokens: &affordable,
		CacheWriteTTL:   meta.CacheWriteTTL,
		Purpose:         record.Purpose,
	})
	return int64(affordable), proj, true, nil
}

func (h *BrokerHandler) distributedOrLocalHeldUsd(ctx context.Context, leaseKey string, localHeld float64) (float64, error) {
	if h.spendLeaseStore == nil {
		return localHeld, nil
	}
	distHeld, err := h.spendLeaseStore.ReservedUsd(ctx, leaseKey)
	if err != nil {
		return 0, err
	}
	return math.Max(localHeld, distHeld), nil
}

func (h *BrokerHandler) remainingBudgetUsd(
	ctx context.Context,
	record model.ModelBrokerTokenRecord,
	grant model.OwnerModelBrokerGrant,
	rail ModelBrokerRail,
	gate GateDecision,
	ownerKey string,
) (remainingUsd float64, bounded bool, err error) {
	meter, err := rail.Meter(RailMeterInput{Grant: grant, Gate: gate, OwnerUID: record.OwnerUID})
	if err != nil {
		return 0, false, err
	}
	switch {
	case meter.Charge.BalanceDebit != nil:
		bal, err := h.deps.UsageStore.ReadBalance(ctx, *meter.Charge.BalanceDebit)
		if err != nil {
			return 0, false, err
		}
		held, err := h.distributedOrLocalHeldUsd(ctx, "balance:"+balanceHoldKey(*meter.Charge.BalanceDebit), h.reservations.ReservedBalanceUsd(*meter.Charge.BalanceDebit))
		if err != nil {
			return 0, false, err
		}
		return math.Max(0, bal-held) / math.Max(1, meter.Charge.PriceMultiplier), true, nil
	case gate.BudgetFunded && grant.FundedBudget != nil:
		ledger, err := h.deps.UsageStore.ReadFundedBudgetLedger(ctx, *grant.FundedBudget)
		if err != nil {
			return 0, false, err
		}
		if ledger == nil {
			return 0, false, errors.New("funded budget ledger missing")
		}
		capUsd, _ := grant.FundedBudget.Cap(h.now(), ledger.ResetFloorUsd)
		held, err := h.distributedOrLocalHeldUsd(ctx, "funded:"+grant.FundedBudget.LedgerKey, h.reservations.ReservedFundedBudgetUsd(grant.FundedBudget.LedgerKey))
		if err != nil {
			return 0, false, err
		}
		return math.Max(0, capUsd-(ledger.ChargeUsd+held)), true, nil
	case !gate.BudgetFunded && meter.CountsTowardSpendWindow && (grant.Limits.SpendWindowUsd != nil || grant.Limits.SpendWeekUsd != nil):
		held, err := h.distributedOrLocalHeldUsd(ctx, "spend:"+ownerKey, h.reservations.ReservedSpendUsd(ownerKey))
		if err != nil {
			return 0, false, err
		}
		nowMs := h.now()
		rem := math.Inf(1)
		if grant.Limits.SpendWindowUsd != nil {
			snap, err := h.deps.UsageStore.ReadWindowUsage(ctx, record.GatewayID, record.OwnerUID, nowMs)
			if err != nil {
				return 0, false, err
			}
			rem = math.Min(rem, math.Max(0, *grant.Limits.SpendWindowUsd-(snap.ChargeUsd+held)))
		}
		if grant.Limits.SpendWeekUsd != nil {
			snap, err := h.deps.UsageStore.ReadWeekUsage(ctx, record.GatewayID, record.OwnerUID, nowMs)
			if err != nil {
				return 0, false, err
			}
			rem = math.Min(rem, math.Max(0, *grant.Limits.SpendWeekUsd-(snap.ChargeUsd+held)))
		}
		return rem, !math.IsInf(rem, 1), nil
	}
	return 0, false, nil
}

type requestBodyRewrite struct {
	Model              string
	OpenRouterUsage    bool
	StreamUsageOptions bool
	MaxTokens          *int64
	MaxOutputTokens    *int64
	OutputTokenCeiling *int64
}

var outputTokenLimitFields = []string{"max_tokens", "max_output_tokens", "max_completion_tokens"}

func rewriteRequestBody(body []byte, rewrite requestBodyRewrite) []byte {
	if len(body) == 0 || rewrite == (requestBodyRewrite{}) {
		return nil
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil || parsed == nil {
		return nil
	}
	changed := false
	if rewrite.Model != "" {
		encodedModel, err := json.Marshal(rewrite.Model)
		if err != nil {
			return nil
		}
		parsed["model"] = encodedModel
		changed = true
	}
	if rewrite.MaxTokens != nil {
		parsed["max_tokens"] = json.RawMessage(strconv.FormatInt(*rewrite.MaxTokens, 10))
		changed = true
	}
	if rewrite.MaxOutputTokens != nil {
		parsed["max_output_tokens"] = json.RawMessage(strconv.FormatInt(*rewrite.MaxOutputTokens, 10))
		changed = true
	}
	if rewrite.OutputTokenCeiling != nil {
		for _, field := range outputTokenLimitFields {
			var requested float64
			if json.Unmarshal(parsed[field], &requested) == nil && requested > float64(*rewrite.OutputTokenCeiling) {
				parsed[field] = json.RawMessage(strconv.FormatInt(*rewrite.OutputTokenCeiling, 10))
				changed = true
			}
		}
	}
	if rewrite.OpenRouterUsage {
		parsed["usage"] = json.RawMessage(`{"include":true}`)
		changed = true
	}
	if rewrite.StreamUsageOptions && requestsStream(parsed) {
		options, err := streamOptionsWithUsage(parsed["stream_options"])
		if err != nil {
			return nil
		}
		parsed["stream_options"] = options
		changed = true
	}
	if !changed {
		return nil
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return nil
	}
	return encoded
}

func requestsStream(parsed map[string]json.RawMessage) bool {
	var stream bool
	return json.Unmarshal(parsed["stream"], &stream) == nil && stream
}

func streamOptionsWithUsage(raw json.RawMessage) (json.RawMessage, error) {
	var options map[string]json.RawMessage
	if json.Unmarshal(raw, &options) != nil || options == nil {
		options = make(map[string]json.RawMessage, 1)
	}
	options["include_usage"] = json.RawMessage("true")
	return json.Marshal(options)
}

type upstreamCall struct {
	URL           string
	Headers       http.Header
	Body          []byte
	RequestModel  string
	VertexPricing *VertexModelPriceTable
	VertexModel   string
}

func (h *BrokerHandler) buildUpstreamCall(r *http.Request, record model.ModelBrokerTokenRecord, providerKey ProviderKey, effectiveBody []byte) (upstreamCall, error) {
	if record.Provider == model.ProviderVertex {
		if h.deps.Vertex == nil {
			return upstreamCall{}, errors.New("vertex upstream is not configured")
		}
		isChat := r.URL.Path == chatCompletionsPath
		var translated TranslatedVertexRequest
		var err error
		if isChat {
			translated, err = TranslateVertexChatCompletionsRequest(effectiveBody)
		} else {
			translated, err = TranslateVertexMessagesRequest(effectiveBody, r.Header.Get("anthropic-beta"))
		}
		if err != nil {
			return upstreamCall{}, err
		}
		if _, ok := h.deps.Vertex.Prices[translated.Model]; !ok {
			return upstreamCall{}, &VertexUnpricedModelError{Model: translated.Model}
		}
		targetURL := VertexUpstreamURL(h.deps.Vertex.VertexProviderConfig, translated.Model, translated.Stream)
		if isChat {
			targetURL = VertexOpenAIUpstreamURL(h.deps.Vertex.VertexProviderConfig)
		}
		hdr := make(http.Header)
		if acc := r.Header.Get("accept"); acc != "" {
			hdr.Set("accept", acc)
		}
		hdr.Set("content-type", "application/json")
		hdr.Set("authorization", "Bearer "+providerKey.APIKey)
		prices := h.deps.Vertex.Prices
		return upstreamCall{
			URL:           targetURL,
			Headers:       hdr,
			Body:          translated.Body,
			RequestModel:  translated.Model,
			VertexPricing: &prices,
			VertexModel:   translated.Model,
		}, nil
	}

	hdr := make(http.Header)
	for name, vals := range r.Header {
		lower := strings.ToLower(name)
		if _, ok := passthroughRequestHeaders[lower]; !ok {
			continue
		}
		hdr.Set(name, strings.Join(vals, ", "))
	}
	if record.Provider == model.ProviderAnthropic {
		hdr.Set("x-api-key", providerKey.APIKey)
	} else {
		hdr.Set("authorization", "Bearer "+providerKey.APIKey)
	}
	bodyToSend := effectiveBody
	if record.Provider == model.ProviderMeta {
		var input map[string]any
		if err := json.Unmarshal(effectiveBody, &input); err != nil {
			return upstreamCall{}, err
		}
		input["store"] = false
		input["reasoning"] = map[string]any{"effort": "max"}
		input["include"] = []string{"reasoning.encrypted_content"}
		encoded, err := json.Marshal(input)
		if err != nil {
			return upstreamCall{}, err
		}
		bodyToSend = encoded
	}
	targetURL := h.upstreamBaseURLs[record.Provider] + r.URL.Path
	if filteredQuery := filterUpstreamQuery(r.URL.RawQuery); filteredQuery != "" {
		targetURL += "?" + filteredQuery
	}
	return upstreamCall{
		URL:          targetURL,
		Headers:      hdr,
		Body:         bodyToSend,
		RequestModel: readRequestMetadata(effectiveBody).Model,
	}, nil
}

func filterUpstreamQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parsed, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ""
	}
	if vals, ok := parsed["alt"]; ok && len(vals) == 1 && vals[0] == "sse" {
		return "alt=sse"
	}
	return ""
}

type meteringContext struct {
	Method                  string
	Pathname                string
	Record                  model.ModelBrokerTokenRecord
	RequestID               string
	RequestModel            string
	RequestBodyBytes        int
	CacheWriteTTL           model.AnthropicCacheWriteTTL
	UsageStore              UsageStore
	ProviderKey             ProviderKey
	Degraded                bool
	Now                     func() int64
	OnMeteringError         func(error)
	CountsTowardSpendWindow bool
	Charge                  RailCharge
	FundedBudget            *model.FundedBudget
	VertexPricing           *VertexModelPriceTable
	VertexModel             string
	RailID                  string
	RailLogFields           map[string]any
	Log                     func(string, map[string]any)
	Warn                    func(string, map[string]any)
	Holds                   *meteringHolds
	OwnerKey                string
}

func (ctx *meteringContext) usageModel(reported string) string {
	if ctx.VertexModel != "" {
		return ctx.VertexModel
	}
	if reported != "" {
		return reported
	}
	if ctx.RequestModel != "" {
		return ctx.RequestModel
	}
	return "unknown"
}

func (ctx *meteringContext) estimatedUsage(reported MeteredUsage, receivedBytes int) MeteredUsage {
	estimate := SSEUsageCollector{
		Model:           reported.Model,
		MessageID:       reported.MessageID,
		ReportedCostUsd: reported.ReportedCostUsd,
		ReceivedBytes:   receivedBytes,
	}
	return estimate.ToMeteredUsage(true, ctx.RequestBodyBytes)
}

func (ctx *meteringContext) warnUsageMissing(reportedModel string) {
	if ctx.Warn == nil {
		return
	}
	ctx.Warn("llm-broker usage missing from provider response", map[string]any{
		"requestId": ctx.RequestID,
		"gatewayId": ctx.Record.GatewayID,
		"ownerUid":  ctx.Record.OwnerUID,
		"provider":  string(ctx.Record.Provider),
		"path":      ctx.Pathname,
		"model":     ctx.usageModel(reportedModel),
	})
}

type meteringHolds struct {
	mu         sync.Mutex
	pending    map[string][]ModelBrokerUsageRecordInput
	leaseStore SpendLeaseStore
	holdTTL    time.Duration
	onError    func(error)
}

func (m *meteringHolds) hold(ownerKey string, input ModelBrokerUsageRecordInput) {
	m.mu.Lock()
	m.pending[ownerKey] = append(m.pending[ownerKey], input)
	leaseStore := m.leaseStore
	holdTTL := m.holdTTL
	onError := m.onError
	m.mu.Unlock()
	if leaseStore != nil {
		holdCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := leaseStore.SetMeteringHold(holdCtx, ownerKey, holdTTL)
		cancel()
		if err != nil && onError != nil {
			onError(err)
		}
	}
}

func (m *meteringHolds) release(ctx context.Context, ownerKey string, store UsageStore, report func(error)) (bool, error) {
	m.mu.Lock()
	inputs := slices.Clone(m.pending[ownerKey])
	leaseStore := m.leaseStore
	onError := m.onError
	m.mu.Unlock()
	if len(inputs) == 0 {
		if leaseStore != nil {
			held, err := leaseStore.HasMeteringHold(ctx, ownerKey)
			if err != nil {
				return true, err
			}
			if held {
				return true, nil
			}
		}
		return false, nil
	}
	recorded := make(map[string]bool, len(inputs))
	var firstErr error
	for _, input := range inputs {
		if store == nil {
			firstErr = errors.New("model broker usage store unavailable")
			break
		}
		if err := recordUsageWithoutStaleFundedBudget(&input, report, func(in ModelBrokerUsageRecordInput) error {
			return store.RecordUsage(ctx, in)
		}); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		recorded[input.EventID] = true
	}
	m.mu.Lock()
	remaining := make([]ModelBrokerUsageRecordInput, 0, len(m.pending[ownerKey]))
	for _, input := range m.pending[ownerKey] {
		if !recorded[input.EventID] {
			remaining = append(remaining, input)
		}
	}
	cleared := len(remaining) == 0
	if cleared {
		delete(m.pending, ownerKey)
	} else {
		m.pending[ownerKey] = remaining
	}
	m.mu.Unlock()
	if cleared {
		if leaseStore != nil {
			clearCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := leaseStore.SetMeteringHold(clearCtx, ownerKey, 0)
			cancel()
			if err != nil && onError != nil {
				onError(err)
			}
		}
		return false, nil
	}
	return true, firstErr
}

var usageWriteRetryDelays = []time.Duration{100 * time.Millisecond, 500 * time.Millisecond}

func (ctx *meteringContext) writeUsage(input *ModelBrokerUsageRecordInput) error {
	recCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return recordUsageWithoutStaleFundedBudget(input, ctx.OnMeteringError, func(in ModelBrokerUsageRecordInput) error {
		return ctx.writeUsageWithRetry(recCtx, in)
	})
}

func recordUsageWithoutStaleFundedBudget(input *ModelBrokerUsageRecordInput, report func(error), write func(ModelBrokerUsageRecordInput) error) error {
	err := write(*input)
	if errors.Is(err, pgstore.ErrFundedLedgerMismatch) && input.FundedBudget != nil {
		report(err)
		input.FundedBudget = nil
		err = write(*input)
	}
	return err
}

func (ctx *meteringContext) writeUsageWithRetry(recCtx context.Context, input ModelBrokerUsageRecordInput) error {
	for attempt := 0; ; attempt++ {
		err := ctx.UsageStore.RecordUsage(recCtx, input)
		if err == nil || errors.Is(err, pgstore.ErrFundedLedgerMismatch) || attempt == len(usageWriteRetryDelays) {
			return err
		}
		ctx.OnMeteringError(err)
		select {
		case <-time.After(usageWriteRetryDelays[attempt]):
		case <-recCtx.Done():
			return err
		}
	}
}

func (ctx *meteringContext) usageNotRecorded(input ModelBrokerUsageRecordInput, err error) {
	ctx.OnMeteringError(&UsageNotRecordedError{Input: input, Err: err})
	if ctx.Holds != nil {
		ctx.Holds.hold(ctx.OwnerKey, input)
	}
}

func shouldMeter(provider model.ModelBrokerProvider, method, pathname string, statusCode int) bool {
	if strings.ToUpper(method) != http.MethodPost || statusCode < 200 || statusCode >= 300 {
		return false
	}
	switch provider {
	case model.ProviderAnthropic:
		return pathname == "/v1/messages"
	case model.ProviderVertex:
		return pathname == "/v1/messages" || pathname == chatCompletionsPath
	case model.ProviderOpenAI:
		return pathname == chatCompletionsPath || pathname == "/v1/embeddings" || pathname == "/v1/responses"
	case model.ProviderMeta:
		return pathname == "/v1/responses"
	default:
		return pathname == chatCompletionsPath
	}
}

func (h *BrokerHandler) logAndForwardAllowed(
	w http.ResponseWriter,
	r *http.Request,
	rawBody []byte,
	meta requestMetadata,
	record model.ModelBrokerTokenRecord,
	providerKey ProviderKey,
	grant model.OwnerModelBrokerGrant,
	rail ModelBrokerRail,
	gate GateDecision,
	injectedMaxOutputTokens *int64,
) {
	if record.Provider == model.ProviderVertex && r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		if h.deps.Vertex == nil {
			h.writeJSONError(w, http.StatusServiceUnavailable, "vertex upstream is not configured")
			return
		}
		h.writeJSON(w, http.StatusOK, VertexModelsList(h.deps.Vertex.Prices))
		return
	}

	houseModel, denied := h.effectiveHouseModel(r.Context(), gate, record.Provider, r.URL.Path)
	if denied != nil {
		h.sendGateDenied(w, record, providerKey, grant, rail, meta.Model, r.URL.Path, *denied)
		return
	}

	if r.Method == http.MethodPost {
		decisionName := "forward"
		if gate.Decision != nil {
			decisionName = *gate.Decision
		} else if gate.Degrade {
			reason := "budget"
			if gate.DegradeReason != nil {
				reason = *gate.DegradeReason
			}
			decisionName = "degrade_" + reason
		}
		effModel := meta.Model
		if gate.Degrade {
			effModel = houseModel
		}
		h.logGate(record, providerKey, grant, rail, meta.Model, r.URL.Path, decisionName, &gate, map[string]any{
			"effectiveModel":  nullOrString(effModel),
			"windowCostUsd":   gate.WindowCostUsd,
			"weekCostUsd":     gate.WeekCostUsd,
			"balanceUsd":      gate.BalanceUsd,
			"budgetChargeUsd": gate.BudgetChargeUsd,
		})
	}

	meter, err := rail.Meter(RailMeterInput{Grant: grant, Gate: gate, OwnerUID: record.OwnerUID})
	if err != nil {
		h.reportError(err)
		h.writeJSONError(w, http.StatusServiceUnavailable, "model broker rail meter unavailable")
		return
	}

	bodyRewrite := requestBodyRewrite{}
	if gate.Degrade && r.URL.Path != "/v1/embeddings" {
		bodyRewrite.Model = houseModel
	}
	if injectedMaxOutputTokens != nil {
		if meta.MaxOutputTokens != nil {
			bodyRewrite.OutputTokenCeiling = injectedMaxOutputTokens
		} else if r.URL.Path == "/v1/responses" {
			bodyRewrite.MaxOutputTokens = injectedMaxOutputTokens
		} else {
			bodyRewrite.MaxTokens = injectedMaxOutputTokens
		}
	}
	if r.Method == http.MethodPost && r.URL.Path == chatCompletionsPath {
		bodyRewrite.OpenRouterUsage = record.Provider == model.ProviderOpenRouter
		bodyRewrite.StreamUsageOptions = record.Provider == model.ProviderOpenAI
	}
	effectiveBody := rawBody
	if rewritten := rewriteRequestBody(rawBody, bodyRewrite); rewritten != nil {
		effectiveBody = rewritten
	}

	call, err := h.buildUpstreamCall(r, record, providerKey, effectiveBody)
	if err != nil {
		var vrErr *VertexRequestError
		if errors.As(err, &vrErr) {
			h.writeJSONError(w, http.StatusBadRequest, vrErr.Message)
			return
		}
		var vuErr *VertexUnpricedModelError
		if errors.As(err, &vuErr) {
			h.reportError(err)
			h.writeJSONError(w, http.StatusServiceUnavailable, vuErr.Error())
			return
		}
		h.writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	effMeta := readRequestMetadata(effectiveBody)
	requestID := randomUUID()
	logFields := map[string]any{
		"gatewayId":    record.GatewayID,
		"ownerUid":     record.OwnerUID,
		"provider":     string(record.Provider),
		"path":         r.URL.Path,
		"requestId":    requestID,
		"requestModel": nullOrString(call.RequestModel),
	}
	if injectedMaxOutputTokens != nil {
		logFields["requestedMaxOutputTokens"] = meta.MaxOutputTokens
		logFields["maxOutputTokens"] = *injectedMaxOutputTokens
	}

	upstreamResp, err := h.fetchAndLogUpstream(r.Context(), r.Method, call.URL, call.Headers, call.Body, string(record.Provider), logFields)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		var timeoutErr *upstreamHeaderTimeoutError
		if errors.As(err, &timeoutErr) {
			h.metrics.UpstreamErrorsTotal.Inc(map[string]string{"provider": canonicalProviderLabel(string(record.Provider)), "reason": "timeout"})
			h.writeJSONError(w, http.StatusGatewayTimeout, timeoutErr.Error())
			return
		}
		h.metrics.UpstreamErrorsTotal.Inc(map[string]string{"provider": canonicalProviderLabel(string(record.Provider)), "reason": "transport"})
		h.writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "llm broker upstream failure",
			"message": string(scrubUpstreamAPIKeyBytes([]byte(err.Error()), providerKey.APIKey)),
		})
		return
	}
	defer upstreamResp.Body.Close()

	var metering *meteringContext
	if shouldMeter(record.Provider, r.Method, r.URL.Path, upstreamResp.StatusCode) {
		railMetered := record.Purpose != model.PurposeEmbeddings && providerKey.Source != KeySourceOwnerModelCredential
		charge := ChargeAtCost
		if railMetered {
			charge = meter.Charge
		}
		var fb *model.FundedBudget
		if gate.BudgetFunded && grant.FundedBudget != nil {
			fb = grant.FundedBudget
		}
		metering = &meteringContext{
			Method:                  r.Method,
			Pathname:                r.URL.Path,
			Record:                  record,
			RequestID:               requestID,
			RequestModel:            call.RequestModel,
			RequestBodyBytes:        effMeta.BodyBytes,
			CacheWriteTTL:           effMeta.CacheWriteTTL,
			UsageStore:              h.deps.UsageStore,
			ProviderKey:             providerKey,
			Degraded:                gate.Degrade,
			Now:                     h.now,
			OnMeteringError:         h.reportError,
			CountsTowardSpendWindow: railMetered && !gate.BudgetFunded && meter.CountsTowardSpendWindow,
			Charge:                  charge,
			FundedBudget:            fb,
			VertexPricing:           call.VertexPricing,
			VertexModel:             call.VertexModel,
			RailID:                  grant.Rail,
			RailLogFields:           rail.LogFields(grant, &gate),
			Log:                     h.deps.Log,
			Warn:                    h.deps.Warn,
			OwnerKey:                model.WindowOwnerKey(record.GatewayID, record.OwnerUID),
		}
		if requiresPreflightGate(r.Method, r.URL.Path, record, grant, rail, providerKey.Source) {
			metering.Holds = h.meteringHolds
		}
	}

	ct := strings.ToLower(upstreamResp.Header.Get("content-type"))
	if upstreamResp.StatusCode >= 200 && upstreamResp.StatusCode < 300 && strings.Contains(ct, "text/event-stream") {
		h.writeStreamingUpstreamResponse(r.Context(), w, upstreamResp, metering)
		return
	}
	h.writeBufferedUpstreamResponse(r.Context(), w, upstreamResp, metering, providerKey.APIKey)
}

func scrubUpstreamAPIKeyBytes(body []byte, apiKey string) []byte {
	trimmed := strings.TrimSpace(apiKey)
	if len(trimmed) < 8 || len(body) == 0 {
		return body
	}
	out := bytes.ReplaceAll(body, []byte(trimmed), []byte("[REDACTED]"))
	if apiKey != trimmed && len(apiKey) >= 8 {
		out = bytes.ReplaceAll(out, []byte(apiKey), []byte("[REDACTED]"))
	}
	return out
}

func (h *BrokerHandler) fetchAndLogUpstream(
	clientCtx context.Context,
	method string,
	targetURL string,
	headers http.Header,
	body []byte,
	provider string,
	logFields map[string]any,
) (*http.Response, error) {
	startedAt := h.now()
	startedWall := time.Now()
	if h.deps.Log != nil {
		h.deps.Log("llm-broker upstream request", cloneFields(logFields))
	}

	reqCtx, cancelTimeout := context.WithCancelCause(clientCtx)
	timer := time.AfterFunc(time.Duration(h.upstreamHeaderTimeoutMs)*time.Millisecond, func() {
		cancelTimeout(&upstreamHeaderTimeoutError{})
	})
	var bodyReader io.Reader
	if method != http.MethodGet && method != http.MethodHead && len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	upReq, err := http.NewRequestWithContext(reqCtx, method, targetURL, bodyReader)
	if err != nil {
		timer.Stop()
		return nil, err
	}
	upReq.Header = headers.Clone()

	resp, err := h.httpClient.Do(upReq)
	timer.Stop()
	if err != nil {
		if cause := context.Cause(reqCtx); errors.Is(cause, &upstreamHeaderTimeoutError{}) {
			err = cause
		}
		if h.deps.Log != nil {
			failFields := cloneFields(logFields)
			failFields["durationMs"] = h.now() - startedAt
			var timeoutErr *upstreamHeaderTimeoutError
			if errors.As(err, &timeoutErr) {
				failFields["errorName"] = "UpstreamHeaderTimeoutError"
				failFields["timeoutMs"] = h.upstreamHeaderTimeoutMs
			} else {
				failFields["errorName"] = "UpstreamFetchError"
				if code := extractNetErrorCode(err); code != "" {
					failFields["errorCode"] = code
				}
			}
			h.deps.Log("llm-broker upstream failed", failFields)
		}
		return nil, err
	}
	if h.metrics != nil {
		h.metrics.UpstreamTTFBSeconds.Observe(map[string]string{
			"provider":     canonicalProviderLabel(provider),
			"status_class": statusClassLabel(resp.StatusCode),
		}, time.Since(startedWall).Seconds())
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			h.metrics.UpstreamErrorsTotal.Inc(map[string]string{
				"provider": canonicalProviderLabel(provider),
				"reason":   "http_" + statusClassLabel(resp.StatusCode),
			})
		}
	}
	if h.deps.Log != nil {
		msg := "llm-broker upstream headers"
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg = "llm-broker upstream failed"
		}
		hdrFields := cloneFields(logFields)
		hdrFields["upstreamStatus"] = resp.StatusCode
		hdrFields["durationMs"] = h.now() - startedAt
		h.deps.Log(msg, hdrFields)
	}
	return resp, nil
}

func extractNetErrorCode(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err.Error()
	}
	return ""
}

func copyUpstreamHeaders(upstream *http.Response, w http.ResponseWriter) {
	for name, vals := range upstream.Header {
		if _, forbidden := forbiddenResponseHeaders[strings.ToLower(name)]; forbidden {
			continue
		}
		for _, v := range vals {
			w.Header().Add(name, v)
		}
	}
}

func (h *BrokerHandler) writeBufferedUpstreamResponse(ctx context.Context, w http.ResponseWriter, upstream *http.Response, metering *meteringContext, upstreamAPIKey ...string) {
	bodyBytes, err := io.ReadAll(upstream.Body)
	if err != nil {
		if ctx.Err() == nil {
			copyUpstreamHeaders(upstream, w)
			w.WriteHeader(http.StatusBadGateway)
		}
		if metering != nil {
			recordUsage(metering, upstream.StatusCode, metering.estimatedUsage(MeteredUsage{}, len(bodyBytes)))
		}
		return
	}
	if (upstream.StatusCode < 200 || upstream.StatusCode >= 300) && len(upstreamAPIKey) > 0 {
		bodyBytes = scrubUpstreamAPIKeyBytes(bodyBytes, upstreamAPIKey[0])
	}
	copyUpstreamHeaders(upstream, w)
	w.WriteHeader(upstream.StatusCode)
	_, _ = w.Write(bodyBytes)

	if metering == nil {
		return
	}
	var metered MeteredUsage
	if strings.Contains(strings.ToLower(upstream.Header.Get("content-type")), "application/json") {
		var parsed usagePayload
		if err := json.Unmarshal(bodyBytes, &parsed); err == nil {
			extracted := UsageExtractorFor(metering.Record.Provider, metering.Pathname)(&parsed)
			if len(extracted.InvalidUsageFields) > 0 {
				metering.OnMeteringError(fmt.Errorf("%s usage contained invalid fields: %s",
					providerLabels[metering.Record.Provider],
					strings.Join(extracted.InvalidUsageFields, ","),
				))
			}
			metered = MeteredUsage{
				Usage:           extracted.Usage,
				Model:           extracted.Model,
				MessageID:       extracted.MessageID,
				ReportedCostUsd: extracted.ReportedCostUsd,
			}
		}
	}
	if metered.Usage == nil {
		metering.warnUsageMissing(metered.Model)
		metered = metering.estimatedUsage(metered, len(bodyBytes))
	}
	recordUsage(metering, upstream.StatusCode, metered)
}

func (h *BrokerHandler) writeStreamingUpstreamResponse(ctx context.Context, w http.ResponseWriter, upstream *http.Response, metering *meteringContext) {
	copyUpstreamHeaders(upstream, w)
	w.WriteHeader(upstream.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	var collector *SSEUsageCollector
	if metering != nil {
		collector = NewSSEUsageCollector(UsageExtractorFor(metering.Record.Provider, metering.Pathname))
	}

	buf := make([]byte, 32*1024)
	completedNormally := false
	for {
		if ctx.Err() != nil {
			break
		}
		n, readErr := upstream.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if collector != nil {
				if pushErr := collector.Push(chunk); pushErr != nil && metering != nil {
					metering.OnMeteringError(pushErr)
				}
			}
			if _, writeErr := w.Write(chunk); writeErr != nil {
				break
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr == io.EOF {
			completedNormally = true
			break
		}
		if readErr != nil {
			break
		}
	}

	if collector != nil && metering != nil {
		collector.Finish()
		if len(collector.InvalidUsageFields) > 0 {
			metering.OnMeteringError(fmt.Errorf("%s usage contained invalid fields: %s",
				providerLabels[metering.Record.Provider],
				strings.Join(collector.InvalidUsageFields, ","),
			))
		}
		usageMissing := completedNormally && collector.Usage == nil
		if usageMissing {
			metering.warnUsageMissing(collector.Model)
		}
		recordUsage(metering, upstream.StatusCode, collector.ToMeteredUsage(!completedNormally || usageMissing, metering.RequestBodyBytes))
	}
}

func usageEventID(record model.ModelBrokerTokenRecord, upstreamID string, requestID string) string {
	if upstreamID == "" {
		return requestID
	}
	sum := sha256.Sum256([]byte(upstreamID))
	return string(record.Provider) + "_" + record.GatewayID + "_" + hex.EncodeToString(sum[:])
}

func recordUsage(ctx *meteringContext, upstreamStatus int, metered MeteredUsage) {
	if ctx.UsageStore == nil || metered.Usage == nil || TotalTokens(*metered.Usage) <= 0 {
		return
	}
	modelName := ctx.usageModel(metered.Model)

	var upstreamIDPtr *string
	if metered.MessageID != "" {
		u := metered.MessageID
		upstreamIDPtr = &u
	}
	var agentIDPtr *string
	if ctx.Record.Trace != nil && ctx.Record.Trace.AgentID != nil {
		agentIDPtr = ctx.Record.Trace.AgentID
	}
	usageKind := "model"
	if ctx.Record.Purpose == model.PurposeEmbeddings {
		usageKind = "embedding"
	}
	tokHash := ctx.Record.TokenHash
	tokSecret := ctx.Record.SecretName
	keySrc := ctx.ProviderKey.Source
	var keySecret *string
	if ctx.ProviderKey.SecretName != "" {
		ks := ctx.ProviderKey.SecretName
		keySecret = &ks
	}

	input := ModelBrokerUsageRecordInput{
		EventID:                 usageEventID(ctx.Record, metered.MessageID, ctx.RequestID),
		RequestID:               ctx.RequestID,
		UpstreamID:              upstreamIDPtr,
		Provider:                ctx.Record.Provider,
		GatewayID:               ctx.Record.GatewayID,
		OwnerUID:                ctx.Record.OwnerUID,
		AgentID:                 agentIDPtr,
		BrokerTokenHash:         &tokHash,
		BrokerTokenSecretName:   &tokSecret,
		ProviderKeySource:       &keySrc,
		ProviderKeySecretName:   keySecret,
		Degraded:                ctx.Degraded,
		Model:                   modelName,
		Usage:                   *metered.Usage,
		CacheWriteTTL:           ctx.CacheWriteTTL,
		Method:                  strings.ToUpper(ctx.Method),
		Path:                    ctx.Pathname,
		UpstreamStatus:          upstreamStatus,
		Now:                     ctx.Now(),
		CountsTowardSpendWindow: ctx.CountsTowardSpendWindow,
		PriceMultiplier:         ctx.Charge.PriceMultiplier,
		BalanceDebit:            ctx.Charge.BalanceDebit,
		FundedBudget:            ctx.FundedBudget,
		ReportedCostUsd:         metered.ReportedCostUsd,
		UsageKind:               usageKind,
	}

	if ctx.VertexPricing != nil {
		vc, err := ComputeVertexCost(*ctx.VertexPricing, modelName, *metered.Usage, ctx.CacheWriteTTL)
		if err != nil {
			ctx.usageNotRecorded(input, err)
			return
		}
		input.ReportedCostUsd = &vc.Total
	}
	cost, err := EstimateModelBrokerCost(ctx.Record.Provider, modelName, *metered.Usage, ctx.CacheWriteTTL)
	if err != nil {
		ctx.usageNotRecorded(input, err)
		return
	}
	if IsUnknownPricingModel(ctx.Record.Provider, cost.PricingModel) && input.ReportedCostUsd == nil {
		ctx.OnMeteringError(fmt.Errorf("llm-broker used fallback pricing for unknown %s model: %s",
			providerLabels[ctx.Record.Provider], modelName))
	}

	if err := ctx.writeUsage(&input); err != nil {
		ctx.usageNotRecorded(input, err)
		return
	}

	recordedCost, err := ResolveRecordedCost(input, ctx.CacheWriteTTL)
	if err != nil {
		return
	}
	chargeUsd, err := ResolvedChargeUsd(input, recordedCost)
	if err != nil {
		return
	}
	if ctx.Log != nil {
		fields := map[string]any{
			"requestId":               ctx.RequestID,
			"gatewayId":               ctx.Record.GatewayID,
			"ownerUid":                ctx.Record.OwnerUID,
			"provider":                string(ctx.Record.Provider),
			"keySource":               ctx.ProviderKey.Source,
			"rail":                    ctx.RailID,
			"model":                   modelName,
			"degraded":                ctx.Degraded,
			"totalTokens":             TotalTokens(*metered.Usage),
			"costUsd":                 recordedCost.Total,
			"chargeUsd":               chargeUsd,
			"balanceDebited":          ctx.Charge.BalanceDebit != nil,
			"countsTowardSpendWindow": ctx.CountsTowardSpendWindow,
		}
		for k, v := range ctx.RailLogFields {
			fields[k] = v
		}
		ctx.Log("llm-broker usage recorded", fields)
	}
}

func cloneFields(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func nullOrString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
