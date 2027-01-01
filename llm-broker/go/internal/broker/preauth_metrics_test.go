package broker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
