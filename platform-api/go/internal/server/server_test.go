package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

func TestServerHealthReadyzMetricsSecurityHeadersAndCORS(t *testing.T) {
	var logBuf bytes.Buffer
	log := servicelogger.New("api", servicelogger.WithWriter(&logBuf))
	metrics := NewMetrics()

	readyErr := error(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		body, err := ReadJSONMap(r)
		if err != nil {
			WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large")
			return
		}
		WriteJSON(w, http.StatusOK, body)
	})

	h := Wrap(mux, Options{
		Logger:         log,
		Metrics:        metrics,
		AllowedOrigins: []string{"https://app.octogee.com"},
		ReadyCheck: func(context.Context) error {
			return readyErr
		},
	})

	for _, path := range []string{"/health", "/api/health"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s expected 200, got %d", path, rec.Code)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing nosniff header")
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing X-Frame-Options DENY")
		}
		if rec.Header().Get("Strict-Transport-Security") == "" {
			t.Fatalf("expected HSTS header on https forwarded request")
		}
		if rec.Header().Get("X-Request-Id") == "" {
			t.Fatalf("expected X-Request-Id response header")
		}
	}

	reqReady := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	recReady := httptest.NewRecorder()
	h.ServeHTTP(recReady, reqReady)
	if recReady.Code != http.StatusOK {
		t.Fatalf("readyz expected 200, got %d", recReady.Code)
	}

	readyErr = errors.New("db down")
	recUnready := httptest.NewRecorder()
	h.ServeHTTP(recUnready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recUnready.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz expected 503 when unhealthy, got %d", recUnready.Code)
	}

	preflight := httptest.NewRequest(http.MethodOptions, "/api/features", nil)
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	preflight.Header.Set("Access-Control-Request-Headers", "authorization,content-type,x-firebase-appcheck")
	preflight.Header.Set("Origin", "https://app.octogee.com")
	recPre := httptest.NewRecorder()
	h.ServeHTTP(recPre, preflight)
	if recPre.Code != http.StatusNoContent ||
		recPre.Header().Get("Access-Control-Allow-Origin") != "https://app.octogee.com" ||
		recPre.Header().Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("CORS preflight failed: code=%d headers=%+v", recPre.Code, recPre.Header())
	}

	allowed := map[string]bool{}
	for _, name := range strings.Split(recPre.Header().Get("Access-Control-Allow-Headers"), ",") {
		allowed[strings.ToLower(strings.TrimSpace(name))] = true
	}
	for _, name := range strings.Split(preflight.Header.Get("Access-Control-Request-Headers"), ",") {
		if !allowed[name] {
			t.Errorf("browser cannot fetch feature flags with header %q", name)
		}
	}

	disallowed := preflight.Clone(preflight.Context())
	disallowed.Header.Set("Origin", "https://evil.example.com")
	recBadOrigin := httptest.NewRecorder()
	h.ServeHTTP(recBadOrigin, disallowed)
	if recBadOrigin.Code != http.StatusForbidden || recBadOrigin.Header().Get("Access-Control-Max-Age") != "" {
		t.Fatalf("expected 403 without CORS max-age for disallowed origin, got %d %+v", recBadOrigin.Code, recBadOrigin.Header())
	}

	largePayload := `{"data":"` + strings.Repeat("a", int(DefaultMaxJSONBodyBytes)) + `"}`
	reqLarge := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(largePayload))
	reqLarge.Header.Set("Content-Type", "application/json")
	recLarge := httptest.NewRecorder()
	h.ServeHTTP(recLarge, reqLarge)
	if recLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized JSON payload, got %d", recLarge.Code)
	}

	metrics.ObserveTenantBindingAttempt("ok", "gateway")
	recMetrics := httptest.NewRecorder()
	h.ServeHTTP(recMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recMetrics.Code != http.StatusOK {
		t.Fatalf("metrics expected 200, got %d", recMetrics.Code)
	}
	metricsBody := recMetrics.Body.String()
	for _, want := range []string{
		"http_requests_total{",
		"http_request_duration_seconds_bucket{",
		`tenant_binding_attempts_total{result="ok",tenant_kind="gateway"} 1`,
		"go_goroutines ",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("metrics output missing %q\n%s", want, metricsBody)
		}
	}

	var logged map[string]any
	firstLine := strings.Split(strings.TrimSpace(logBuf.String()), "\n")[0]
	if err := json.Unmarshal([]byte(firstLine), &logged); err != nil {
		t.Fatalf("expected JSON structured log line, got %q: %v", firstLine, err)
	}
}

func TestNormalizeMetricRouteAndPanicRecovery(t *testing.T) {
	if got := NormalizeMetricRoute("/internal/platform/users/u123/secrets/s1"); got != "/internal/platform/users/:id/secrets/:id" {
		t.Fatalf("unexpected normalized route: %s", got)
	}
	h := Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}), Options{Now: func() time.Time { return time.Unix(1700000000, 0) }})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on panic recovery, got %d", rec.Code)
	}
}

func TestLoadExtraCACerts(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "test-extra-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	certPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(certPath, pemData, 0o600); err != nil {
		t.Fatal(err)
	}

	pool, err := LoadExtraCACerts(certPath)
	if err != nil {
		t.Fatalf("LoadExtraCACerts failed: %v", err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("expected extra CA cert in pool: %v", err)
	}

	if _, err := LoadExtraCACerts(filepath.Join(t.TempDir(), "missing.crt")); err == nil {
		t.Fatalf("expected error for missing CA file")
	}

	badPath := filepath.Join(t.TempDir(), "bad.crt")
	_ = os.WriteFile(badPath, []byte("not pem"), 0o600)
	if _, err := LoadExtraCACerts(badPath); err == nil {
		t.Fatalf("expected error for invalid CA PEM")
	}
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c1, c2 := net.Pipe()
	h.conn = c1
	return c2, bufio.NewReadWriter(bufio.NewReader(c2), bufio.NewWriter(c2)), nil
}

func TestStatusRecorderHijackPassesThroughWrap(t *testing.T) {
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatalf("expected ResponseWriter to implement http.Hijacker")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack failed: %v", err)
		}
		_ = conn.Close()
	}), Options{})

	rec := &hijackRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	h.ServeHTTP(rec, req)
	if rec.conn == nil {
		t.Fatalf("expected hijack to succeed")
	}
	_ = rec.conn.Close()
}

func TestResponseTypeDefaultAndJSONEscaping(t *testing.T) {
	for _, kind := range []string{"implicit", "explicit", "json", "binary"} {
		h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch kind {
			case "json":
				WriteJSON(w, 200, map[string]string{"name": "<test>"})
				return
			case "explicit":
				w.WriteHeader(201)
			case "binary":
				w.Header().Set("Content-Type", "application/octet-stream")
			}
			w.Write([]byte("<test>"))
		}), Options{})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/test", nil))
		want := "text/plain; charset=utf-8"
		if kind == "json" {
			want = "application/json; charset=utf-8"
			if strings.Contains(rec.Body.String(), "<") {
				t.Error("unescaped JSON")
			}
		} else if kind == "binary" {
			want = "application/octet-stream"
		}
		if got := rec.Result().Header.Get("Content-Type"); got != want {
			t.Errorf("%s got %q", kind, got)
		}
	}
}

func TestHealthReflectsTenantBinding(t *testing.T) {
	var state TenantBindingHealth
	h := Wrap(http.NotFoundHandler(), Options{TenantBinding: func() TenantBindingHealth { return state }})
	for _, tc := range []struct {
		binding, status string
		code            int
	}{
		{"pending", "ok", 200}, {"healthy", "ok", 200}, {"unhealthy", "degraded", 503}, {"skipped", "ok", 200},
	} {
		state = TenantBindingHealth{Status: tc.binding, CheckedAt: "2026-12-01T00:00:00Z"}
		if tc.code == 503 {
			state.Reason = "internal detail"
		}
		for _, path := range []string{"/health", "/api/health"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			var info struct {
				Status, Timestamp string
				TenantBinding     TenantBindingHealth
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil || info.Status != tc.status || rec.Code != tc.code || info.TenantBinding.Status != tc.binding || info.TenantBinding.CheckedAt != state.CheckedAt || info.Timestamp == "" || strings.Contains(rec.Body.String(), "internal detail") {
				t.Fatalf("%s %s: %d %s", path, tc.binding, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestChatUploadAndProjectProvisionAcceptBodiesAboveTheJSONDefault(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large")
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"read": n})
	})
	h := Wrap(mux, Options{Logger: servicelogger.New("api", servicelogger.WithWriter(io.Discard)), Metrics: NewMetrics()})
	send := func(method, path string, size int64) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(strings.Repeat("a", int(size)))))
		return rec.Code
	}
	provision := "/internal/platform/workspaces/acme/projects/provision"
	avatarUpload := "/internal/platform/mattermost/users/abcdefghijklmnopqrstuvwxyz/avatar"
	agentIdentity := "/internal/platform/users/user-1/agent-identity"
	agentSync := "/internal/platform/workspaces/acme/projects/p1/agent/sync"
	projectFiles := "/internal/platform/workspaces/acme/projects/p1/files"
	for _, tc := range []struct {
		method, path string
		size         int64
		want         int
	}{
		{http.MethodPost, "/api/v4/files", 5 << 20, http.StatusOK},
		{http.MethodPost, "/api/v4/files", (101 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/api/mm/files", 5 << 20, http.StatusOK},
		{http.MethodPost, "/api/v4/posts", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, provision, 3 << 20, http.StatusOK},
		{http.MethodPost, provision, (4 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, avatarUpload, 7 << 20, http.StatusOK},
		{http.MethodPost, avatarUpload, (8 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPut, agentIdentity, 7 << 20, http.StatusOK},
		{http.MethodPut, agentIdentity, (8 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, agentSync, 7 << 20, http.StatusOK},
		{http.MethodPost, agentSync, (8 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/internal/fleet/agent/set-coach-identity", 3 << 20, http.StatusOK},
		{http.MethodPost, "/internal/fleet/agent/set-coach-identity", (4 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/internal/agent-projects/identity", 3 << 20, http.StatusOK},
		{http.MethodPost, "/internal/agent-projects/identity", (4 << 20) + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPut, projectFiles, 1500 << 10, http.StatusOK},
		{http.MethodPut, projectFiles, (2 << 20) + 1, http.StatusRequestEntityTooLarge},
		// Negative controls: default 64 KiB JSON limit still applies to other routes and multi-segment paths.
		{http.MethodPost, "/internal/platform/workspaces/acme/projects/p1/agent/handoff", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/internal/platform/mattermost/users/a/b/avatar", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPut, "/internal/platform/users/a/b/agent-identity", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/internal/platform/workspaces/a/b/projects/provision", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/internal/platform/workspaces/a/b/projects/p1/agent/sync", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{http.MethodPut, "/internal/platform/workspaces/a/b/projects/p1/files", DefaultMaxJSONBodyBytes + 1, http.StatusRequestEntityTooLarge},
	} {
		if got := send(tc.method, tc.path, tc.size); got != tc.want {
			t.Fatalf("%s %s with %d bytes: status %d, want %d", tc.method, tc.path, tc.size, got, tc.want)
		}
	}
}

func TestTransferPayloadBounds(t *testing.T) {
	for path, want := range map[string]int64{"plans/imp": 10 << 20, "records/imp": 10 << 20, "records/imp/abandon": 10 << 20, "exports/records/export-x": 10 << 20, "exports/snapshots/export-x": HugeExportBodyBytes, "identity": DefaultMaxJSONBodyBytes} {
		if got := DefaultMaxBodyBytes(httptest.NewRequest(http.MethodPut, "/internal/agent-imports/"+path, nil)); got != want {
			t.Fatalf("%s body limit %d, want %d", path, got, want)
		}
	}
}

func TestRequestLogSeverityForRoutinePollsAndBenign404s(t *testing.T) {
	var nextStatus int
	respond := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(nextStatus)
	}
	mux := http.NewServeMux()
	for _, route := range []string{
		"POST /internal/chat-artifacts/claim",
		"POST /internal/fleet/user-snapshot",
		"POST /internal/fleet/assigned-users",
		"POST /internal/fleet/schedule-checkpoint",
		"POST /internal/fleet/system-config-status",
		"POST /internal/fleet/vm-runtime",
		"POST /internal/fleet/uid-for-slug",
		"POST /internal/fleet/agent-anchors/read",
		"POST /internal/connectors/access-token",
		"GET /api/projects/{id}",
	} {
		mux.HandleFunc(route, respond)
	}

	var logBuf bytes.Buffer
	log := servicelogger.New("api",
		servicelogger.WithWriter(&logBuf),
		servicelogger.WithEnvLookup(func(k string) string {
			if k == "LOG_LEVEL" {
				return "debug"
			}
			return ""
		}),
	)
	h := Wrap(mux, Options{Logger: log, Metrics: NewMetrics()})

	for _, tc := range []struct {
		name         string
		method, path string
		status       int
		wantSeverity string
	}{
		// Routine internal polling endpoints (<400 -> DEBUG; claim only on 204).
		{"chat artifacts claim 204", http.MethodPost, "/internal/chat-artifacts/claim", http.StatusNoContent, "DEBUG"},
		{"chat artifacts claim 200 stays INFO", http.MethodPost, "/internal/chat-artifacts/claim", http.StatusOK, "INFO"},
		{"chat artifacts claim 403 stays WARN", http.MethodPost, "/internal/chat-artifacts/claim", http.StatusForbidden, "WARN"},
		{"user snapshot 200", http.MethodPost, "/internal/fleet/user-snapshot", http.StatusOK, "DEBUG"},
		{"assigned users 200", http.MethodPost, "/internal/fleet/assigned-users", http.StatusOK, "DEBUG"},
		{"schedule checkpoint 204", http.MethodPost, "/internal/fleet/schedule-checkpoint", http.StatusNoContent, "DEBUG"},
		{"system config status 204", http.MethodPost, "/internal/fleet/system-config-status", http.StatusNoContent, "DEBUG"},
		{"vm runtime 200", http.MethodPost, "/internal/fleet/vm-runtime", http.StatusOK, "DEBUG"},
		{"vm runtime 204", http.MethodPost, "/internal/fleet/vm-runtime", http.StatusNoContent, "DEBUG"},
		{"uid for slug 200", http.MethodPost, "/internal/fleet/uid-for-slug", http.StatusOK, "DEBUG"},
		{"agent anchors read 200", http.MethodPost, "/internal/fleet/agent-anchors/read", http.StatusOK, "DEBUG"},
		{"user snapshot 403 stays WARN", http.MethodPost, "/internal/fleet/user-snapshot", http.StatusForbidden, "WARN"},
		{"user snapshot 500 stays ERROR", http.MethodPost, "/internal/fleet/user-snapshot", http.StatusInternalServerError, "ERROR"},
		// Unconnected OAuth connector polls (POST /internal/connectors/access-token 404 -> DEBUG).
		{"connectors access-token 404", http.MethodPost, "/internal/connectors/access-token", http.StatusNotFound, "DEBUG"},
		{"connectors access-token 200 stays INFO", http.MethodPost, "/internal/connectors/access-token", http.StatusOK, "INFO"},
		{"connectors access-token 401 stays WARN", http.MethodPost, "/internal/connectors/access-token", http.StatusUnauthorized, "WARN"},
		{"connectors access-token 403 stays WARN", http.MethodPost, "/internal/connectors/access-token", http.StatusForbidden, "WARN"},
		{"connectors access-token 500 stays ERROR", http.MethodPost, "/internal/connectors/access-token", http.StatusInternalServerError, "ERROR"},
		// Unmatched external scanner probes (404 -> DEBUG), while matched external 404s and internal 404s stay WARN.
		{"scanner probe .env", http.MethodGet, "/api/.env", http.StatusNotFound, "DEBUG"},
		{"scanner probe .git/config", http.MethodGet, "/api/.git/config", http.StatusNotFound, "DEBUG"},
		{"scanner probe appsettings.json", http.MethodGet, "/api/appsettings.json", http.StatusNotFound, "DEBUG"},
		{"scanner probe swagger.json", http.MethodGet, "/api/swagger.json", http.StatusNotFound, "DEBUG"},
		{"matched external domain 404 stays WARN", http.MethodGet, "/api/projects/missing", http.StatusNotFound, "WARN"},
		{"unmatched internal 404 stays WARN", http.MethodGet, "/internal/unknown-route", http.StatusNotFound, "WARN"},
		{"matched internal 404 stays WARN", http.MethodPost, "/internal/fleet/user-snapshot", http.StatusNotFound, "WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			nextStatus = tc.status
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
				t.Fatalf("invalid json log %q: %v", logBuf.String(), err)
			}
			if entry["severity"] != tc.wantSeverity {
				t.Fatalf("%s %s (%d): severity = %v, want %s (entry: %s)", tc.method, tc.path, tc.status, entry["severity"], tc.wantSeverity, logBuf.String())
			}
		})
	}

	t.Run("unmatched connectors access-token 404 stays WARN", func(t *testing.T) {
		logBuf.Reset()
		emptyHandler := Wrap(http.NewServeMux(), Options{Logger: log, Metrics: NewMetrics()})
		rec := httptest.NewRecorder()
		emptyHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/connectors/access-token", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
			t.Fatalf("invalid json log %q: %v", logBuf.String(), err)
		}
		if entry["severity"] != "WARN" {
			t.Fatalf("unmatched POST /internal/connectors/access-token (404): severity = %v, want WARN (entry: %s)", entry["severity"], logBuf.String())
		}
	})

	t.Run("StripPrefix preserves WARN for matched 404s and DEBUG for unmatched external probes", func(t *testing.T) {
		inner := http.NewServeMux()
		inner.HandleFunc("GET /widgets/{id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.PathValue("id") {
			case "json":
				WriteError(w, http.StatusNotFound, "widget_not_found")
			case "empty":
				w.WriteHeader(http.StatusNotFound)
			default:
				http.Error(w, "widget missing", http.StatusNotFound)
			}
		})
		stripped := Wrap(http.StripPrefix("/api", inner), Options{Logger: log, Metrics: NewMetrics()})

		for _, tc := range []struct {
			name         string
			method, path string
			wantSeverity string
		}{
			{"matched JSON 404 behind StripPrefix stays WARN", http.MethodGet, "/api/widgets/json", "WARN"},
			{"matched empty 404 behind StripPrefix stays WARN", http.MethodGet, "/api/widgets/empty", "WARN"},
			{"matched text 404 behind StripPrefix stays WARN", http.MethodGet, "/api/widgets/text", "WARN"},
			{"unmatched probe behind StripPrefix logs DEBUG", http.MethodGet, "/api/.env", "DEBUG"},
			{"unmatched path outside StripPrefix logs DEBUG", http.MethodGet, "/.git/config", "DEBUG"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				logBuf.Reset()
				rec := httptest.NewRecorder()
				stripped.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status = %d, want 404", rec.Code)
				}
				var entry map[string]any
				if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
					t.Fatalf("invalid json log %q: %v", logBuf.String(), err)
				}
				if entry["severity"] != tc.wantSeverity {
					t.Fatalf("%s %s (404): severity = %v, want %s (entry: %s)", tc.method, tc.path, entry["severity"], tc.wantSeverity, logBuf.String())
				}
			})
		}

		// A mounted /internal/connectors/ prefix whose inner mux has no matching route must still log WARN.
		outer := http.NewServeMux()
		outer.Handle("/internal/connectors/", http.StripPrefix("/internal/connectors", http.NewServeMux()))
		wrappedOuter := Wrap(outer, Options{Logger: log, Metrics: NewMetrics()})
		logBuf.Reset()
		rec := httptest.NewRecorder()
		wrappedOuter.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/connectors/access-token", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
			t.Fatalf("invalid json log %q: %v", logBuf.String(), err)
		}
		if entry["severity"] != "WARN" {
			t.Fatalf("unmatched StripPrefix POST /internal/connectors/access-token (404): severity = %v, want WARN (entry: %s)", entry["severity"], logBuf.String())
		}
	})
}
