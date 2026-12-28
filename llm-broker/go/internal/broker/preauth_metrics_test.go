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

func TestTokenKeyedPreAuthRateLimiting(t *testing.T) {
	const vmBridgeIP = "10.42.0.9:51234"
	const otherIP = "10.42.0.10:51234"

	t.Run("invalid auth flood on Token A does not block uncached valid Token B or Token C on same vm-bridge IP", func(t *testing.T) {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-ok","model":"claude-haiku-4-5","usage":{"input_tokens":5,"output_tokens":5}}`)
		})
		h, _, _, cleanup := testBrokerEnv(t, upstream, nil)
		defer cleanup()

		// Token A sends 35 invalid requests (exceeds defaultPreAuthInvalidCapacity = 30).
		var got429 bool
		for i := 0; i < 35; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
			req.Header.Set("Authorization", "Bearer ogk_gwA_badtoken")
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = vmBridgeIP
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if i < 30 && rec.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d for Token A: got %d, want 401", i+1, rec.Code)
			}
			if i >= 30 {
				if rec.Code != http.StatusTooManyRequests {
					t.Fatalf("attempt %d for Token A: got %d, want 429", i+1, rec.Code)
				}
				if rec.Header().Get("Retry-After") == "" {
					t.Fatalf("attempt %d for Token A: missing Retry-After header", i+1)
				}
				got429 = true
			}
		}
		if !got429 {
			t.Fatal("expected Token A to trigger 429 after 30 invalid attempts")
		}

		// Valid uncached Token B on the exact same vm-bridge RemoteAddr must still succeed.
		reqB := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
		reqB.Header.Set("Authorization", "Bearer ogk_gw1_tok")
		reqB.Header.Set("Content-Type", "application/json")
		reqB.RemoteAddr = vmBridgeIP
		recB := httptest.NewRecorder()
		h.ServeHTTP(recB, reqB)
		if recB.Code != http.StatusOK {
			t.Fatalf("valid uncached Token B on shared vm-bridge IP got %d (%s), want 200", recB.Code, recB.Body.String())
		}

		// Another distinct invalid Token C on the same vm-bridge IP must receive 401 (not Token A's 429).
		reqC := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
		reqC.Header.Set("Authorization", "Bearer ogk_gw1_otherbad")
		reqC.Header.Set("Content-Type", "application/json")
		reqC.RemoteAddr = vmBridgeIP
		recC := httptest.NewRecorder()
		h.ServeHTTP(recC, reqC)
		if recC.Code != http.StatusUnauthorized {
			t.Fatalf("distinct invalid Token C on shared vm-bridge IP got %d, want 401", recC.Code)
		}
	})

	t.Run("ipRequestBucket exhaustion on Token A does not block Token B on same vm-bridge IP", func(t *testing.T) {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-ok","model":"claude-haiku-4-5","usage":{"input_tokens":5,"output_tokens":5}}`)
		})
		h, _, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
			owner := "u1"
			tokens.PutToken("ogk_gw1_tokA", model.ModelBrokerTokenRecord{
				GatewayID:  "gw1",
				Provider:   model.ProviderAnthropic,
				Purpose:    model.PurposeModel,
				OwnerUID:   &owner,
				SecretName: "agent-model-token",
			})
			deps.PreAuthRateLimit = &PreAuthRateLimitConfig{
				Capacity:               5,
				RefillPerSecond:        0.01,
				InvalidCapacity:        30,
				InvalidRefillPerSecond: 1,
			}
		})
		defer cleanup()

		for i := 0; i < 5; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
			req.Header.Set("Authorization", "Bearer ogk_gw1_tokA")
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = vmBridgeIP
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("Token A request %d got %d, want 200", i+1, rec.Code)
			}
		}

		// 6th request from Token A must be rate-limited.
		reqA6 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
		reqA6.Header.Set("Authorization", "Bearer ogk_gw1_tokA")
		reqA6.Header.Set("Content-Type", "application/json")
		reqA6.RemoteAddr = vmBridgeIP
		recA6 := httptest.NewRecorder()
		h.ServeHTTP(recA6, reqA6)
		if recA6.Code != http.StatusTooManyRequests {
			t.Fatalf("Token A 6th request got %d, want 429", recA6.Code)
		}

		// Token B on the exact same vm-bridge IP must still succeed.
		reqB := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
		reqB.Header.Set("Authorization", "Bearer ogk_gw1_tok")
		reqB.Header.Set("Content-Type", "application/json")
		reqB.RemoteAddr = vmBridgeIP
		recB := httptest.NewRecorder()
		h.ServeHTTP(recB, reqB)
		if recB.Code != http.StatusOK {
			t.Fatalf("Token B on shared vm-bridge IP got %d (%s), want 200", recB.Code, recB.Body.String())
		}
	})

	t.Run("requests without a token fall back to clientIPKey", func(t *testing.T) {
		h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), nil)
		defer cleanup()

		for i := 0; i < 31; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = vmBridgeIP
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			want := http.StatusUnauthorized
			if i == 30 {
				want = http.StatusTooManyRequests
			}
			if rec.Code != want {
				t.Fatalf("no-token attempt %d got %d, want %d", i+1, rec.Code, want)
			}
		}

		// Different IP without a token still gets 401.
		reqOther := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
		reqOther.Header.Set("Content-Type", "application/json")
		reqOther.RemoteAddr = otherIP
		recOther := httptest.NewRecorder()
		h.ServeHTTP(recOther, reqOther)
		if recOther.Code != http.StatusUnauthorized {
			t.Fatalf("no-token request from other IP got %d, want 401", recOther.Code)
		}
	})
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
