package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

	preflight := httptest.NewRequest(http.MethodOptions, "/echo", nil)
	preflight.Header.Set("Origin", "https://app.octogee.com")
	recPre := httptest.NewRecorder()
	h.ServeHTTP(recPre, preflight)
	if recPre.Code != http.StatusNoContent || recPre.Header().Get("Access-Control-Allow-Origin") != "https://app.octogee.com" {
		t.Fatalf("CORS preflight failed: code=%d allow-origin=%q", recPre.Code, recPre.Header().Get("Access-Control-Allow-Origin"))
	}

	disallowed := httptest.NewRequest(http.MethodOptions, "/echo", nil)
	disallowed.Header.Set("Origin", "https://evil.example.com")
	recBadOrigin := httptest.NewRecorder()
	h.ServeHTTP(recBadOrigin, disallowed)
	if recBadOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed origin, got %d", recBadOrigin.Code)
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
