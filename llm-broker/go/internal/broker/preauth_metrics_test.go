package broker

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func TestPreAuthRequestLimit(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg-ok","model":"claude-haiku-4-5","usage":{"input_tokens":5,"output_tokens":5}}`)
	})
	h, _, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		tokens.PutToken("ogk_gw1_second", model.ModelBrokerTokenRecord{
			GatewayID: "gw1", Provider: model.ProviderAnthropic, Purpose: model.PurposeModel,
			OwnerUID: strPtr("u1"), SecretName: "agent-model-token",
		})
		deps.PreAuthRateLimit = &PreAuthRateLimitConfig{Capacity: 2, RefillPerSecond: 1, InvalidCapacity: 30, InvalidRefillPerSecond: 1}
	})
	defer cleanup()

	send := func(addr, token string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messageFixture))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want || want == 429 && rec.Header().Get("Retry-After") == "" {
			t.Fatalf("%s: got %d (%s), want %d", addr, rec.Code, rec.Body.String(), want)
		}
	}

	const bridge = "10.42.0.9:51234"
	const other = "10.42.0.10:51234"
	send(other, testToken, 200)
	send(other, "ogk_gw1_second", 200)
	send(bridge, "ogk_gw1_bad1", 401)
	send(bridge, "ogk_gw2_bad2", 401)
	send("10.42.0.9:51235", "ogk_gw3_bad3", 429)
	send(bridge, testToken, 200)
	send(bridge, testToken, 200)
	send(bridge, testToken, 429)
	send(bridge, "ogk_gw1_second", 200)
}

func TestUpstreamLatencyHistogramObserved(t *testing.T) {
	var failUpstream atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failUpstream.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"overloaded"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg-lat-1","model":"claude-haiku-4-5","usage":{"input_tokens":10,"output_tokens":5}}`)
	})

	h, _, _, cleanup := testBrokerEnv(t, upstream, nil)
	defer cleanup()

	for i := 0; i < 2; i++ {
		if i == 1 {
			failUpstream.Store(true)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"call-%d"}]}`, i)))
		req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusOK
		if i == 1 {
			want = http.StatusServiceUnavailable
		}
		if rec.Code != want {
			t.Fatalf("call %d got status %d, want %d", i, rec.Code, want)
		}
	}

	mRec := httptest.NewRecorder()
	h.ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", mRec.Code)
	}
	body := mRec.Body.String()
	for _, want := range []string{
		"# TYPE llm_broker_upstream_ttfb_seconds histogram",
		`llm_broker_upstream_ttfb_seconds_bucket{provider="anthropic",status_class="2xx",le="+Inf"} 1`,
		`llm_broker_upstream_ttfb_seconds_count{provider="anthropic",status_class="2xx"} 1`,
		`llm_broker_upstream_ttfb_seconds_bucket{provider="anthropic",status_class="5xx",le="+Inf"} 1`,
		`llm_broker_upstream_ttfb_seconds_count{provider="anthropic",status_class="5xx"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics output missing %q:\n%s", want, body)
		}
	}
}
