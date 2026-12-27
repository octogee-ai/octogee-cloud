package broker

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	chatContentChunk = `data: {"id":"chat-1","model":"gpt-5.4-mini","choices":[{"index":0,"delta":{"content":"` + "fixture-reply" + `"}}]}` + "\n\n"
	chatUsageChunk   = `data: {"id":"chat-1","model":"gpt-5.4-mini","choices":[],"usage":{"prompt_tokens":1200,"completion_tokens":300,"total_tokens":1500}}` + "\n\n"
	chatDoneChunk    = "data: [DONE]\n\n"
)

type warning struct {
	msg    string
	fields map[string]any
}

func chatUsageEnv(t *testing.T, provider model.ModelBrokerProvider, reply func(body map[string]any) (string, string)) (*BrokerHandler, *pgstore.InMemoryUsageLedger, *[]map[string]any, *[]warning, func()) {
	t.Helper()
	var forwarded []map[string]any
	var warnings []warning
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("forwarded body: %v", err)
		}
		forwarded = append(forwarded, body)
		contentType, payload := reply(body)
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, payload)
	})
	h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
		tokens.PutToken(testToken, model.ModelBrokerTokenRecord{GatewayID: "gw1", OwnerUID: strPtr("u1"), Provider: provider, Purpose: model.PurposeModel, SecretName: "agent-model-token"})
		d.Warn = func(msg string, fields map[string]any) { warnings = append(warnings, warning{msg, fields}) }
	})
	return h, ledger, &forwarded, &warnings, cleanup
}

func onlyUsageEvent(t *testing.T, ledger *pgstore.InMemoryUsageLedger) map[string]any {
	t.Helper()
	page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 10})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("usage events = %d, err %v", len(page.Events), err)
	}
	return page.Events[0].Event
}

func TestStreamedChatCompletionsRequestUsage(t *testing.T) {
	for _, tc := range []struct {
		name, body        string
		wantStreamOptions map[string]any
	}{
		{"no stream options", `{"model":"gpt-5.4-mini","stream":true,"messages":[{"role":"user","content":"fixture-prompt"}]}`, map[string]any{"include_usage": true}},
		{"usage declined", `{"model":"gpt-5.4-mini","stream":true,"stream_options":{"include_usage":false,"include_obfuscation":false},"messages":[]}`, map[string]any{"include_usage": true, "include_obfuscation": false}},
		{"null stream options", `{"model":"gpt-5.4-mini","stream":true,"stream_options":null,"messages":[]}`, map[string]any{"include_usage": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ledger, forwarded, warnings, cleanup := chatUsageEnv(t, model.ProviderOpenAI, func(body map[string]any) (string, string) {
				reply := chatContentChunk
				if opts, _ := body["stream_options"].(map[string]any); opts["include_usage"] == true {
					reply += chatUsageChunk
				}
				return "text/event-stream", reply + chatDoneChunk
			})
			defer cleanup()
			w := brokerCall(h, chatCompletionsPath, testToken, tc.body)
			if w.Code != 200 || len(*forwarded) != 1 {
				t.Fatalf("status %d, forwarded %d", w.Code, len(*forwarded))
			}
			var original map[string]any
			_ = json.Unmarshal([]byte(tc.body), &original)
			original["stream_options"] = tc.wantStreamOptions
			if !reflect.DeepEqual((*forwarded)[0], original) {
				t.Errorf("forwarded %v", (*forwarded)[0])
			}
			if w.Body.String() != chatContentChunk+chatUsageChunk+chatDoneChunk {
				t.Errorf("relayed %q", w.Body.String())
			}
			e := onlyUsageEvent(t, ledger)
			usage := e["usage"].(map[string]any)
			if usage["inputTokens"] != float64(1200) || usage["outputTokens"] != float64(300) || e["upstreamId"] != "chat-1" || e["model"] != "gpt-5.4-mini" {
				t.Errorf("usage event %v", e)
			}
			if len(*warnings) != 0 {
				t.Errorf("warnings %v", *warnings)
			}
		})
	}
}

func TestCompletedResponseWithoutUsageRecordsEstimate(t *testing.T) {
	prompt := strings.Repeat("p", 4000)
	for _, tc := range []struct {
		name                    string
		provider                model.ModelBrokerProvider
		path, body, ct, reply   string
		minInput, minOutput     float64
		wantModel, wantUpstream string
	}{
		{"openai stream", model.ProviderOpenAI, chatCompletionsPath, `{"model":"gpt-5.4-mini","stream":true,"messages":[{"role":"user","content":"` + prompt + `"}]}`,
			"text/event-stream", `data: {"id":"chat-2","model":"gpt-5.4-mini","choices":[{"delta":{"content":"` + strings.Repeat("r", 800) + `"}}]}` + "\n\n" + chatDoneChunk, 1000, 200, "gpt-5.4-mini", "chat-2"},
		{"openrouter stream", model.ProviderOpenRouter, chatCompletionsPath, `{"model":"z-ai/glm-5.2","stream":true,"messages":[{"role":"user","content":"` + prompt + `"}]}`,
			"text/event-stream", `data: {"id":"or-2","model":"z-ai/glm-5.2","choices":[{"delta":{"content":"` + strings.Repeat("r", 800) + `"}}]}` + "\n\n" + chatDoneChunk, 1000, 200, "z-ai/glm-5.2", "or-2"},
		{"anthropic stream", model.ProviderAnthropic, "/v1/messages", `{"model":"claude-sonnet-4-6","stream":true,"messages":[{"role":"user","content":"` + prompt + `"}]}`,
			"text/event-stream", `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"` + strings.Repeat("r", 800) + `"}}` + "\n\n", 1000, 200, "claude-sonnet-4-6", ""},
		{"openai buffered", model.ProviderOpenAI, chatCompletionsPath, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"` + prompt + `"}]}`,
			"application/json", `{"id":"chat-3","model":"gpt-5.4-mini","choices":[{"message":{"content":"` + strings.Repeat("r", 800) + `"}}]}`, 1000, 200, "gpt-5.4-mini", "chat-3"},
		{"anthropic buffered", model.ProviderAnthropic, "/v1/messages", `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"` + prompt + `"}]}`,
			"text/plain", strings.Repeat("r", 800), 1000, 200, "claude-sonnet-4-6", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ledger, _, warnings, cleanup := chatUsageEnv(t, tc.provider, func(map[string]any) (string, string) { return tc.ct, tc.reply })
			defer cleanup()
			w := brokerCall(h, tc.path, testToken, tc.body)
			if w.Code != 200 || w.Body.String() != tc.reply {
				t.Fatalf("status %d", w.Code)
			}
			e := onlyUsageEvent(t, ledger)
			usage := e["usage"].(map[string]any)
			if usage["inputTokens"].(float64) < tc.minInput || usage["outputTokens"].(float64) < tc.minOutput || e["costUsd"].(float64) <= 0 || e["model"] != tc.wantModel {
				t.Errorf("estimate %v cost %v model %v", usage, e["costUsd"], e["model"])
			}
			if tc.wantUpstream != "" && e["upstreamId"] != tc.wantUpstream {
				t.Errorf("upstream id %v", e["upstreamId"])
			}
			if len(*warnings) != 1 {
				t.Fatalf("warnings %v", *warnings)
			}
			got := (*warnings)[0]
			if got.msg != "llm-broker usage missing from provider response" || got.fields["provider"] != string(tc.provider) || got.fields["model"] != tc.wantModel || got.fields["path"] != tc.path || got.fields["requestId"] == nil {
				t.Errorf("warning %+v", got)
			}
			data, _ := json.Marshal(got.fields)
			if strings.Contains(string(data), prompt) || strings.Contains(string(data), "rrrr") || strings.Contains(string(data), testToken) {
				t.Error("warning carries content")
			}
		})
	}
}

func TestChatCompletionsRequestRewriteLeavesOtherPathsAlone(t *testing.T) {
	t.Run("openai non-streamed", func(t *testing.T) {
		body := `{"model":"gpt-5.4-mini","seed":12345678901234567890,"messages":[]}`
		var raw []byte
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chat-4","model":"gpt-5.4-mini","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		})
		h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
			tokens.PutToken(testToken, model.ModelBrokerTokenRecord{GatewayID: "gw1", OwnerUID: strPtr("u1"), Provider: model.ProviderOpenAI, Purpose: model.PurposeModel, SecretName: "agent-model-token"})
		})
		defer cleanup()
		if w := brokerCall(h, chatCompletionsPath, testToken, body); w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
		if string(raw) != body {
			t.Errorf("forwarded %s", raw)
		}
		usage := onlyUsageEvent(t, ledger)["usage"].(map[string]any)
		if usage["inputTokens"] != float64(10) || usage["outputTokens"] != float64(5) {
			t.Errorf("usage %v", usage)
		}
	})
	t.Run("openrouter streamed", func(t *testing.T) {
		h, ledger, forwarded, warnings, cleanup := chatUsageEnv(t, model.ProviderOpenRouter, func(map[string]any) (string, string) {
			return "text/event-stream", `data: {"id":"or-1","model":"z-ai/glm-5.2","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"cost":0.5}}` + "\n\n" + chatDoneChunk
		})
		defer cleanup()
		if w := brokerCall(h, chatCompletionsPath, testToken, `{"model":"z-ai/glm-5.2","stream":true,"seed":12345678901234567890,"messages":[]}`); w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
		want := map[string]any{"model": "z-ai/glm-5.2", "stream": true, "seed": 12345678901234567890.0, "messages": []any{}, "usage": map[string]any{"include": true}}
		if !reflect.DeepEqual((*forwarded)[0], want) {
			t.Errorf("forwarded %v", (*forwarded)[0])
		}
		if e := onlyUsageEvent(t, ledger); e["costUsd"] != 0.5 || len(*warnings) != 0 {
			t.Errorf("event %v warnings %v", e, *warnings)
		}
	})
}
