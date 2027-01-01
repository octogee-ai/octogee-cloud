package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	haiku       = "claude-haiku-4-5@20251001"
	gemini      = "google/gemini-3.1-flash-lite"
	vertexRates = `{"inputPerMTok":1,"outputPerMTok":5,"cacheReadPerMTok":0.1,"cacheWrite5mPerMTok":1.25,"cacheWrite1hPerMTok":2}`
)

func TestVertexConfiguration(t *testing.T) {
	for _, tc := range []struct{ enabled, project, location, prices, want string }{
		{"", "", "", "", "disabled"}, {"false", "", "", "", "disabled"},
		{"true", " ", "", "", VertexProjectIDEnv}, {"true", "project", "", "", VertexModelPricesEnv},
		{"true", "project", "", "{", VertexModelPricesEnv}, {"true", "project", "", "{}", "at least one"},
		{"true", "project", "", `{"m":{"inputPerMTok":-1}}`, "inputPerMTok"},
		{"true", "project", "", `{"m":` + strings.Replace(vertexRates, `,"cacheWrite1hPerMTok":2`, "", 1) + `}`, "cacheWrite1hPerMTok"},
		{"true", "project", "", `{"m":` + vertexRates + `}`, "global"},
		{"true", "project", " us-east5 ", `{"m":` + vertexRates + `}`, "us-east5"},
	} {
		env := map[string]string{VertexEnabledEnv: tc.enabled, VertexProjectIDEnv: tc.project, VertexLocationEnv: tc.location, VertexModelPricesEnv: tc.prices}
		cfg, err := VertexProviderConfigFromEnv(func(key string) string { return env[key] })
		if tc.want == "disabled" && err == nil && cfg == nil {
			continue
		}
		if err != nil && strings.Contains(err.Error(), tc.want) {
			continue
		}
		if err == nil && cfg != nil && cfg.Location == tc.want && cfg.ProjectID == "project" && cfg.Prices["m"].CacheWrite1hPerMTok == 2 {
			continue
		}
		t.Errorf("wanted %s, got %+v, %v", tc.want, cfg, err)
	}
}

func TestVertexMalformedRequests(t *testing.T) {
	for _, body := range []string{"nope", `{"messages":[]}`, `{"model":"gpt-5.4-mini"}`} {
		if _, err := TranslateVertexMessagesRequest([]byte(body), ""); err == nil {
			t.Error("accepted messages", body)
		}
		if _, err := TranslateVertexChatCompletionsRequest([]byte(body)); err == nil {
			t.Error("accepted chat", body)
		}
	}
}

func TestVertexProtocolAndPrice(t *testing.T) {
	for _, tc := range []struct{ ref, api, want string }{
		{"vertex/claude-haiku-4-5", "", haiku}, {"claude-haiku-4-5", "", haiku}, {haiku, "", haiku},
		{"claude-sonnet-5", "", "claude-sonnet-5"}, {"vertex/gemini-3.1-flash-lite", "", gemini}, {"gemini-3.1-flash-lite", "openai-completions", gemini},
		{gemini, "openai-completions", gemini}, {"gemini-3.1-flash-lite", "anthropic-messages", ""}, {"claude-sonnet-5", "openai-completions", ""},
		{"gpt-5.4-mini", "", ""}, {"anthropic/claude-haiku-4-5", "", ""},
	} {
		if got := ResolveVertexModel(tc.ref, tc.api); got != tc.want {
			t.Errorf("%q %q: %q", tc.ref, tc.api, got)
		}
	}
	for _, tc := range []struct{ location, base, host string }{
		{"global", "", "https://aiplatform.googleapis.com"}, {"us-east5", "", "https://us-east5-aiplatform.googleapis.com"}, {"global", "https://fixture.invalid/", "https://fixture.invalid"},
	} {
		cfg := VertexProviderConfig{ProjectID: "project", Location: tc.location, BaseURL: tc.base}
		root := tc.host + "/v1/projects/project/locations/" + tc.location
		if got := VertexOpenAIUpstreamURL(cfg); got != root+"/endpoints/openapi/chat/completions" {
			t.Error(got)
		}
		for stream, verb := range map[bool]string{true: "streamRawPredict", false: "rawPredict"} {
			if got := VertexUpstreamURL(cfg, haiku, stream); got != root+"/publishers/anthropic/models/"+haiku+":"+verb {
				t.Error(got)
			}
		}
	}
	var rates any
	if err := json.Unmarshal([]byte(`{"m":`+vertexRates[:len(vertexRates)-1]+`,"longContext":{"aboveInputTokens":100000,"inputPerMTok":2,"outputPerMTok":10,"cacheReadPerMTok":0.2,"cacheWrite5mPerMTok":2.5,"cacheWrite1hPerMTok":4}}}`), &rates); err != nil {
		t.Fatal(err)
	}
	prices, err := ParseVertexModelPrices(rates)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ read, want float64 }{{40000, 0.104}, {50000, 0.105}, {60000, 0.212}} {
		got, err := ComputeVertexCost(prices, "m", model.AnthropicTokenUsage{InputTokens: 50000, OutputTokens: 10000, CacheReadInputTokens: tc.read}, "5m")
		if err != nil || math.Abs(got.Total-tc.want) > 1e-10 {
			t.Errorf("tier price %+v %v", got, err)
		}
	}
	if _, err := ComputeVertexCost(prices, "unpriced", model.AnthropicTokenUsage{}, "5m"); err == nil {
		t.Error("accepted missing price")
	}
	prices[haiku] = VertexModelPrice{VertexModelRates: prices["m"].VertexModelRates}
	prices["claude-sonnet-5"] = VertexModelPrice{VertexModelRates: prices["m"].LongContext.VertexModelRates}
	prices[gemini] = VertexModelPrice{}
	usage := model.AnthropicTokenUsage{InputTokens: 1e6, OutputTokens: 2e5, CacheCreationInputTokens: 4e5, CacheReadInputTokens: 2e6}
	got, err := ComputeVertexCost(prices, haiku, usage, "5m")
	if err != nil || got != (VertexUsageCost{1, 1, 0.2, 0.5, 2.7, "vertex:" + haiku}) {
		t.Error(got, err)
	}
	got, err = ComputeVertexCost(prices, "claude-sonnet-5", model.AnthropicTokenUsage{CacheCreationInputTokens: 500000}, "1h")
	if err != nil || got.CacheWrite != 2 || got.Total != 2 {
		t.Error(got, err)
	}
	list := VertexModelsList(prices)
	if list.Object != "list" || !reflect.DeepEqual(list.Data, []VertexModelListItem{{"claude-sonnet-5", "model", 0, "anthropic"}, {"claude-haiku-4-5", "model", 0, "anthropic"}, {"gemini-3.1-flash-lite", "model", 0, "google"}}) {
		t.Errorf("models: %+v", list)
	}
}

func brokerCall(h http.Handler, path, token, body string) *httptest.ResponseRecorder {
	header := http.Header{"Content-Type": {"application/json"}}
	if token != "" {
		header.Set("x-api-key", token)
	}
	if path == "/v1/messages" {
		header.Set("anthropic-beta", "one, two, ")
	}
	return sendToBroker(h, path, body, header)
}

func bearerCall(h http.Handler, path, token, body string) *httptest.ResponseRecorder {
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		header.Set("Content-Type", "application/json")
	}
	return sendToBroker(h, path, body, header)
}

type brokerCaller func(h http.Handler, path, token, body string) *httptest.ResponseRecorder

func withEachCredential(t *testing.T, test func(*testing.T, brokerCaller)) {
	t.Helper()
	for name, call := range map[string]brokerCaller{"API key": brokerCall, "bearer token": bearerCall} {
		t.Run(name, func(t *testing.T) { test(t, call) })
	}
}

func sendToBroker(h http.Handler, path, body string, header http.Header) *httptest.ResponseRecorder {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header = header
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func vertexFixture() *VertexBrokerConfig {
	return &VertexBrokerConfig{VertexProviderConfig: VertexProviderConfig{
		ProjectID: "project", Location: "global", BaseURL: "http://vertex.pipe",
		Prices: VertexModelPriceTable{
			haiku:                           {VertexModelRates: VertexModelRates{1, 5, 0.1, 1.25, 2}},
			"claude-sonnet-5":               {VertexModelRates: VertexModelRates{2, 10, 0.2, 2.5, 4}},
			gemini:                          {VertexModelRates: VertexModelRates{0.25, 1.5, 0.025, 0, 0}},
			"google/gemini-3.5-flash":       {VertexModelRates: VertexModelRates{1.5, 9, 0.15, 0, 0}},
			"google/gemini-3.1-pro-preview": {VertexModelRates: VertexModelRates{2, 12, 0.2, 0, 0}, LongContext: &VertexLongContextRates{VertexModelRates{4, 18, 0.4, 0, 0}, 200000}},
		}}, AccessToken: func(context.Context) (string, error) { return "fixture", nil }}
}

func TestVertexMeteredRoutes(t *testing.T) {
	const chat = "/v1/chat/completions"
	const messages = "/v1/messages"
	type sent struct {
		path string
		body map[string]any
	}
	for _, tc := range []struct {
		name, path, body, reply, modelID   string
		input, output, read, written, cost float64
		stream                             bool
	}{
		{"messages", messages, `{"model":"vertex/claude-sonnet-5","messages":[],"max_tokens":8}`, `{"id":"msg","model":"claude-sonnet-5","usage":{"input_tokens":1000000,"output_tokens":100000,"cache_creation_input_tokens":200000,"cache_read_input_tokens":500000}}`, "claude-sonnet-5", 1e6, 1e5, 5e5, 2e5, 3.6, false},
		{"messages SSE", messages, `{"model":"claude-haiku-4-5","messages":[],"system":[{"type":"text","text":"rules","cache_control":{"type":"ephemeral","ttl":"1h"}}],"stream":true}`,
			`event: message_start
data: {"type":"message_start","message":{"id":"msg","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":100000,"cache_creation_input_tokens":400000}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":200000}}

`, haiku, 1e5, 2e5, 0, 4e5, 1.9, true},
		{"reasoning plus completion", chat, `{"model":"gemini-3.1-pro-preview","messages":[]}`, `{"id":"msg","model":"google/gemini-3.1-pro-preview","usage":{"prompt_tokens":250000,"prompt_tokens_details":{"cached_tokens":50000},"completion_tokens":10000,"completion_tokens_details":{"reasoning_tokens":90000},"total_tokens":350000}}`, "google/gemini-3.1-pro-preview", 2e5, 1e5, 5e4, 0, 2.62, false},
		{"reasoning included", chat, `{"model":"gemini-3.1-flash-lite","messages":[]}`, `{"id":"msg","model":"google/gemini-3.1-flash-lite","usage":{"prompt_tokens":1000,"completion_tokens":400,"completion_tokens_details":{"reasoning_tokens":300},"total_tokens":1400}}`, gemini, 1000, 400, 0, 0, 0.00085, false},
		{"reasoning SSE", chat, `{"model":"gemini-3.5-flash","stream":true,"messages":[],"reasoning_effort":"high","stream_options":{"x":true}}`,
			`data: {"id":"msg","model":"google/gemini-3.5-flash","usage":{"prompt_tokens":200000,"prompt_tokens_details":{"cached_tokens":100000},"completion_tokens_details":{"reasoning_tokens":50000},"total_tokens":250000}}

data: [DONE]

`, "google/gemini-3.5-flash", 100000, 50000, 100000, 0, 0.615, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := make(chan sent, 1)
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Api-Key")+r.Header.Get("Anthropic-Version")+r.Header.Get("Anthropic-Beta") != "" {
					t.Error("incorrect provider headers")
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				observed <- sent{r.URL.Path, body}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, tc.reply)
			})
			h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
				d.Vertex = vertexFixture()
				owner := "u1"
				tokens.PutToken("ogk_gw1_v", model.ModelBrokerTokenRecord{Provider: model.ProviderVertex, Purpose: model.PurposeModel, OwnerUID: &owner, GatewayID: "gw1", SecretName: "agent-model-token"})
			})
			defer cleanup()
			w := brokerCall(h, tc.path, "ogk_gw1_v", tc.body)
			if w.Code != 200 || w.Body.String() != tc.reply || len(observed) != 1 {
				t.Fatalf("relay %d: %s", w.Code, w.Body.String())
			}
			got := <-observed
			var want map[string]any
			_ = json.Unmarshal([]byte(tc.body), &want)
			path := "/v1/projects/project/locations/global/"
			if tc.path == messages {
				delete(want, "model")
				want["anthropic_beta"] = []any{"one", "two"}
				want["anthropic_version"] = "vertex-2023-10-16"
				path += "publishers/anthropic/models/" + tc.modelID + ":"
				if tc.stream {
					path += "streamRawPredict"
				} else {
					path += "rawPredict"
				}
			} else {
				path += "endpoints/openapi/chat/completions"
				want["model"] = tc.modelID
				if tc.stream {
					want["stream_options"] = map[string]any{"include_usage": true, "x": true}
				}
			}
			if got.path != path || !reflect.DeepEqual(got.body, want) {
				t.Errorf("request: %+v", got)
			}
			page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 10})
			if err != nil || len(page.Events) != 1 {
				t.Fatalf("events=%d: %v", len(page.Events), err)
			}
			e := page.Events[0].Event
			usage := e["usage"].(map[string]any)
			pricing := e["pricing"].(map[string]any)
			if e["model"] != tc.modelID || e["upstreamId"] != "msg" || e["ownerUid"] != "u1" || e["path"] != tc.path || pricing["source"] != "provider_reported" || (tc.stream && tc.path == messages && pricing["cacheWriteTtl"] != "1h") || math.Abs(e["costUsd"].(float64)-tc.cost) > 1e-9 {
				t.Errorf("missing attribution or incorrect price for %s (%v)", tc.name, pricing)
			}
			if usage["inputTokens"] != tc.input || usage["outputTokens"] != tc.output || usage["cacheReadInputTokens"] != tc.read || usage["cacheCreationInputTokens"] != tc.written || e["totalTokens"] != tc.input+tc.output+tc.read+tc.written {
				t.Errorf("model=%v upstream=%v usage=%v total=%v price=%v cost=%v", e["model"], e["upstreamId"], usage, e["totalTokens"], pricing, e["costUsd"])
			}
		})
	}
}

func TestVertexLocalCatalogAndErrors(t *testing.T) {
	for _, mode := range []string{"configured", "unavailable", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			var calls, meterErrors int
			h, _, _, cleanup := testBrokerEnv(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") }), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
				d.OnMeteringError = func(error) { meterErrors++ }
				if mode != "disabled" {
					d.Vertex = vertexFixture()
					d.Vertex.AccessToken = func(context.Context) (string, error) {
						calls++
						if mode == "unavailable" {
							return "", errors.New("unavailable")
						}
						return "fixture", nil
					}
				}
				owner := "u1"
				tokens.PutToken("ogk_gw1_v", model.ModelBrokerTokenRecord{Provider: model.ProviderVertex, Purpose: model.PurposeModel, OwnerUID: &owner, GatewayID: "gw1", SecretName: "agent-model-token"})
			})
			defer cleanup()
			call := func(path, body string, code int, want string) string {
				t.Helper()
				w := brokerCall(h, path, "ogk_gw1_v", body)
				if w.Code != code || !strings.Contains(w.Body.String(), want) {
					t.Errorf("%s: %d %.160s, want %d %q", path, w.Code, w.Body.String(), code, want)
				}
				return w.Body.String()
			}
			if mode != "configured" {
				call("/v1/messages", `{"model":"claude-sonnet-5","messages":[]}`, 503, "vertex upstream is not configured")
				if mode == "unavailable" && (calls != 1 || meterErrors != 1) {
					t.Error("missing token failure signal")
				}
				return
			}
			call("/healthz", "", 200, `"vertex":true`)
			cat := call("/v1/catalog", "", 200, "vertex/claude-sonnet-5")
			if !strings.Contains(cat, "vertex/gemini-3.1-flash-lite") {
				t.Error("missing Gemini")
			}

			if calls != 0 {
				t.Error("catalog requires cloud token")
			}
			call("/v1/models", "", 200, "claude-haiku-4-5")
			call("/v1/responses", `{"model":"gemini-3.1-flash-lite"}`, 404, "")
			for _, tc := range []struct {
				path, name string
				code       int
			}{
				{"/v1/messages", "gemini-3.1-flash-lite", 400}, {"/v1/chat/completions", "claude-sonnet-5", 400}, {"/v1/messages", "gpt-5.4-mini", 400}, {"/v1/messages", "claude-opus-5", 503}, {"/v1/chat/completions", "gemini-3.8-flash", 503},
			} {
				call(tc.path, `{"model":"`+tc.name+`","messages":[]}`, tc.code, tc.name)
			}
			if meterErrors != 2 {
				t.Errorf("meter errors: %d", meterErrors)
			}
		})
	}
}

func TestVertexCatalogModelsReachServedRoutes(t *testing.T) {
	h, _, _, cleanup := testBrokerEnv(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") }), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
		d.Vertex = vertexFixture()
		d.Vertex.Prices = VertexModelPriceTable{}
		owner := "u1"
		tokens.PutToken("ogk_gw1_v", model.ModelBrokerTokenRecord{Provider: model.ProviderVertex, Purpose: model.PurposeModel, OwnerUID: &owner, GatewayID: "gw1", SecretName: "agent-model-token"})
	})
	defer cleanup()
	routes := map[string]string{"anthropic-messages": "/v1/messages", "openai-completions": "/v1/chat/completions"}
	entries := ModelCatalogForProvider("vertex")
	if len(entries) == 0 {
		t.Fatal("empty Vertex catalog")
	}
	for _, entry := range entries {
		route, known := routes[entry.API]
		if !known {
			t.Errorf("%s: API %q has no broker route", entry.ID, entry.API)
			continue
		}
		id := strings.TrimPrefix(entry.ID, "vertex/")
		w := brokerCall(h, route, "ogk_gw1_v", `{"model":"`+id+`","messages":[],"max_tokens":8}`)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), id) {
			t.Errorf("%s on %s: %d %.160s, want the unpriced-model refusal", id, route, w.Code, w.Body.String())
		}
	}
}

func TestRefusedEndpointIsLoggedWithoutCallerText(t *testing.T) {
	type entry struct {
		msg    string
		fields map[string]any
	}
	var logged []entry
	h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
		d.Log = func(msg string, fields map[string]any) { logged = append(logged, entry{msg, fields}) }
		owner := "u1"
		tokens.PutToken("ogk_gw1_v", model.ModelBrokerTokenRecord{Provider: model.ProviderVertex, Purpose: model.PurposeModel, OwnerUID: &owner, GatewayID: "gw1", SecretName: "agent-model-token"})
	})
	defer cleanup()
	for _, tc := range []struct {
		path, shape string
		provider    any
	}{
		{"/chat/completions", "/chat/completions", nil},
		{"/v1/v1/messages", "/v1/v1/messages", nil},
		{"/v1/secret-path-text/messages", "/v1/*/messages", nil},
		{"/" + strings.Repeat("secret-path-text/", 40), "/*/*/*/*/*/*/...", nil},
		{"/v1/responses", "/v1/responses", "vertex"},
	} {
		logged = nil
		w := brokerCall(h, tc.path+"?q=secret-query", "ogk_gw1_v", `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"secret-prompt"}]}`)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "unsupported LLM broker endpoint") {
			t.Errorf("%s: %d %s", tc.shape, w.Code, w.Body.String())
		}
		if len(logged) != 1 || logged[0].msg != "llm-broker endpoint refused" {
			t.Errorf("%s: logged %v, want one refusal line", tc.shape, logged)
			continue
		}
		if got := logged[0].fields; got["pathShape"] != tc.shape || got["method"] != "POST" || got["provider"] != tc.provider {
			t.Errorf("%s: fields %v", tc.shape, got)
		}
		if line := fmt.Sprint(logged); strings.Contains(line, "secret") || strings.Contains(line, "ogk_") {
			t.Errorf("%s: caller text reached the log: %s", tc.shape, line)
		}
	}
	logged = nil
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("SECRET-METHOD", "/chat/completions", nil))
	if len(logged) != 1 || logged[0].fields["method"] != "*" {
		t.Errorf("unknown method: logged %v, want one line with method *", logged)
	}
}

func TestRepeatedRefusalsKeepTheir404WithBoundedLogs(t *testing.T) {
	nowMs := int64(1_800_000_000_000)
	logged := 0
	h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
		d.Now = func() int64 { return nowMs }
		d.Log = func(string, map[string]any) { logged++ }
	})
	defer cleanup()
	refuse := func(remoteAddr, path string, times int) int {
		before := logged
		for range times {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			r.RemoteAddr = remoteAddr
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "unsupported LLM broker endpoint") {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
			}
		}
		return logged - before
	}
	if got := refuse("10.0.0.1:1", "/chat/completions", 5_000); got != refusalLogsPerMinute {
		t.Errorf("unversioned path: %d log lines, want %d", got, refusalLogsPerMinute)
	}
	if got := refuse("10.0.0.1:2", "/v1/unknown", 100); got != 0 {
		t.Errorf("same client on another path: %d log lines, want 0", got)
	}
	if got := refuse("10.0.0.2:1", "/chat/completions", 1); got != 1 {
		t.Errorf("another client: %d log lines, want 1", got)
	}
	nowMs += 60_000
	if got := refuse("10.0.0.1:1", "/chat/completions", 1); got != 1 {
		t.Errorf("next minute: %d log lines, want 1", got)
	}
}
