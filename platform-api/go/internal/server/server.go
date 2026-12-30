package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

const (
	DefaultMaxJSONBodyBytes    int64 = 64 * 1024
	LargeUploadBodyBytes       int64 = 10 * 1024 * 1024
	HugeExportBodyBytes        int64 = 180 * 1024 * 1024
	corsPreflightMaxAgeSeconds       = "3600"
	stdlibNotFoundBody               = "404 page not found\n"
)

var defaultHistogramBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type requestSeriesKey struct {
	method string
	route  string
	status string
}

type durationSeriesKey struct {
	method string
	route  string
}

type durationHistogram struct {
	buckets []uint64
	sum     float64
	count   uint64
}

type bindingAttemptKey struct {
	result     string
	tenantKind string
}

type Metrics struct {
	mu              sync.Mutex
	requestsTotal   map[requestSeriesKey]uint64
	durationSeries  map[durationSeriesKey]*durationHistogram
	bindingAttempts map[bindingAttemptKey]uint64
	startTime       time.Time
}

func NewMetrics() *Metrics {
	return &Metrics{
		requestsTotal:   make(map[requestSeriesKey]uint64),
		durationSeries:  make(map[durationSeriesKey]*durationHistogram),
		bindingAttempts: make(map[bindingAttemptKey]uint64),
		startTime:       time.Now(),
	}
}

func (m *Metrics) ObserveHTTPRequest(method, route string, status int, duration time.Duration) {
	if m == nil {
		return
	}
	statusStr := strconv.Itoa(status)
	rk := requestSeriesKey{method: method, route: route, status: statusStr}
	dk := durationSeriesKey{method: method, route: route}
	secs := duration.Seconds()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestsTotal[rk]++
	hist := m.durationSeries[dk]
	if hist == nil {
		hist = &durationHistogram{
			buckets: make([]uint64, len(defaultHistogramBuckets)),
		}
		m.durationSeries[dk] = hist
	}
	for i, bound := range defaultHistogramBuckets {
		if secs <= bound {
			hist.buckets[i]++
		}
	}
	hist.sum += secs
	hist.count++
}

func (m *Metrics) ObserveTenantBindingAttempt(result, tenantKind string) {
	if m == nil {
		return
	}
	if result == "" {
		result = "unknown"
	}
	if tenantKind == "" {
		tenantKind = "none"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bindingAttempts[bindingAttemptKey{result: result, tenantKind: tenantKind}]++
}

func (m *Metrics) RenderPrometheus() string {
	var b strings.Builder

	b.WriteString("# HELP http_requests_total Total number of HTTP requests\n")
	b.WriteString("# TYPE http_requests_total counter\n")

	m.mu.Lock()
	reqKeys := make([]requestSeriesKey, 0, len(m.requestsTotal))
	for k := range m.requestsTotal {
		reqKeys = append(reqKeys, k)
	}
	sort.Slice(reqKeys, func(i, j int) bool {
		if reqKeys[i].method != reqKeys[j].method {
			return reqKeys[i].method < reqKeys[j].method
		}
		if reqKeys[i].route != reqKeys[j].route {
			return reqKeys[i].route < reqKeys[j].route
		}
		return reqKeys[i].status < reqKeys[j].status
	})
	for _, k := range reqKeys {
		fmt.Fprintf(&b, "http_requests_total{method=%q,route=%q,status=%q} %d\n", k.method, k.route, k.status, m.requestsTotal[k])
	}

	b.WriteString("# HELP http_request_duration_seconds Duration of HTTP requests in seconds\n")
	b.WriteString("# TYPE http_request_duration_seconds histogram\n")
	durKeys := make([]durationSeriesKey, 0, len(m.durationSeries))
	for k := range m.durationSeries {
		durKeys = append(durKeys, k)
	}
	sort.Slice(durKeys, func(i, j int) bool {
		if durKeys[i].method != durKeys[j].method {
			return durKeys[i].method < durKeys[j].method
		}
		return durKeys[i].route < durKeys[j].route
	})
	for _, k := range durKeys {
		h := m.durationSeries[k]
		for i, bound := range defaultHistogramBuckets {
			fmt.Fprintf(&b, "http_request_duration_seconds_bucket{method=%q,route=%q,le=\"%g\"} %d\n", k.method, k.route, bound, h.buckets[i])
		}
		fmt.Fprintf(&b, "http_request_duration_seconds_bucket{method=%q,route=%q,le=\"+Inf\"} %d\n", k.method, k.route, h.count)
		fmt.Fprintf(&b, "http_request_duration_seconds_sum{method=%q,route=%q} %g\n", k.method, k.route, h.sum)
		fmt.Fprintf(&b, "http_request_duration_seconds_count{method=%q,route=%q} %d\n", k.method, k.route, h.count)
	}

	b.WriteString("# HELP tenant_binding_attempts_total Total number of Kubernetes SA tenant-binding attempts\n")
	b.WriteString("# TYPE tenant_binding_attempts_total counter\n")
	bindKeys := make([]bindingAttemptKey, 0, len(m.bindingAttempts))
	for k := range m.bindingAttempts {
		bindKeys = append(bindKeys, k)
	}
	sort.Slice(bindKeys, func(i, j int) bool {
		if bindKeys[i].result != bindKeys[j].result {
			return bindKeys[i].result < bindKeys[j].result
		}
		return bindKeys[i].tenantKind < bindKeys[j].tenantKind
	})
	for _, k := range bindKeys {
		fmt.Fprintf(&b, "tenant_binding_attempts_total{result=%q,tenant_kind=%q} %d\n", k.result, k.tenantKind, m.bindingAttempts[k])
	}
	m.mu.Unlock()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	b.WriteString("# HELP go_goroutines Number of goroutines that currently exist\n")
	b.WriteString("# TYPE go_goroutines gauge\n")
	fmt.Fprintf(&b, "go_goroutines %d\n", runtime.NumGoroutine())
	b.WriteString("# HELP go_memstats_alloc_bytes Number of bytes allocated and still in use\n")
	b.WriteString("# TYPE go_memstats_alloc_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_alloc_bytes %d\n", mem.Alloc)
	b.WriteString("# HELP process_uptime_seconds Process uptime in seconds\n")
	b.WriteString("# TYPE process_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "process_uptime_seconds %.3f\n", time.Since(m.startTime).Seconds())

	return b.String()
}

type ReadinessFunc func(ctx context.Context) error

type TenantBindingHealth struct {
	Status    string `json:"status"`
	CheckedAt string `json:"checkedAt,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type Options struct {
	TenantBinding  func() TenantBindingHealth
	Logger         *servicelogger.Logger
	Metrics        *Metrics
	AllowedOrigins []string
	ReadyCheck     ReadinessFunc
	MaxBodyBytes   func(r *http.Request) int64
	SkipMetricsLog bool
	Now            func() time.Time
}

type statusRecorder struct {
	http.ResponseWriter
	status       int
	bytes        int
	hijacked     bool
	notFoundHead []byte
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.Header().Get("Content-Type") == "" && code >= 200 && code != 204 && code != 304 {
		s.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.Header().Get("Content-Type") == "" {
		s.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	if s.status == http.StatusNotFound {
		if remaining := len(stdlibNotFoundBody) + 1 - len(s.notFoundHead); remaining > 0 {
			take := min(len(p), remaining)
			s.notFoundHead = append(s.notFoundHead, p[:take]...)
		}
	}
	n, err := s.ResponseWriter.Write(p)
	s.bytes += n
	return n, err
}

func (s *statusRecorder) isStdlibNotFound() bool {
	return s.status == http.StatusNotFound &&
		string(s.notFoundHead) == stdlibNotFoundBody &&
		strings.HasPrefix(s.Header().Get("Content-Type"), "text/plain")
}

func (s *statusRecorder) Flush() {
	if flusher, ok := s.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hijacker.Hijack()
	if err == nil {
		s.hijacked = true
		s.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// Reuse the outer request recorder without breaking streaming or upgrades.
func TrackStatus(w http.ResponseWriter) (http.ResponseWriter, func() int) {
	rec, ok := w.(*statusRecorder)
	if !ok {
		rec = &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	}
	return rec, func() int { return rec.status }
}

func RedactRequestPath(path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		if i >= 2 && ((parts[i-1] == "p" && len(parts[i]) == 32) || (parts[i-2] == "openclaw" && parts[i-1] == "launch")) {
			parts[i] = "<redacted>"
		}
	}
	return strings.Join(parts, "/")
}

func DefaultAllowedOrigins(getenv func(string) string) []string {
	if getenv == nil {
		getenv = os.Getenv
	}
	seen := make(map[string]struct{})
	var origins []string
	add := func(origin string) {
		trimmed := strings.TrimSpace(strings.TrimRight(origin, "/"))
		if trimmed == "" {
			return
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			origins = append(origins, trimmed)
		}
	}
	for _, base := range []string{
		"https://octogee.com",
		"https://www.octogee.com",
		"https://app.octogee.com",
		"http://localhost:4321",
		"http://localhost:4322",
	} {
		add(base)
	}
	if raw := getenv("PUBLIC_APP_ORIGINS"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			add(part)
		}
	}
	if raw := getenv("CORS_ALLOWED_ORIGINS"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			add(part)
		}
	}
	return origins
}

func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-site")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

func CORSMiddleware(allowedOrigins []string, next http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[strings.TrimSpace(strings.TrimRight(o, "/"))] = struct{}{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			if _, ok := allowed[origin]; ok {
				h := w.Header()
				h.Set("Access-Control-Allow-Origin", origin)
				h.Set("Access-Control-Allow-Credentials", "true")
				h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Firebase-AppCheck, X-Requested-With, X-Octogee-Checkpoint-Cursor, X-Agent-Import-Mime")
				h.Add("Vary", "Origin")
				if r.Method == http.MethodOptions {
					h.Set("Access-Control-Max-Age", corsPreflightMaxAgeSeconds)
					w.WriteHeader(http.StatusNoContent)
					return
				}
			} else if r.Method == http.MethodOptions {
				WriteError(w, http.StatusForbidden, "origin_not_allowed", "Origin not allowed")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func matchSingleSegmentPath(path, prefix, suffix string) bool {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return false
	}
	seg, ok := strings.CutSuffix(rest, suffix)
	return ok && seg != "" && !strings.Contains(seg, "/")
}

func matchProjectPath(path, suffix string) bool {
	rest, ok := strings.CutPrefix(path, "/internal/platform/workspaces/")
	if !ok {
		return false
	}
	rest, ok = strings.CutSuffix(rest, suffix)
	if !ok {
		return false
	}
	slug, pid, ok := strings.Cut(rest, "/projects/")
	return ok && slug != "" && pid != "" && !strings.Contains(slug, "/") && !strings.Contains(pid, "/")
}

func DefaultMaxBodyBytes(r *http.Request) int64 {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/internal/agent-imports/plans/"), strings.HasPrefix(path, "/internal/agent-imports/records/"), strings.HasPrefix(path, "/internal/agent-imports/exports/records/"):
		// Transfer previews include file inventories and Doctor diagnostics.
		return 10 << 20
	case strings.HasPrefix(path, "/internal/agent-imports/exports/snapshots/"):
		return HugeExportBodyBytes
	case strings.HasPrefix(path, "/internal/agent-imports/archives/"),
		strings.HasPrefix(path, "/internal/agent-imports/blobs/"):
		return 100 * 1024 * 1024
	case strings.HasPrefix(path, "/internal/chat-artifacts/"):
		return 8 * 1024 * 1024
	case matchSingleSegmentPath(path, "/internal/platform/mattermost/users/", "/avatar"),
		matchSingleSegmentPath(path, "/internal/platform/users/", "/agent-identity"),
		matchProjectPath(path, "/agent/sync"):
		// Avatar and agent-identity routes accept up to 5 MiB raw images encoded as base64 (~6.67 MiB) plus metadata.
		return 8 << 20
	case path == "/internal/fleet/blob/workspace/upload", path == "/api/workspace/upload-blob",
		path == "/api/v4/files", path == "/api/mm/files":
		// Each accepts a 100 MiB file plus multipart framing.
		return 101 << 20
	case path == "/api/workspace/upload":
		return LargeUploadBodyBytes
	case path == "/api/workspace/save", matchProjectPath(path, "/files"):
		return 2 << 20
	case strings.HasPrefix(path, "/api/workspace/issues/") && strings.HasSuffix(path, "/attachments"):
		return 26 << 20
	case strings.HasPrefix(path, "/api/projects"),
		matchSingleSegmentPath(path, "/internal/platform/workspaces/", "/projects/provision"),
		path == "/internal/fleet/agent/set-coach-identity",
		path == "/internal/agent-projects/identity":
		// Project creation and agent identity routes carry up to 2 MiB raw base64 payloads plus JSON metadata.
		return 4 * 1024 * 1024
	default:
		return DefaultMaxJSONBodyBytes
	}
}

func BodyLimitMiddleware(limitFn func(r *http.Request) int64, next http.Handler) http.Handler {
	if limitFn == nil {
		limitFn = DefaultMaxBodyBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			next.ServeHTTP(w, r)
			return
		}
		limit := limitFn(r)
		if limit > 0 {
			if r.ContentLength > limit {
				WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request payload exceeds limit")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func newRequestID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(raw[:])
}

func NormalizeMetricRoute(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		if i > 0 && (parts[i-1] == "users" || parts[i-1] == "accounts" || parts[i-1] == "secrets" || parts[i-1] == "workspaces" || parts[i-1] == "projects" || parts[i-1] == "gateways" || parts[i-1] == "records" || parts[i-1] == "plans" || parts[i-1] == "archives" || parts[i-1] == "blobs" || parts[i-1] == "staging" || parts[i-1] == "snapshots") {
			parts[i] = ":id"
		}
	}
	return "/" + strings.Join(parts, "/")
}

func Wrap(handler http.Handler, opts Options) http.Handler {
	log := opts.Logger
	metrics := opts.Metrics
	if metrics == nil {
		metrics = NewMetrics()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	origins := opts.AllowedOrigins
	if len(origins) == 0 {
		origins = DefaultAllowedOrigins(nil)
	}

	mux := http.NewServeMux()
	healthHandler := func(w http.ResponseWriter, _ *http.Request) {
		binding := TenantBindingHealth{Status: "skipped", Reason: "not-in-kubernetes"}
		if opts.TenantBinding != nil {
			binding = opts.TenantBinding()
		}
		code, status := http.StatusOK, "ok"
		if binding.Status == "unhealthy" {
			code, status = http.StatusServiceUnavailable, "degraded"
			binding.Reason = "tenant binding self-check failed"
		}
		WriteJSON(w, code, map[string]any{"status": status, "service": "octogee-api", "timestamp": now().UTC().Format("2006-01-02T15:04:05.000Z"), "tenantBinding": binding})
	}
	mux.HandleFunc("GET /health", healthHandler)
	mux.HandleFunc("GET /api/health", healthHandler)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if opts.ReadyCheck != nil {
			if err := opts.ReadyCheck(r.Context()); err != nil {
				WriteError(w, http.StatusServiceUnavailable, "not_ready", err.Error())
				return
			}
		}
		WriteJSON(w, http.StatusOK, map[string]any{"status": "ready"})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, metrics.RenderPrometheus())
	})
	if handler != nil {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			r.Pattern = ""
			handler.ServeHTTP(w, r)
		})
	}

	wrapped := BodyLimitMiddleware(opts.MaxBodyBytes, mux)
	wrapped = CORSMiddleware(origins, wrapped)
	wrapped = SecurityHeadersMiddleware(wrapped)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := now()
		reqID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-Id", reqID)
		ctx := servicelogger.WithContext(r.Context(), servicelogger.Fields{"requestId": reqID})
		r = r.WithContext(ctx)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if recovered := recover(); recovered != nil {
				if log != nil {
					log.ErrorContext(r.Context(), "Unhandled panic in HTTP handler", servicelogger.Fields{
						"method": r.Method,
						"path":   RedactRequestPath(r.URL.Path),
						"panic":  fmt.Sprintf("%v", recovered),
					})
				}
				if !rec.hijacked && rec.status == http.StatusOK && rec.bytes == 0 {
					WriteError(rec, http.StatusInternalServerError, "internal_error", "Internal server error")
				}
			}
			elapsed := now().Sub(start)
			routeLabel := NormalizeMetricRoute(r.URL.Path)
			metrics.ObserveHTTPRequest(r.Method, routeLabel, rec.status, elapsed)
			if log != nil && !(opts.SkipMetricsLog && (r.URL.Path == "/metrics" || r.URL.Path == "/health" || r.URL.Path == "/readyz")) {
				writeLog := log.InfoContext
				if rec.status >= 500 {
					writeLog = log.ErrorContext
				} else if rec.status >= 400 {
					if rec.status == http.StatusNotFound && isBenignNotFoundRequest(r, rec) {
						writeLog = log.DebugContext
					} else {
						writeLog = log.WarnContext
					}
				} else {
					switch r.URL.Path {
					case "/health",
						"/healthz",
						"/ready",
						"/readyz",
						"/api/health",
						"/metrics",
						"/internal/fleet/assignment-roster",
						"/internal/byok/agent-model-token",
						"/internal/openclaw/activity/agent-identity",
						"/internal/fleet/user-snapshot",
						"/internal/fleet/assigned-users",
						"/internal/fleet/schedule-checkpoint",
						"/internal/fleet/system-config-status",
						"/internal/fleet/vm-runtime",
						"/internal/fleet/uid-for-slug",
						"/internal/fleet/agent-anchors/read":
						writeLog = log.DebugContext
					case "/internal/chat-artifacts/claim":
						if rec.status == http.StatusNoContent {
							writeLog = log.DebugContext
						}
					}
				}
				writeLog(r.Context(), "http request", servicelogger.Fields{
					"category":   "request",
					"method":     r.Method,
					"path":       RedactRequestPath(r.URL.Path),
					"status":     rec.status,
					"durationMs": float64(elapsed.Microseconds()) / 1000.0,
					"bytes":      rec.bytes,
				})
			}
		}()

		wrapped.ServeHTTP(rec, r)
	})
}

func isBenignNotFoundRequest(r *http.Request, rec *statusRecorder) bool {
	if rec.isStdlibNotFound() {
		if r.Pattern != "" {
			return false
		}
		lower := strings.ToLower(r.URL.Path)
		return lower != "/internal" && !strings.HasPrefix(lower, "/internal/")
	}
	return r.Method == http.MethodPost && r.URL.Path == "/internal/connectors/access-token"
}

func WriteJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"json_encode_failed"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func WriteError(w http.ResponseWriter, status int, code string, message ...string) {
	body := map[string]any{"error": code}
	if len(message) > 0 && message[0] != "" {
		body["message"] = message[0]
	}
	WriteJSON(w, status, body)
}

func DecodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty request body")
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func ReadJSONMap(r *http.Request) (map[string]any, error) {
	var out map[string]any
	if err := DecodeJSON(r, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func LoadExtraCACerts(extraCertsPath string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	trimmed := strings.TrimSpace(extraCertsPath)
	if trimmed == "" {
		return pool, nil
	}
	pemBytes, err := os.ReadFile(trimmed)
	if err != nil {
		return nil, fmt.Errorf("read extra CA certs %q: %w", trimmed, err)
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("no valid PEM certificates found in %q", trimmed)
	}
	return pool, nil
}

func ConfigureDefaultHTTPTransportExtraCAs(extraCertsPath string) (*x509.CertPool, error) {
	if strings.TrimSpace(extraCertsPath) == "" {
		extraCertsPath = os.Getenv("NODE_EXTRA_CA_CERTS")
	}
	pool, err := LoadExtraCACerts(extraCertsPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(extraCertsPath) != "" {
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			if tr.TLSClientConfig == nil {
				tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			} else {
				tr.TLSClientConfig = tr.TLSClientConfig.Clone()
				tr.TLSClientConfig.RootCAs = pool
			}
		}
	}
	return pool, nil
}
