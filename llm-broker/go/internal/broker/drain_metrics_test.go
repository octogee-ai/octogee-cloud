package broker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func TestBrokerDrainFlipsHealthzAndExposesMetrics(t *testing.T) {
	store := pgstore.NewCachedTokenStore(pgstore.NewInMemoryTokenStore(), 30_000, 100, nil)
	h, err := NewBrokerHandler(AppDeps{
		Store:        store,
		ProviderKeys: map[model.ModelBrokerProvider]string{model.ProviderAnthropic: "sk-ant-test"},
		Rails:        PlatformRailRegistry(),
	})
	if err != nil {
		t.Fatalf("NewBrokerHandler: %v", err)
	}

	// 1. Healthy before drain.
	for _, p := range []string{"/healthz", "/health", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s before drain = %d, want 200", p, rec.Code)
		}
	}

	// 2. Hit an authenticated endpoint without credentials to populate request metrics, then scrape /metrics.
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`)))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth /v1/messages, got %d", unauthRec.Code)
	}

	metricsRec := httptest.NewRecorder()
	h.ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", metricsRec.Code)
	}
	if ct := metricsRec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("unexpected /metrics Content-Type %q", ct)
	}
	metricsBody := metricsRec.Body.String()
	for _, want := range []string{
		"go_goroutines ",
		"go_memstats_alloc_bytes ",
		"llm_broker_requests_total",
		"llm_broker_request_duration_seconds",
		"llm_broker_inflight_requests",
		"llm_broker_upstream_errors_total",
		"llm_broker_budget_rejections_total",
		"llm_broker_metering_errors_total",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("/metrics missing %q", want)
		}
	}

	// 3. BeginDrain flips /healthz and /health to 503 draining.
	h.BeginDrain()
	for _, p := range []string{"/healthz", "/health", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s while draining = %d, want 503", p, rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["status"] != "draining" || body["ok"] != false {
			t.Fatalf("unexpected draining %s payload: %s", p, rec.Body.String())
		}
	}
}
