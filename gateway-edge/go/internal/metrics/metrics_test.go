package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEdgeMetricsRenderAndHandler(t *testing.T) {
	m := NewEdgeMetrics()
	m.HTTPRequestsTotal.Inc(map[string]string{"method": "GET", "route": "/health", "status": "200"})
	m.HTTPRequestDuration.Observe(map[string]string{"method": "GET", "route": "/health", "status": "200"}, 0.02)
	m.OCWsConnectionsActive.Inc(nil)
	m.OCWsHandshakesTotal.Inc(map[string]string{"outcome": "ok"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/metrics", nil)
	Handler(m.Registry)(rec, req)

	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, series := range []string{"go_goroutines", "go_memstats_alloc_bytes"} {
		if !strings.Contains(body, "# TYPE "+series+" gauge\n") || strings.Count(body, "\n"+series+" ") != 1 || strings.Contains(body, "\n"+series+" 0\n") {
			t.Fatalf("missing live runtime gauge %s", series)
		}
	}
	for _, want := range []string{
		`http_requests_total{method="GET",route="/health",status="200"} 1`,
		`http_request_duration_seconds_bucket{method="GET",route="/health",status="200",le="0.05"} 1`,
		`http_request_duration_seconds_count{method="GET",route="/health",status="200"} 1`,
		`chat_proxy_openclaw_ws_connections_active 1`,
		`chat_proxy_openclaw_ws_handshakes_total{outcome="ok"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in metrics:\n%s", want, body)
		}
	}
}
