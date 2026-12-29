package broker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

func ptrFloat(f float64) *float64 { return &f }

func TestSSEUsageCollectorReadsEveryProviderUsageShape(t *testing.T) {
	type want struct {
		usage        *model.AnthropicTokenUsage
		model        string
		messageID    string
		invalid      []string
		reportedCost *float64
		emitted      int
	}
	cases := []struct {
		name     string
		provider model.ModelBrokerProvider
		path     string
		events   []string
		want     want
	}{
		{
			name:     "anthropic message with every usage field",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events:   []string{`{"id":"msg_1","type":"message","model":"claude-haiku-4-5","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":12,"output_tokens":8,"cache_creation_input_tokens":3,"cache_read_input_tokens":4}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 12, OutputTokens: 8, CacheCreationInputTokens: 3, CacheReadInputTokens: 4},
				model:     "claude-haiku-4-5",
				messageID: "msg_1",
			},
		},
		{
			name:     "anthropic stream reads the nested message and merges later usage",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events: []string{
				`{"type":"message_start","model":null,"message":{"id":"msg_2","model":"claude-sonnet-5","content":[],"usage":{"input_tokens":100,"cache_read_input_tokens":10,"output_tokens":1}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"héllo 🦊"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"abc"}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}`,
			},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 100, OutputTokens: 25, CacheReadInputTokens: 10},
				model:     "claude-sonnet-5",
				messageID: "msg_2",
				emitted:   8 + 3 + 7,
			},
		},
		{
			name:     "anthropic reports invalid usage fields and keeps the valid ones",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events:   []string{`{"id":"msg_3","model":"claude-haiku-4-5","usage":{"input_tokens":"12","output_tokens":-1,"cache_creation_input_tokens":5,"cache_read_input_tokens":null}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{CacheCreationInputTokens: 5},
				model:     "claude-haiku-4-5",
				messageID: "msg_3",
				invalid:   []string{"input_tokens", "output_tokens", "cache_read_input_tokens"},
			},
		},
		{
			name:     "anthropic does not fall back to the message when top-level fields are present but not usable",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events:   []string{`{"id":7,"model":"","usage":"none","message":{"id":"msg_x","model":"claude-haiku-4-5","usage":{"input_tokens":9}}}`},
			want:     want{},
		},
		{
			name:     "openrouter chat completion with cached prompt tokens and reported cost",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"gen-1","object":"chat.completion.chunk","model":"z-ai/glm-5.2","choices":[{"index":0,"delta":{"role":"assistant","content":"hi","reasoning":"r","reasoning_content":"rc","tool_calls":[{"index":0,"function":{"name":"f","arguments":"{\"q\":\"𝄞\"}"}}]},"finish_reason":null}]}`,
				`{"id":"gen-1","model":"z-ai/glm-5.2","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200,"cost":0.0123,"prompt_tokens_details":{"cached_tokens":300},"completion_tokens_details":{"reasoning_tokens":50}}}`,
			},
			want: want{
				usage:        &model.AnthropicTokenUsage{InputTokens: 700, OutputTokens: 200, CacheReadInputTokens: 300},
				model:        "z-ai/glm-5.2",
				messageID:    "gen-1",
				reportedCost: ptrFloat(0.0123),
				emitted:      2 + 1 + 2 + 10,
			},
		},
		{
			name:     "openrouter ignores a negative cost and reports invalid token counts",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events:   []string{`{"id":"gen-2","model":"z-ai/glm-5.2","usage":{"prompt_tokens":10,"completion_tokens":"5","total_tokens":null,"cost":-1}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 10},
				model:     "z-ai/glm-5.2",
				messageID: "gen-2",
				invalid:   []string{"completion_tokens", "total_tokens"},
			},
		},
		{
			name:     "openai embeddings response",
			provider: model.ProviderOpenAI,
			path:     "/v1/embeddings",
			events:   []string{`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,-0.2,0.3]},{"object":"embedding","index":1,"embedding":[0.4,0.5,-0.6]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":16,"total_tokens":16}}`},
			want: want{
				usage: &model.AnthropicTokenUsage{InputTokens: 16},
				model: "text-embedding-3-small",
			},
		},
		{
			name:     "openai responses body",
			provider: model.ProviderOpenAI,
			path:     "/v1/responses",
			events:   []string{`{"id":"resp_1","object":"response","model":"gpt-5.4-mini","output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":50,"output_tokens":20,"total_tokens":70,"input_tokens_details":{"cached_tokens":10}}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 40, OutputTokens: 20, CacheReadInputTokens: 10},
				model:     "gpt-5.4-mini",
				messageID: "resp_1",
			},
		},
		{
			name:     "meta responses stream reads the completed response and counts string deltas",
			provider: model.ProviderMeta,
			path:     "/v1/responses",
			events: []string{
				`{"type":"response.output_text.delta","item_id":"msg_1","delta":"abc"}`,
				`{"type":"response.completed","response":{"id":"resp_2","model":"muse-ember-1.0","output":[{"type":"message"}],"usage":{"input_tokens":50,"output_tokens":20,"total_tokens":70,"input_tokens_details":{"cached_tokens":"x"}}}}`,
			},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 50, OutputTokens: 20},
				model:     "muse-ember-1.0",
				messageID: "resp_2",
				invalid:   []string{"input_tokens_details.cached_tokens"},
				emitted:   3,
			},
		},
		{
			name:     "vertex chat completions adds reasoning tokens the completion count leaves out",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events:   []string{`{"id":"vtx_1","model":"google/gemini-3.1-flash-lite","choices":[{"delta":{"content":"hi"}}],"usage":{"prompt_tokens":200,"completion_tokens":10,"total_tokens":250,"prompt_tokens_details":{"cached_tokens":-3},"completion_tokens_details":{"reasoning_tokens":40}}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 200, OutputTokens: 50},
				model:     "google/gemini-3.1-flash-lite",
				messageID: "vtx_1",
				invalid:   []string{"prompt_tokens_details.cached_tokens"},
				emitted:   2,
			},
		},
		{
			name:     "vertex chat completions keeps a completion count that already includes reasoning",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events:   []string{`{"id":"vtx_2","model":"google/gemini-3.1-flash-lite","usage":{"prompt_tokens":200,"completion_tokens":50,"total_tokens":250,"completion_tokens_details":{"reasoning_tokens":40}}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 200, OutputTokens: 50},
				model:     "google/gemini-3.1-flash-lite",
				messageID: "vtx_2",
			},
		},
		{
			name:     "vertex native gemini usageMetadata extracts cached prompt and thoughts tokens",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events:   []string{`{"id":"gem_1","model":"google/gemini-3.1-flash-lite","candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":200,"cachedContentTokenCount":50,"candidatesTokenCount":10,"thoughtsTokenCount":40,"totalTokenCount":250}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 150, OutputTokens: 50, CacheReadInputTokens: 50},
				model:     "google/gemini-3.1-flash-lite",
				messageID: "gem_1",
				emitted:   2,
			},
		},
		{
			name:     "vertex native gemini usageMetadata keeps candidates count when total already includes thoughts",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events:   []string{`{"id":"gem_2","model":"google/gemini-3.1-flash-lite","usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":50,"thoughtsTokenCount":40,"totalTokenCount":250}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 200, OutputTokens: 50},
				model:     "google/gemini-3.1-flash-lite",
				messageID: "gem_2",
			},
		},
		{
			name:     "vertex native gemini usageMetadata reports invalid fields and keeps valid ones",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events:   []string{`{"id":"gem_3","model":"google/gemini-3.1-flash-lite","usageMetadata":{"promptTokenCount":100,"toolUsePromptTokenCount":-2,"candidatesTokenCount":"bad","thoughtsTokenCount":-1}}`},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 100},
				model:     "google/gemini-3.1-flash-lite",
				messageID: "gem_3",
				invalid:   []string{"toolUsePromptTokenCount", "candidatesTokenCount", "thoughtsTokenCount"},
			},
		},
		{
			name:     "vertex native gemini usageMetadata meters toolUsePromptTokenCount with cached prompt, thoughts, and candidates",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"search result"}]},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-pro-001","responseId":"gem_resp_1","usageMetadata":{"promptTokenCount":200,"toolUsePromptTokenCount":80,"cachedContentTokenCount":50,"candidatesTokenCount":20,"thoughtsTokenCount":30,"totalTokenCount":330}}`,
			},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 230, OutputTokens: 50, CacheReadInputTokens: 50},
				model:     "gemini-2.5-pro-001",
				messageID: "gem_resp_1",
				emitted:   13,
			},
		},
		{
			name:     "vertex native gemini usageMetadata clamps cached tokens against prompt plus toolUsePrompt and handles thoughts included in total",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"modelVersion":"gemini-2.5-pro-001","responseId":"gem_resp_2","usageMetadata":{"promptTokenCount":100,"toolUsePromptTokenCount":50,"cachedContentTokenCount":200,"candidatesTokenCount":50,"thoughtsTokenCount":40,"totalTokenCount":200}}`,
			},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 0, OutputTokens: 50, CacheReadInputTokens: 150},
				model:     "gemini-2.5-pro-001",
				messageID: "gem_resp_2",
			},
		},
		{
			name:     "vertex native gemini retains modelVersion and responseId across chunks while ignoring case variants",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"modelVersion":"gemini-2.5-flash","responseId":"gem_resp_3"}`,
				`{"candidates":[{"content":{"parts":[{"text":"!"}]},"finishReason":"STOP"}],"ModelVersion":"wrong","ResponseId":"wrong","usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":5}}`,
			},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 40, OutputTokens: 5},
				model:     "gemini-2.5-flash",
				messageID: "gem_resp_3",
				emitted:   3,
			},
		},
		{
			name:     "case variants do not create usage, identity or fallback output",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events: []string{
				`{"Message":{"usage":{"input_tokens":8}},"Delta":{"text":"x"},"Choices":[{"delta":{"content":"y"}}]}`,
				`{"message":{"ID":"other","Model":"other","Usage":{"input_tokens":9}}}`,
			},
			want: want{},
		},
		{
			name:     "case variants cannot clear or replace canonical response metering",
			provider: model.ProviderOpenAI,
			path:     "/v1/responses",
			events: []string{
				`{"response":{"id":"good","ID":"other","model":"gpt-5","Model":"other","usage":{"input_tokens":5},"Usage":null},"Response":null}`,
			},
			want: want{
				usage:     &model.AnthropicTokenUsage{InputTokens: 5},
				model:     "gpt-5",
				messageID: "good",
			},
		},
		{
			name:     "payloads that are not JSON objects are ignored",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events:   []string{`[{"usage":{"prompt_tokens":5}}]`, `"text"`, `null`, `{"usage":`},
			want:     want{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(tc.provider, tc.path))
			var stream strings.Builder
			for _, event := range tc.events {
				stream.WriteString("data: " + event + "\n\n")
			}
			if err := collector.Push([]byte(stream.String())); err != nil {
				t.Fatalf("push: %v", err)
			}
			collector.Finish()
			got := want{
				usage:        collector.Usage,
				model:        collector.Model,
				messageID:    collector.MessageID,
				invalid:      collector.InvalidUsageFields,
				reportedCost: collector.ReportedCostUsd,
				emitted:      collector.EmittedOutputChars,
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("collector state\n got: %+v usage=%+v\nwant: %+v usage=%+v", got, got.usage, tc.want, tc.want.usage)
			}
		})
	}
}

func TestSSEUsageCollectorFramesEventsAcrossChunks(t *testing.T) {
	collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
	chunks := []string{
		"event: message_start\r\ndata: {\"type\":\"message_start\",\r\ndata:\t\"message\":{\"id\":\"msg_c\",\"model\":\"claude-haiku-4-5\",",
		"\"usage\":{\"input_tokens\":7}}}\r\n\r\n: keep-alive\n\ndata: [DONE]\n\ndata: {\"delta\":{\"text\":\"a\\rb\"}}\r\n\r",
		"\ndata: {\"delta\":{\"text\":\"xy\"}}\n\ndata:  {\"usage\":{\"output_tokens\":3}}  ",
	}
	for _, chunk := range chunks {
		if err := collector.Push([]byte(chunk)); err != nil {
			t.Fatalf("push: %v", err)
		}
	}
	collector.Finish()
	wantUsage := model.AnthropicTokenUsage{InputTokens: 7, OutputTokens: 3}
	if collector.Usage == nil || *collector.Usage != wantUsage || collector.MessageID != "msg_c" || collector.Model != "claude-haiku-4-5" || collector.EmittedOutputChars != 5 {
		t.Fatalf("unexpected collector state: %+v usage=%+v", collector, collector.Usage)
	}
	if collector.ReceivedBytes != len(chunks[0])+len(chunks[1])+len(chunks[2]) {
		t.Fatalf("received bytes = %d", collector.ReceivedBytes)
	}
}

func TestSSEUsageCollectorLargeToolCallDoesNotCollapseToOneToken(t *testing.T) {
	largeJSON := strings.Repeat("a", maxSSEMeteringBufferChars+100_000)

	t.Run("aborted stream after small text delta and oversized tool call uses received-bytes fallback", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		startEvt := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_big\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n"
		smallDelta := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"
		oversizedToolChunk := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON

		if err := collector.Push([]byte(startEvt + smallDelta)); err != nil {
			t.Fatalf("initial push: %v", err)
		}
		err := collector.Push([]byte(oversizedToolChunk))
		if err == nil {
			t.Fatal("expected overflow error on oversized SSE event")
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(true, 400)
		if metered.Usage == nil || metered.Usage.OutputTokens <= 100_000 {
			t.Fatalf("expected ReceivedBytes-based output token fallback (>100000), got %+v", metered.Usage)
		}
	})

	t.Run("recovers at next SSE event boundary to capture trailing message_delta usage", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		startEvt := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_big2\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n"
		oversizedPart1 := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON
		oversizedPart2 := "\"}}\n\n"
		endEvt := "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":280000}}\n\n"

		if err := collector.Push([]byte(startEvt)); err != nil {
			t.Fatalf("start push: %v", err)
		}
		if err := collector.Push([]byte(oversizedPart1)); err == nil {
			t.Fatal("expected overflow error on oversized tool call chunk")
		}
		if err := collector.Push([]byte(oversizedPart2)); err != nil {
			t.Fatalf("tail of oversized event push: %v", err)
		}
		if err := collector.Push([]byte(endEvt)); err != nil {
			t.Fatalf("trailing message_delta push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 400)
		if metered.Usage == nil || metered.Usage.InputTokens != 50 || metered.Usage.OutputTokens != 280000 {
			t.Fatalf("expected exact trailing usage {Input:50 Output:280000}, got %+v", metered.Usage)
		}
	})

	t.Run("non-aborted overflow after message_start output_tokens=1 without trailing message_delta uses received-bytes fallback", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		startEvt := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_big3\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n"
		oversizedToolEvt := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON + "\"}}\n\n"

		if err := collector.Push([]byte(startEvt)); err != nil {
			t.Fatalf("start push: %v", err)
		}
		if err := collector.Push([]byte(oversizedToolEvt)); err == nil {
			t.Fatal("expected overflow error on oversized tool call chunk")
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 400)
		if metered.Usage == nil || metered.Usage.OutputTokens <= 100_000 {
			t.Fatalf("expected ReceivedBytes-based output token fallback (>100000) when message_delta absent after overflow, got %+v", metered.Usage)
		}
	})

	t.Run("oversized SSE comment before message_start output_tokens=1 and oversized tool call does not classify message_start as final usage", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		oversizedComment := ": " + largeJSON + "\n\n"
		startEvt := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_comment\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n"
		oversizedToolEvt := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON + "\"}}\n\n"

		if err := collector.Push([]byte(oversizedComment)); err == nil {
			t.Fatal("expected overflow error on oversized SSE comment")
		}
		if err := collector.Push([]byte(startEvt)); err != nil {
			t.Fatalf("message_start push: %v", err)
		}
		if collector.sawFinalOutputUsage {
			t.Fatal("expected message_start not to set sawFinalOutputUsage")
		}
		if err := collector.Push([]byte(oversizedToolEvt)); err == nil {
			t.Fatal("expected overflow error on oversized tool call chunk")
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 400)
		if metered.Usage == nil || metered.Usage.OutputTokens <= 100_000 {
			t.Fatalf("expected ReceivedBytes-based output token fallback (>100000) when message_start followed overflow without message_delta, got %+v", metered.Usage)
		}
	})

	t.Run("aborted stream after overflow and trailing final usage bills exact provider output count", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		startEvt := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_abort_final\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n"
		oversizedPart1 := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON
		oversizedPart2 := "\"}}\n\n"
		endEvt := "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":500}}\n\n"

		if err := collector.Push([]byte(startEvt)); err != nil {
			t.Fatalf("start push: %v", err)
		}
		if err := collector.Push([]byte(oversizedPart1)); err == nil {
			t.Fatal("expected overflow error on oversized tool call chunk")
		}
		if err := collector.Push([]byte(oversizedPart2)); err != nil {
			t.Fatalf("tail of oversized event push: %v", err)
		}
		if err := collector.Push([]byte(endEvt)); err != nil {
			t.Fatalf("trailing message_delta push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(true, 400)
		if metered.Usage == nil || metered.Usage.InputTokens != 50 || metered.Usage.OutputTokens != 500 {
			t.Fatalf("expected exact final provider usage {Input:50 Output:500} on abort after overflow, got %+v", metered.Usage)
		}
	})

	t.Run("terminal usage followed by oversized event without trailing usage falls back to received bytes", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			oversized string
			aborted   bool
		}{
			{
				name:      "complete_event_non_aborted",
				oversized: "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON + "\"}}\n\n",
				aborted:   false,
			},
			{
				name:      "complete_event_aborted",
				oversized: "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON + "\"}}\n\n",
				aborted:   true,
			},
			{
				name:      "trailing_remainder_non_aborted",
				oversized: "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON,
				aborted:   false,
			},
			{
				name:      "trailing_remainder_aborted",
				oversized: "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + largeJSON,
				aborted:   true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
				terminalEvt := "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":15}}\n\n"
				if err := collector.Push([]byte(terminalEvt)); err != nil {
					t.Fatalf("terminal push: %v", err)
				}
				if err := collector.Push([]byte(tc.oversized)); err == nil {
					t.Fatal("expected overflow error on oversized event")
				}
				collector.Finish()

				metered := collector.ToMeteredUsage(tc.aborted, 400)
				if metered.Usage == nil || metered.Usage.OutputTokens <= 100_000 {
					t.Fatalf("expected ReceivedBytes-based output token fallback (>100000), got %+v", metered.Usage)
				}
			})
		}
	})

	t.Run("oversized SSE comment before completed response reporting explicit zero output tokens preserves zero", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
		oversizedComment := ": " + largeJSON + "\n\n"
		completedEvt := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_zero\",\"model\":\"gpt-5.4-mini\",\"usage\":{\"input_tokens\":50,\"output_tokens\":0,\"total_tokens\":50}}}\n\n"

		if err := collector.Push([]byte(oversizedComment)); err == nil {
			t.Fatal("expected overflow error on oversized SSE comment")
		}
		if err := collector.Push([]byte(completedEvt)); err != nil {
			t.Fatalf("completed push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 400)
		if metered.Usage == nil || metered.Usage.InputTokens != 50 || metered.Usage.OutputTokens != 0 {
			t.Fatalf("expected authoritative {Input:50 Output:0}, got %+v", metered.Usage)
		}
	})

	t.Run("oversized SSE comment before completed response reporting zero input and zero output does not estimate from comment bytes", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
		oversizedComment := ": " + largeJSON + "\n\n"
		completedEvt := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_all_zero\",\"model\":\"gpt-5.4-mini\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0}}}\n\n"

		if err := collector.Push([]byte(oversizedComment)); err == nil {
			t.Fatal("expected overflow error on oversized SSE comment")
		}
		if err := collector.Push([]byte(completedEvt)); err != nil {
			t.Fatalf("completed push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 400)
		if metered.Usage != nil {
			t.Fatalf("expected nil usage (no byte-based fallback for authoritative zero), got %+v", metered.Usage)
		}
	})

	t.Run("oversized output event before completed response omitting output tokens falls back to skipped output bytes", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
		oversizedDelta := "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"" + largeJSON + "\"}\n\n"
		completedEvt := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_no_out\",\"model\":\"gpt-5.4-mini\",\"usage\":{\"input_tokens\":50}}}\n\n"

		if err := collector.Push([]byte(oversizedDelta)); err == nil {
			t.Fatal("expected overflow error on oversized delta")
		}
		if err := collector.Push([]byte(completedEvt)); err != nil {
			t.Fatalf("completed push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 400)
		if metered.Usage == nil || metered.Usage.OutputTokens <= 100_000 {
			t.Fatalf("expected skipped-output fallback (>100000) when output_tokens omitted, got %+v", metered.Usage)
		}
	})

	t.Run("oversized SSE comment after terminal usage preserves authoritative usage in both overflow paths", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			chunks []string
		}{
			{
				name: "complete_single_chunk_comment",
				chunks: []string{
					": " + largeJSON + "\n\n",
				},
			},
			{
				name: "split_multi_chunk_comment",
				chunks: []string{
					": " + largeJSON,
					"still-comment\n\n",
				},
			},
			{
				name: "unterminated_trailing_comment_on_abort",
				chunks: []string{
					": " + largeJSON,
				},
			},
			{
				name: "id_header_with_oversized_comment_single_chunk",
				chunks: []string{
					"id: evt-99\n: " + largeJSON + "\n\n",
				},
			},
			{
				name: "id_and_retry_headers_with_oversized_comment_split_chunks",
				chunks: []string{
					"id: evt-100\nretry: 5000\n: " + largeJSON,
					"keepalive-tail\n\n",
				},
			},
			{
				name: "oversized_comment_with_done_sentinel_single_chunk",
				chunks: []string{
					": " + largeJSON + "\ndata: [DONE]\n\n",
				},
			},
			{
				name: "oversized_comment_with_done_sentinel_split_chunks",
				chunks: []string{
					": " + largeJSON,
					"\ndata:   [DONE]  \n\n",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
				if err := collector.Push([]byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_c\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n")); err != nil {
					t.Fatalf("start push: %v", err)
				}
				if err := collector.Push([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":15}}\n\n")); err != nil {
					t.Fatalf("terminal push: %v", err)
				}
				overflowed := false
				for _, chunk := range tc.chunks {
					if err := collector.Push([]byte(chunk)); err != nil {
						overflowed = true
					}
				}
				if !overflowed {
					t.Fatal("expected overflow error on oversized comment")
				}
				collector.Finish()

				for _, aborted := range []bool{false, true} {
					metered := collector.ToMeteredUsage(aborted, 400)
					if metered.Usage == nil || metered.Usage.InputTokens != 50 || metered.Usage.OutputTokens != 15 {
						t.Fatalf("aborted=%v: expected authoritative {Input:50 Output:15}, got %+v", aborted, metered.Usage)
					}
				}
			})
		}
	})
}

func TestSSEUsageCollectorExactCapSeparatorSplits(t *testing.T) {
	prefix := `data: {"type":"message_delta","usage":{"output_tokens":42},"pad":"`
	suffix := `"}`
	padLen := maxSSEMeteringBufferChars - len(prefix) - len(suffix)
	exactEvent := prefix + strings.Repeat("a", padLen) + suffix
	if len(exactEvent) != maxSSEMeteringBufferChars {
		t.Fatalf("exactEvent len = %d, want %d", len(exactEvent), maxSSEMeteringBufferChars)
	}

	splitCases := []struct {
		name   string
		chunks []string
	}{
		{"lf_lf_together", []string{exactEvent + "\n\n"}},
		{"crlf_crlf_together", []string{exactEvent + "\r\n\r\n"}},
		{"lf_split", []string{exactEvent + "\n", "\n"}},
		{"lf_cr_lf_split_after_lf", []string{exactEvent + "\n", "\r\n"}},
		{"lf_cr_lf_split_after_cr", []string{exactEvent + "\n\r", "\n"}},
		{"cr_lf_lf_split_after_cr", []string{exactEvent + "\r", "\n\n"}},
		{"cr_lf_lf_split_after_crlf", []string{exactEvent + "\r\n", "\n"}},
		{"crlf_split_after_cr", []string{exactEvent + "\r", "\n\r\n"}},
		{"crlf_split_after_crlf", []string{exactEvent + "\r\n", "\r\n"}},
		{"crlf_split_after_crlf_cr", []string{exactEvent + "\r\n\r", "\n"}},
	}
	for _, tc := range splitCases {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
			for i, chunk := range tc.chunks {
				if err := collector.Push([]byte(chunk)); err != nil {
					t.Fatalf("push %d: unexpected error: %v", i, err)
				}
			}
			collector.Finish()
			if collector.bufferOverflowed {
				t.Fatal("expected exact-cap event not to overflow")
			}
			if collector.Usage == nil || collector.Usage.OutputTokens != 42 {
				t.Fatalf("expected output_tokens=42, got %+v", collector.Usage)
			}
		})
	}

	overflowCases := []struct {
		name   string
		chunks []string
	}{
		{"payload_over_cap_no_sep", []string{exactEvent + "x"}},
		{"payload_over_cap_with_lf", []string{exactEvent + "x\n"}},
		{"payload_over_cap_with_crlf_cr", []string{exactEvent + "x\r\n\r"}},
		{"partial_crlf_then_payload_byte", []string{exactEvent + "\r\n", "x"}},
	}
	for _, tc := range overflowCases {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
			var lastErr error
			for i, chunk := range tc.chunks {
				lastErr = collector.Push([]byte(chunk))
				if i < len(tc.chunks)-1 && lastErr != nil {
					t.Fatalf("push %d: unexpected early error: %v", i, lastErr)
				}
			}
			if lastErr == nil {
				t.Fatal("expected overflow error on last push")
			}
		})
	}
}

func TestSSEUsageCollectorIntermediateUsageDoesNotSuppressAbortEstimate(t *testing.T) {
	more := strings.Repeat("x", 400)
	cases := []struct {
		name          string
		provider      model.ModelBrokerProvider
		path          string
		events        []string
		wantExactOut  float64
		wantMinEstOut float64
	}{
		{
			name:     "chat intermediate cumulative usage with null finish_reason",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
				`{"id":"c1","choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":null}]}`,
			},
			wantMinEstOut: 100,
		},
		{
			name:     "single intermediate chat chunk with 400 visible chars and cumulative usage followed by immediate abort",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"c1_single","choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			},
			wantExactOut: 100,
		},
		{
			name:     "chat terminal usage with finish_reason",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"c2","choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "chat terminal usage-only chunk with empty choices",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"c3","choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":null}]}`,
				`{"id":"c3","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "responses intermediate event with usage",
			provider: model.ProviderOpenAI,
			path:     "/v1/responses",
			events: []string{
				`{"type":"response.output_text.delta","delta":"hi","response":{"id":"r1","usage":{"input_tokens":50,"output_tokens":2,"total_tokens":52}}}`,
				`{"type":"response.output_text.delta","delta":"` + more + `"}`,
			},
			wantMinEstOut: 100,
		},
		{
			name:     "responses completed event is terminal",
			provider: model.ProviderOpenAI,
			path:     "/v1/responses",
			events: []string{
				`{"type":"response.output_text.delta","delta":"` + more + `"}`,
				`{"type":"response.completed","response":{"id":"r2","usage":{"input_tokens":50,"output_tokens":15,"total_tokens":65}}}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "gemini intermediate candidates usageMetadata without finishReason",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":null}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":2}}`,
				`{"candidates":[{"content":{"parts":[{"text":"` + more + `"}]},"finishReason":null}]}`,
			},
			wantMinEstOut: 100,
		},
		{
			name:     "gemini terminal candidates usageMetadata with finishReason",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + more + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":15}}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "multi-choice chat with mixed finished and unfinished choices is not terminal",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"mc1","choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":"stop"},{"index":1,"delta":{"content":""},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
			},
			wantExactOut: 100,
		},
		{
			name:     "multi-choice chat where every choice has a finish_reason is terminal",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"id":"mc2","choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":"stop"},{"index":1,"delta":{"content":""},"finish_reason":"length"}],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "multi-candidate gemini with mixed finished and unfinished candidates is not terminal",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + more + `"}]},"finishReason":"STOP"},{"content":{"parts":[{"text":""}]},"finishReason":null}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":2}}`,
			},
			wantExactOut: 100,
		},
		{
			name:     "multi-candidate gemini where every candidate has a finishReason is terminal",
			provider: model.ProviderVertex,
			path:     chatCompletionsPath,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + more + `"}]},"finishReason":"STOP"},{"content":{"parts":[{"text":""}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":15}}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "generic usage followed by later output delta resets final flag",
			provider: model.ProviderOpenRouter,
			path:     chatCompletionsPath,
			events: []string{
				`{"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
				`{"choices":[{"index":0,"delta":{"content":"` + more + `"},"finish_reason":null}]}`,
			},
			wantMinEstOut: 100,
		},
		{
			name:     "anthropic message_delta followed by message_stop stays final",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events: []string{
				`{"type":"content_block_delta","delta":{"text":"` + more + `"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
				`{"type":"message_stop"}`,
			},
			wantExactOut: 15,
		},
		{
			name:     "anthropic message_delta followed by more delta resets final flag",
			provider: model.ProviderAnthropic,
			path:     "/v1/messages",
			events: []string{
				`{"type":"message_delta","usage":{"output_tokens":2}}`,
				`{"type":"content_block_delta","delta":{"text":"` + more + `"}}`,
			},
			wantMinEstOut: 100,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(tc.provider, tc.path))
			for _, ev := range tc.events {
				if err := collector.Push([]byte("data: " + ev + "\n\n")); err != nil {
					t.Fatalf("push: %v", err)
				}
			}
			collector.Finish()
			metered := collector.ToMeteredUsage(true, 400)
			if metered.Usage == nil {
				t.Fatal("expected non-nil usage")
			}
			if tc.wantExactOut > 0 && metered.Usage.OutputTokens != tc.wantExactOut {
				t.Fatalf("output tokens = %v, want exact %v", metered.Usage.OutputTokens, tc.wantExactOut)
			}
			if tc.wantMinEstOut > 0 && metered.Usage.OutputTokens < tc.wantMinEstOut {
				t.Fatalf("output tokens = %v, want estimate >= %v", metered.Usage.OutputTokens, tc.wantMinEstOut)
			}
		})
	}
}

func TestSSEUsageCollectorGeminiFunctionCallOutputAccounting(t *testing.T) {
	t.Run("large functionCall args reflected in fallback estimate", func(t *testing.T) {
		largeContent := strings.Repeat("z", 4000)
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderVertex, chatCompletionsPath))
		ev := `{"candidates":[{"content":{"parts":[{"text":"ok"},{"functionCall":{"name":"write_file","args":{"path":"a.go","content":"` + largeContent + `"}}}]},"finishReason":null}]}`
		if err := collector.Push([]byte("data: " + ev + "\n\n")); err != nil {
			t.Fatalf("push: %v", err)
		}
		collector.Finish()

		if collector.EmittedOutputChars < 4000 {
			t.Fatalf("emitted output chars = %d, want >= 4000", collector.EmittedOutputChars)
		}
		metered := collector.ToMeteredUsage(true, 400)
		if metered.Usage == nil || metered.Usage.OutputTokens < 1000 {
			t.Fatalf("expected output tokens reflecting serialized functionCall args (>=1000), got %+v", metered.Usage)
		}
	})

	t.Run("literal HTML characters in functionCall args are not inflated 6x", func(t *testing.T) {
		htmlPayload := strings.Repeat("<>&", 400) // 1200 chars; HTML-escaped would be 7200 chars
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderVertex, chatCompletionsPath))
		ev := `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"write_html","args":{"html":"` + htmlPayload + `"}}}]},"finishReason":null}]}`
		if err := collector.Push([]byte("data: " + ev + "\n\n")); err != nil {
			t.Fatalf("push: %v", err)
		}
		collector.Finish()

		// "write_html" (10) + `{"html":"` (9) + 1200 + `"}` (2) = 1221 chars.
		wantChars := len("write_html") + len(`{"html":"`) + len(htmlPayload) + len(`"}`)
		if collector.EmittedOutputChars != wantChars {
			t.Fatalf("emitted output chars = %d, want %d (must not HTML-escape <, >, &)", collector.EmittedOutputChars, wantChars)
		}
		metered := collector.ToMeteredUsage(true, 400)
		if metered.Usage == nil || metered.Usage.OutputTokens != 306 {
			t.Fatalf("expected exact unescaped fallback output tokens 306, got %+v", metered.Usage)
		}
	})
}

func TestSSEUsageCollectorExactCaseKeyMatching(t *testing.T) {
	t.Run("gemini stream ignores UsageMetadata and PromptTokenCount case variants", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderVertex, chatCompletionsPath))
		events := []string{
			`{"UsageMetadata":{"promptTokenCount":999,"candidatesTokenCount":999},"ModelVersion":"wrong","ResponseId":"wrong"}`,
			`{"modelVersion":"gemini-2.5-pro","ModelVersion":"wrong","responseId":"gem_ok","ResponseId":"wrong","usageMetadata":{"promptTokenCount":120,"PromptTokenCount":999,"candidatesTokenCount":30,"CandidatesTokenCount":999},"UsageMetadata":null}`,
		}
		for _, ev := range events {
			if err := collector.Push([]byte("data: " + ev + "\n\n")); err != nil {
				t.Fatalf("push: %v", err)
			}
		}
		collector.Finish()

		wantUsage := model.AnthropicTokenUsage{InputTokens: 120, OutputTokens: 30}
		if collector.Usage == nil || *collector.Usage != wantUsage {
			t.Fatalf("usage = %+v, want %+v", collector.Usage, wantUsage)
		}
		if collector.Model != "gemini-2.5-pro" || collector.MessageID != "gem_ok" {
			t.Fatalf("identity = (%q, %q), want (gemini-2.5-pro, gem_ok)", collector.Model, collector.MessageID)
		}
	})

	t.Run("chat completions stream and buffered usagePayload ignore USAGE and PROMPT_TOKENS variants", func(t *testing.T) {
		raw := `{"id":"ok_1","ID":"bad","model":"gpt-5.4-mini","Model":"bad","usage":{"prompt_tokens":40,"PROMPT_TOKENS":999,"completion_tokens":10,"COMPLETION_TOKENS":999},"USAGE":{"prompt_tokens":888,"completion_tokens":888},"Usage":null}`

		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenRouter, chatCompletionsPath))
		if err := collector.Push([]byte("data: " + raw + "\n\n")); err != nil {
			t.Fatalf("push: %v", err)
		}
		collector.Finish()

		wantUsage := model.AnthropicTokenUsage{InputTokens: 40, OutputTokens: 10}
		if collector.Usage == nil || *collector.Usage != wantUsage || collector.Model != "gpt-5.4-mini" || collector.MessageID != "ok_1" {
			t.Fatalf("collector got usage=%+v model=%q id=%q", collector.Usage, collector.Model, collector.MessageID)
		}

		var parsed usagePayload
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("unmarshal usagePayload: %v", err)
		}
		extracted := ExtractOpenRouterPayloadUsage(&parsed)
		if extracted.Usage == nil || *extracted.Usage != wantUsage || extracted.Model != "gpt-5.4-mini" || extracted.MessageID != "ok_1" {
			t.Fatalf("buffered extract got usage=%+v model=%q id=%q", extracted.Usage, extracted.Model, extracted.MessageID)
		}
	})
}

func TestSSEUsageCollectorReleasesOversizedBufferCapacity(t *testing.T) {
	largeJSON := strings.Repeat("a", maxSSEMeteringBufferChars+200_000)

	t.Run("complete oversized event with empty remainder releases backing slice", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		oversizedEvt := "data: {\"type\":\"content_block_delta\",\"delta\":{\"partial_json\":\"" + largeJSON + "\"}}\n\n"
		if err := collector.Push([]byte(oversizedEvt)); err == nil {
			t.Fatal("expected overflow error")
		}
		if cap(collector.buffered) != 0 {
			t.Fatalf("cap(collector.buffered) = %d, want 0 after consuming oversized event", cap(collector.buffered))
		}
	})

	t.Run("complete oversized event with small trailing remainder clones bounded remainder", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		smallRem := "data: {\"type\":\"message_delta\""
		chunk := []byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"partial_json\":\"" + largeJSON + "\"}}\n\n" + smallRem)
		if err := collector.Push(chunk); err == nil {
			t.Fatal("expected overflow error")
		}
		if cap(collector.buffered) > 1024 {
			t.Fatalf("cap(collector.buffered) = %d, expected bounded capacity (<=1024) rather than retaining multi-MB slice", cap(collector.buffered))
		}
		// Mutate the caller's chunk backing array to prove collector.buffered is an independent copy.
		for i := len(chunk) - len(smallRem); i < len(chunk); i++ {
			chunk[i] = 'X'
		}
		if string(collector.buffered) != smallRem {
			t.Fatalf("buffered remainder = %q, want %q", string(collector.buffered), smallRem)
		}
		if err := collector.Push([]byte(",\"usage\":{\"output_tokens\":77}}\n\n")); err != nil {
			t.Fatalf("push remainder completion: %v", err)
		}
		collector.Finish()
		if collector.Usage == nil || collector.Usage.OutputTokens != 77 {
			t.Fatalf("expected trailing usage 77, got %+v", collector.Usage)
		}
	})

	t.Run("large sub-cap event arriving incrementally near 1MB reuses buffer in place without clone thrashing", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
		seed := "data: {\"type\":\"content_block_delta\",\"delta\":{\"partial_json\":\"" + strings.Repeat("a", 600_000)
		if err := collector.Push([]byte(seed)); err != nil {
			t.Fatalf("seed push: %v", err)
		}
		// Push once more to trigger growth above 1,000,000 capacity (Go doubles 600KB -> ~1.2MB).
		if err := collector.Push([]byte(strings.Repeat("b", 398_000))); err != nil {
			t.Fatalf("second push: %v", err)
		}
		if len(collector.buffered) <= 998_000 || cap(collector.buffered) <= maxSSEMeteringBufferChars {
			t.Fatalf("expected len>998000 and cap>1MB, got len=%d cap=%d", len(collector.buffered), cap(collector.buffered))
		}
		basePtr := &collector.buffered[0]
		oneByte := []byte("c")
		for range 500 {
			if err := collector.Push(oneByte); err != nil {
				t.Fatalf("1-byte push: %v", err)
			}
			if &collector.buffered[0] != basePtr {
				t.Fatal("buffer backing array reallocated/cloned while appending 1-byte chunks below cap")
			}
		}
	})
}

func TestSSEUsageCollectorOversizedResponsesLifecycleDoesNotBillEchoedInput(t *testing.T) {
	hugeInstructions := strings.Repeat("i", maxSSEMeteringBufferChars+150_000)

	for _, tc := range []struct {
		name      string
		chunks    []string
		wantInput float64
		wantID    string
	}{
		{
			name: "single-chunk oversized response.created and response.completed with event headers recovers exact usage",
			chunks: []string{
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"instructions\":\"" + hugeInstructions + "\"}}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello, \"}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"world!\"}\n\n",
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"instructions\":\"" + hugeInstructions + "\",\"usage\":{\"input_tokens\":300000,\"output_tokens\":4}}}\n\n",
			},
			wantInput: 300_000,
			wantID:    "resp_1",
		},
		{
			name: "split-chunk oversized response.created and response.completed without event headers recovers exact usage",
			chunks: []string{
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_2\",\"instructions\":\"" + hugeInstructions,
				"\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello, \"}\n\n",
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"world!\"}\n\n",
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"instructions\":\"" + hugeInstructions,
				"\",\"usage\":{\"input_tokens\":300000,\"output_tokens\":4}}}\n\n",
			},
			wantInput: 300_000,
			wantID:    "resp_2",
		},
		{
			name: "oversized response.completed with response field before type uses event header",
			chunks: []string{
				"event: response.created\ndata: {\"response\":{\"instructions\":\"" + hugeInstructions + "\"},\"type\":\"response.created\"}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello, world!\"}\n\n",
				"event: response.completed\ndata: {\"response\":{\"instructions\":\"" + hugeInstructions + "\"},\"type\":\"response.completed\"}\n\n",
			},
			wantInput: 287_500,
		},
		{
			name: "headerless oversized response.created and response.completed with response field before top-level type (single chunk)",
			chunks: []string{
				"data: {\"response\":{\"instructions\":\"" + hugeInstructions + "\",\"nested\":{\"type\":\"response.output_text.delta\"}},\"type\":\"response.created\"}\n\n",
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello, world!\"}\n\n",
				"data: {\"response\":{\"instructions\":\"" + hugeInstructions + "\",\"nested\":{\"type\":\"response.output_text.delta\"}},\"type\":\"response.completed\"}\n\n",
			},
			wantInput: 287_500,
		},
		{
			name: "headerless oversized response.created and response.completed with response field before top-level type (split chunks)",
			chunks: []string{
				"data: {\"response\":{\"instructions\":\"" + hugeInstructions[:maxSSEMeteringBufferChars+10_000],
				hugeInstructions[maxSSEMeteringBufferChars+10_000:] + "\",\"nested\":{\"type\":\"response.output_text.delta\"}},\"type\":\"response.created\"}\n\n",
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello, world!\"}\n\n",
				"data: {\"response\":{\"instructions\":\"" + hugeInstructions[:maxSSEMeteringBufferChars+10_000],
				hugeInstructions[maxSSEMeteringBufferChars+10_000:] + "\",\"nested\":{\"type\":\"response.output_text.delta\"}},\"type\":\"response.completed\"}\n\n",
			},
			wantInput: 287_500,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
			overflows := 0
			for _, chunk := range tc.chunks {
				if err := collector.Push([]byte(chunk)); err != nil {
					overflows++
				}
			}
			collector.Finish()
			if overflows < 2 {
				t.Fatalf("expected >=2 overflow errors for oversized lifecycle events, got %d", overflows)
			}
			if collector.EmittedOutputChars != len("Hello, world!") {
				t.Fatalf("emitted output chars = %d, want %d", collector.EmittedOutputChars, len("Hello, world!"))
			}

			for _, aborted := range []bool{false, true} {
				metered := collector.ToMeteredUsage(aborted, 1_150_000)
				if metered.Usage == nil {
					t.Fatalf("aborted=%v: expected non-nil usage", aborted)
				}
				// "Hello, world!" is 13 chars -> ceil(13/4) = 4 tokens (NOT >500,000 from echoed instructions).
				if metered.Usage.OutputTokens != 4 {
					t.Fatalf("aborted=%v: output tokens = %v, want 4 (must not bill echoed lifecycle instructions)", aborted, metered.Usage.OutputTokens)
				}
				if metered.Usage.InputTokens != tc.wantInput {
					t.Fatalf("aborted=%v: input tokens = %v, want %v", aborted, metered.Usage.InputTokens, tc.wantInput)
				}
				if tc.wantID != "" && metered.MessageID != tc.wantID {
					t.Fatalf("aborted=%v: messageID = %q, want %q", aborted, metered.MessageID, tc.wantID)
				}
			}
		})
	}
}

func TestSSEUsageCollectorRecoversUsageFromOversizedTerminalResponsesEvent(t *testing.T) {
	hugeInstructions := strings.Repeat("i", maxSSEMeteringBufferChars+150_000)

	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{
			name: "oversized response.incomplete with zero deltas recovers hidden reasoning usage",
			chunks: []string{
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_hidden_1\",\"model\":\"gpt-5.4-mini\",\"instructions\":\"" + hugeInstructions + "\"}}\n\n",
				"data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_hidden_1\",\"model\":\"gpt-5.4-mini\",\"instructions\":\"" + hugeInstructions + "\",\"usage\":{\"input_tokens\":300000,\"output_tokens\":8000,\"total_tokens\":308000,\"input_tokens_details\":{\"cached_tokens\":50000}}}}\n\n",
			},
		},
		{
			name: "split-chunk headerless oversized response.incomplete with response before type recovers usage",
			chunks: []string{
				"data: {\"response\":{\"id\":\"resp_hidden_1\",\"model\":\"gpt-5.4-mini\",\"instructions\":\"" + hugeInstructions[:maxSSEMeteringBufferChars+5_000],
				hugeInstructions[maxSSEMeteringBufferChars+5_000:] + "\",\"usage\":{\"input_tokens\":300000,\"output_tokens\":8000,\"total_tokens\":308000,\"input_tokens_details\":{\"cached_tokens\":50000}}},\"type\":\"response.incomplete\"}\n\n",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
			for _, chunk := range tc.chunks {
				_ = collector.Push([]byte(chunk))
			}
			collector.Finish()

			for _, aborted := range []bool{false, true} {
				metered := collector.ToMeteredUsage(aborted, 1_150_000)
				want := model.AnthropicTokenUsage{
					InputTokens:          250_000,
					OutputTokens:         8_000,
					CacheReadInputTokens: 50_000,
				}
				if metered.Usage == nil || *metered.Usage != want {
					t.Fatalf("aborted=%v: usage = %+v, want %+v", aborted, metered.Usage, want)
				}
				if metered.Model != "gpt-5.4-mini" || metered.MessageID != "resp_hidden_1" {
					t.Fatalf("aborted=%v: identity = (%q, %q), want (gpt-5.4-mini, resp_hidden_1)", aborted, metered.Model, metered.MessageID)
				}
			}
		})
	}
}

func TestSSEUsageCollectorVertexOversizedReasoningDoesNotDoubleCount(t *testing.T) {
	t.Run("oversized reasoning_content delta plus nonterminal reasoning_tokens does not double count on abort", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderVertex, chatCompletionsPath))
		prefix := `data: {"id":"vtx_r","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"reasoning_content":"`
		suffix := `"},"finish_reason":null}]}`
		targetLen := 1_000_004
		padLen := targetLen - len(prefix) - len(suffix)
		oversizedReasoning := prefix + strings.Repeat("r", padLen) + suffix + "\n\n"
		nonterminalUsage := `data: {"id":"vtx_r","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":250001}}}` + "\n\n"

		if err := collector.Push([]byte(oversizedReasoning)); err == nil {
			t.Fatal("expected overflow error on oversized reasoning_content event")
		}
		if err := collector.Push([]byte(nonterminalUsage)); err != nil {
			t.Fatalf("nonterminal usage push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(true, 400)
		if metered.Usage == nil || metered.Usage.InputTokens != 50 || metered.Usage.OutputTokens != 250_001 {
			t.Fatalf("expected {Input:50 Output:250001} without double-counting reasoning, got %+v", metered.Usage)
		}
	})

	t.Run("reported reasoning with zero visible deltas falls back to maxSkippedSnapshotBytes", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderVertex, chatCompletionsPath))
		fullText := strings.Repeat("a", maxSSEMeteringBufferChars+10_000)
		snap := "data: {\"type\":\"response.output_text.done\",\"text\":\"" + fullText + "\"}\n\n"
		if err := collector.Push([]byte(snap)); err == nil {
			t.Fatal("expected overflow error on oversized snapshot")
		}
		reasoningEv := `data: {"id":"vtx_snap","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":1000}}}` + "\n\n"
		if err := collector.Push([]byte(reasoningEv)); err != nil {
			t.Fatalf("reasoning push: %v", err)
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(true, 400)
		// Snapshot (~1,010,045 bytes -> ~252,512 tokens) + 1,000 reported reasoning tokens.
		if metered.Usage == nil || metered.Usage.OutputTokens < 253_000 {
			t.Fatalf("expected snapshot fallback + reported reasoning (>=253000), got %+v", metered.Usage)
		}
	})
}

func TestSSEUsageCollectorOversizedResponsesSnapshotsCountGeneratedTextOnce(t *testing.T) {
	// Stream 1.1 MB of generated text as 1100 small 1000-char deltas, followed by
	// oversized redundant completion snapshots (.output_text.done, .content_part.done,
	// .output_item.done) and an oversized response.completed without recoverable usage.
	const deltaChunkChars = 1000
	const deltaCount = 1100 // 1,100,000 chars -> 275,000 tokens
	deltaText := strings.Repeat("a", deltaChunkChars)
	fullText := strings.Repeat("a", deltaChunkChars*deltaCount)

	t.Run("deltas plus oversized done snapshots count generated text once", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
		deltaEv := []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + deltaText + "\"}\n\n")
		for range deltaCount {
			if err := collector.Push(deltaEv); err != nil {
				t.Fatalf("delta push: %v", err)
			}
		}
		snapshots := []string{
			"data: {\"type\":\"response.output_text.done\",\"text\":\"" + fullText + "\"}\n\n",
			"data: {\"type\":\"response.content_part.done\",\"part\":{\"type\":\"output_text\",\"text\":\"" + fullText + "\"}}\n\n",
			"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"" + fullText + "\"}]}}\n\n",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_snap\",\"output\":[{\"content\":[{\"text\":\"" + fullText + "\"}]}]}}\n\n",
		}
		for _, snap := range snapshots {
			if err := collector.Push([]byte(snap)); err == nil {
				t.Fatal("expected overflow error on oversized snapshot")
			}
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(false, 4000)
		if metered.Usage == nil {
			t.Fatal("expected non-nil usage")
		}
		if metered.Usage.OutputTokens != 275_000 {
			t.Fatalf("output tokens = %v, want 275000 (generated text counted once, not multiplied by .done snapshots)", metered.Usage.OutputTokens)
		}
	})

	t.Run("snapshot-only stream without deltas falls back to single largest snapshot", func(t *testing.T) {
		collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderOpenAI, "/v1/responses"))
		snap1 := "data: {\"type\":\"response.output_text.done\",\"text\":\"" + fullText + "\"}\n\n"
		snap2 := "data: {\"type\":\"response.content_part.done\",\"part\":{\"type\":\"output_text\",\"text\":\"" + fullText + "\"}}\n\n"
		snap3 := "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"" + fullText + "\"}]}}\n\n"
		for _, snap := range []string{snap1, snap2, snap3} {
			if err := collector.Push([]byte(snap)); err == nil {
				t.Fatal("expected overflow error on oversized snapshot")
			}
		}
		collector.Finish()

		metered := collector.ToMeteredUsage(true, 4000)
		if metered.Usage == nil {
			t.Fatal("expected non-nil usage")
		}
		// Single largest snapshot (~1.1 MB -> ~275,030 tokens), NOT 3x (~825,000) and NOT 0.
		if metered.Usage.OutputTokens < 275_000 || metered.Usage.OutputTokens > 280_000 {
			t.Fatalf("output tokens = %v, want single-snapshot estimate in [275000, 280000]", metered.Usage.OutputTokens)
		}
	})
}

func TestSSEUsageCollectorOversizedSplitCRLFSeparatorParity(t *testing.T) {
	prefix := `data: {"type":"content_block_delta","delta":{"partial_json":"`
	suffix := `"}}`
	// Choose exact payload length divisible by 4 (> maxSSEMeteringBufferChars) so even a single
	// stray separator byte would increase Ceil(bytes/4) by +1 token.
	targetLen := maxSSEMeteringBufferChars + 4000
	padLen := targetLen - len(prefix) - len(suffix)
	payload := prefix + strings.Repeat("b", padLen) + suffix
	if len(payload) != targetLen || len(payload)%4 != 0 {
		t.Fatalf("payload len = %d, want %d (divisible by 4)", len(payload), targetLen)
	}
	wantTokens := float64(targetLen / 4)

	cases := []struct {
		name   string
		chunks []string
	}{
		{"unsplit_crlf_crlf", []string{payload + "\r\n\r\n"}},
		{"split_before_crlf_crlf", []string{payload, "\r\n\r\n"}},
		{"split_after_cr", []string{payload + "\r", "\n\r\n"}},
		{"split_after_crlf", []string{payload + "\r\n", "\r\n"}},
		{"split_after_crlf_cr", []string{payload + "\r\n\r", "\n"}},
		{"split_byte_by_byte_crlf_crlf", []string{payload, "\r", "\n", "\r", "\n"}},
		{"unsplit_lf_lf", []string{payload + "\n\n"}},
		{"split_after_lf", []string{payload + "\n", "\n"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderAnthropic, "/v1/messages"))
			overflowed := false
			for _, chunk := range tc.chunks {
				if err := collector.Push([]byte(chunk)); err != nil {
					overflowed = true
				}
			}
			if !overflowed {
				t.Fatal("expected overflow error")
			}
			collector.Finish()

			if collector.skippedOutputEventBytes != targetLen {
				t.Fatalf("skippedOutputEventBytes = %d, want exact %d", collector.skippedOutputEventBytes, targetLen)
			}
			metered := collector.ToMeteredUsage(false, 400)
			if metered.Usage == nil || metered.Usage.OutputTokens != wantTokens {
				t.Fatalf("output tokens = %+v, want exact %v", metered.Usage, wantTokens)
			}
		})
	}
}

func TestSSEUsageCollectorPartialReasoningTerminalUsage(t *testing.T) {
	visible := strings.Repeat("v", 400)
	cases := []struct {
		name      string
		events    []string
		wantInput float64
		wantOut   float64
	}{
		{
			name: "gemini partial terminal metadata with thoughtsTokenCount=0 and omitted candidatesTokenCount estimates visible text on abort",
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":0}}`,
			},
			wantInput: 50,
			wantOut:   100,
		},
		{
			name: "gemini partial terminal metadata with thoughtsTokenCount=15 and omitted candidatesTokenCount preserves thoughts plus visible estimate on abort",
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":15}}`,
			},
			wantInput: 50,
			wantOut:   115,
		},
		{
			name: "gemini partial terminal metadata with thoughtsTokenCount>visible estimate and omitted candidatesTokenCount does not undercount visible text on abort",
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":250}}`,
			},
			wantInput: 50,
			wantOut:   350,
		},
		{
			name: "gemini partial metadata with thoughtsTokenCount=25, omitted candidatesTokenCount, and zero text deltas bills reported thoughts rather than received bytes on abort",
			events: []string{
				`{"candidates":[{"content":{"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-pro-001","responseId":"gem_reasoning_only_1234567890","usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":25}}`,
			},
			wantInput: 50,
			wantOut:   25,
		},
		{
			name: "gemini explicit candidatesTokenCount=0 with no visible text suppresses fallback estimate on abort",
			events: []string{
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":0}}`,
			},
			wantInput: 50,
			wantOut:   0,
		},
		{
			name: "gemini explicit candidatesTokenCount=0 with thoughtsTokenCount=15 and no visible text preserves exact thoughts count on abort",
			events: []string{
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":0,"thoughtsTokenCount":15}}`,
			},
			wantInput: 50,
			wantOut:   15,
		},
		{
			name: "vertex openai usage with reasoning_tokens=0 and omitted completion_tokens estimates visible text on abort",
			events: []string{
				`{"id":"vtx_r0","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":0}}}`,
			},
			wantInput: 50,
			wantOut:   100,
		},
		{
			name: "vertex openai usage with reasoning_tokens=15 and omitted completion_tokens preserves reasoning plus visible estimate on abort",
			events: []string{
				`{"id":"vtx_r15","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
				`{"id":"vtx_r15","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":15}}}`,
			},
			wantInput: 50,
			wantOut:   115,
		},
		{
			name: "vertex openai usage with reasoning_tokens>visible estimate and omitted completion_tokens does not undercount visible text on abort",
			events: []string{
				`{"id":"vtx_r250","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
				`{"id":"vtx_r250","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":250}}}`,
			},
			wantInput: 50,
			wantOut:   350,
		},
		{
			name: "vertex openai usage with reasoning_tokens=25, omitted completion_tokens, and zero text deltas bills reported reasoning rather than received bytes on abort",
			events: []string{
				`{"id":"vtx_reasoning_only_1234567890","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":25}}}`,
			},
			wantInput: 50,
			wantOut:   25,
		},
		{
			name: "vertex openai usage with explicit completion_tokens=0 and reasoning_tokens=15 and no visible text preserves exact count on abort",
			events: []string{
				`{"id":"vtx_c0","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":15}}}`,
			},
			wantInput: 50,
			wantOut:   15,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			collector := NewSSEUsageCollector(UsageExtractorFor(model.ProviderVertex, chatCompletionsPath))
			for _, ev := range tc.events {
				if err := collector.Push([]byte("data: " + ev + "\n\n")); err != nil {
					t.Fatalf("push: %v", err)
				}
			}
			collector.Finish()
			metered := collector.ToMeteredUsage(true, 400)
			if metered.Usage == nil {
				t.Fatal("expected non-nil usage")
			}
			if metered.Usage.InputTokens != tc.wantInput || metered.Usage.OutputTokens != tc.wantOut {
				t.Fatalf("usage = {Input:%v Output:%v}, want {Input:%v Output:%v}",
					metered.Usage.InputTokens, metered.Usage.OutputTokens, tc.wantInput, tc.wantOut)
			}
		})
	}
}
