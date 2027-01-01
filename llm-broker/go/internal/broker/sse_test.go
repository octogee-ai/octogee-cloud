package broker

import (
	"encoding/json"
	"reflect"
	"slices"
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

type usageSource struct {
	provider model.ModelBrokerProvider
	path     string
}

var (
	anthropicMessages = usageSource{model.ProviderAnthropic, "/v1/messages"}
	openAIResponses   = usageSource{model.ProviderOpenAI, "/v1/responses"}
	openRouterChat    = usageSource{model.ProviderOpenRouter, chatCompletionsPath}
	vertexChat        = usageSource{model.ProviderVertex, chatCompletionsPath}
)

func collect(source usageSource, chunks ...string) (*SSEUsageCollector, []int) {
	collector := NewSSEUsageCollector(UsageExtractorFor(source.provider, source.path))
	var overflowed []int
	for i, chunk := range chunks {
		if collector.Push([]byte(chunk)) != nil {
			overflowed = append(overflowed, i)
		}
	}
	collector.Finish()
	return collector, overflowed
}

func sseEvent(data string) string { return "data: " + data + "\n\n" }

func TestAbortedStreamIsBilledForVisibleOutputUntilFinalUsageArrives(t *testing.T) {
	visible := strings.Repeat("v", 400)
	for _, tc := range []struct {
		name   string
		source usageSource
		events []string
		input  float64
		output float64
	}{
		{
			name:   "chat intermediate cumulative usage with null finish_reason",
			source: openRouterChat,
			events: []string{
				`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
				`{"id":"c1","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
			},
			input: 50, output: 101,
		},
		{
			name:   "single intermediate chat chunk with 400 visible chars and cumulative usage followed by immediate abort",
			source: openRouterChat,
			events: []string{
				`{"id":"c1_single","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			},
			input: 10, output: 100,
		},
		{
			name:   "chat terminal usage with finish_reason",
			source: openRouterChat,
			events: []string{
				`{"id":"c2","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "chat terminal usage-only chunk with empty choices",
			source: openRouterChat,
			events: []string{
				`{"id":"c3","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
				`{"id":"c3","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "responses intermediate event with usage",
			source: openAIResponses,
			events: []string{
				`{"type":"response.output_text.delta","delta":"hi","response":{"id":"r1","usage":{"input_tokens":50,"output_tokens":2,"total_tokens":52}}}`,
				`{"type":"response.output_text.delta","delta":"` + visible + `"}`,
			},
			input: 50, output: 101,
		},
		{
			name:   "responses completed event is terminal",
			source: openAIResponses,
			events: []string{
				`{"type":"response.output_text.delta","delta":"` + visible + `"}`,
				`{"type":"response.completed","response":{"id":"r2","usage":{"input_tokens":50,"output_tokens":15,"total_tokens":65}}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "gemini intermediate candidates usageMetadata without finishReason",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":null}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":2}}`,
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":null}]}`,
			},
			input: 50, output: 101,
		},
		{
			name:   "gemini terminal candidates usageMetadata with finishReason",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":15}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "multi-choice chat with mixed finished and unfinished choices is not terminal",
			source: openRouterChat,
			events: []string{
				`{"id":"mc1","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":"stop"},{"index":1,"delta":{"content":""},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
			},
			input: 50, output: 100,
		},
		{
			name:   "multi-choice chat where every choice has a finish_reason is terminal",
			source: openRouterChat,
			events: []string{
				`{"id":"mc2","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":"stop"},{"index":1,"delta":{"content":""},"finish_reason":"length"}],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "multi-candidate gemini with mixed finished and unfinished candidates is not terminal",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"},{"content":{"parts":[{"text":""}]},"finishReason":null}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":2}}`,
			},
			input: 50, output: 100,
		},
		{
			name:   "multi-candidate gemini where every candidate has a finishReason is terminal",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"},{"content":{"parts":[{"text":""}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":15}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "generic usage followed by later output delta resets final flag",
			source: openRouterChat,
			events: []string{
				`{"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
				`{"choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
			},
			input: 50, output: 100,
		},
		{
			name:   "anthropic message_delta followed by message_stop stays final",
			source: anthropicMessages,
			events: []string{
				`{"type":"content_block_delta","delta":{"text":"` + visible + `"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
				`{"type":"message_stop"}`,
			},
			input: 100, output: 15,
		},
		{
			name:   "anthropic message_delta followed by more delta resets final flag",
			source: anthropicMessages,
			events: []string{
				`{"type":"message_delta","usage":{"output_tokens":2}}`,
				`{"type":"content_block_delta","delta":{"text":"` + visible + `"}}`,
			},
			input: 100, output: 100,
		},
		{
			name:   "gemini partial terminal metadata with thoughtsTokenCount=0 and omitted candidatesTokenCount estimates visible text on abort",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":0}}`,
			},
			input: 50, output: 100,
		},
		{
			name:   "gemini partial terminal metadata with thoughtsTokenCount=15 and omitted candidatesTokenCount preserves thoughts plus visible estimate on abort",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":15}}`,
			},
			input: 50, output: 115,
		},
		{
			name:   "gemini partial terminal metadata with thoughtsTokenCount>visible estimate and omitted candidatesTokenCount does not undercount visible text on abort",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"parts":[{"text":"` + visible + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":250}}`,
			},
			input: 50, output: 350,
		},
		{
			name:   "gemini partial metadata with thoughtsTokenCount=25, omitted candidatesTokenCount, and zero text deltas bills reported thoughts rather than received bytes on abort",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"content":{"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-pro-001","responseId":"gem_reasoning_only_1234567890","usageMetadata":{"promptTokenCount":50,"thoughtsTokenCount":25}}`,
			},
			input: 50, output: 25,
		},
		{
			name:   "gemini explicit candidatesTokenCount=0 with no visible text suppresses fallback estimate on abort",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":0}}`,
			},
			input: 50, output: 0,
		},
		{
			name:   "gemini explicit candidatesTokenCount=0 with thoughtsTokenCount=15 and no visible text preserves exact thoughts count on abort",
			source: vertexChat,
			events: []string{
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":0,"thoughtsTokenCount":15}}`,
			},
			input: 50, output: 15,
		},
		{
			name:   "vertex openai usage with reasoning_tokens=0 and omitted completion_tokens estimates visible text on abort",
			source: vertexChat,
			events: []string{
				`{"id":"vtx_r0","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":0}}}`,
			},
			input: 50, output: 100,
		},
		{
			name:   "vertex openai usage with reasoning_tokens=15 and omitted completion_tokens preserves reasoning plus visible estimate on abort",
			source: vertexChat,
			events: []string{
				`{"id":"vtx_r15","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
				`{"id":"vtx_r15","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":15}}}`,
			},
			input: 50, output: 115,
		},
		{
			name:   "vertex openai usage with reasoning_tokens>visible estimate and omitted completion_tokens does not undercount visible text on abort",
			source: vertexChat,
			events: []string{
				`{"id":"vtx_r250","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"content":"` + visible + `"},"finish_reason":null}]}`,
				`{"id":"vtx_r250","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":250}}}`,
			},
			input: 50, output: 350,
		},
		{
			name:   "vertex openai usage with reasoning_tokens=25, omitted completion_tokens, and zero text deltas bills reported reasoning rather than received bytes on abort",
			source: vertexChat,
			events: []string{
				`{"id":"vtx_reasoning_only_1234567890","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":25}}}`,
			},
			input: 50, output: 25,
		},
		{
			name:   "vertex openai usage with explicit completion_tokens=0 and reasoning_tokens=15 and no visible text preserves exact count on abort",
			source: vertexChat,
			events: []string{
				`{"id":"vtx_c0","model":"google/gemini-3.5-flash","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":15}}}`,
			},
			input: 50, output: 15,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chunks []string
			for _, event := range tc.events {
				chunks = append(chunks, sseEvent(event))
			}
			collector, overflowed := collect(tc.source, chunks...)
			got := collector.ToMeteredUsage(true, 400).Usage
			if overflowed != nil || got == nil || got.InputTokens != tc.input || got.OutputTokens != tc.output {
				t.Fatalf("billed %+v after chunks %v overflowed, want input %v and output %v", got, overflowed, tc.input, tc.output)
			}
		})
	}
}

func TestEventsTooLargeToBufferAreBilledOnce(t *testing.T) {
	const requestBytes = 1_150_000
	big := strings.Repeat("a", 1_100_000)
	const start = `{"type":"message_start","message":{"id":"msg_big","model":"claude-sonnet-5","usage":{"input_tokens":50,"output_tokens":1}}}`
	const final = `{"type":"message_delta","usage":{"output_tokens":15}}`
	toolCall := `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"` + big + `"}}`
	unfinishedToolCall := strings.TrimSuffix(toolCall, `"}}`)
	comment := ": " + big
	rest := strings.Repeat("i", 140_000)
	outputText := func(text string) string { return `{"type":"response.output_text.delta","delta":"` + text + `"}` }
	typed := func(kind, data string) string { return "event: " + kind + "\n" + sseEvent(data) }
	completed := func(usage string) string {
		return `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.4-mini","usage":` + usage + `}}`
	}
	nested := `","nested":{"type":"response.output_text.delta"}},"type":"response.`
	const hiddenUsage = `"usage":{"input_tokens":300000,"output_tokens":8000,"total_tokens":308000,"input_tokens_details":{"cached_tokens":50000}}`
	textDone := `{"type":"response.output_text.done","text":"` + big + `"}`
	partDone := `{"type":"response.content_part.done","part":{"type":"output_text","text":"` + big + `"}}`
	itemDone := `{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"` + big + `"}]}}`
	const reasoning = `{"id":"vtx_r","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{"reasoning_content":"`
	reasoningUsage := func(tokens string) string {
		return `{"id":"vtx_r","model":"google/gemini-3.5-flash","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":50,"completion_tokens_details":{"reasoning_tokens":` + tokens + `}}}`
	}
	const reasoningEnd = `"},"finish_reason":null}]}`
	reasoningDelta := reasoning + strings.Repeat("r", 1_000_004-len("data: ")-len(reasoning)-len(reasoningEnd)) + reasoningEnd

	for _, tc := range []struct {
		name       string
		source     usageSource
		chunks     []string
		overflowed []int
		input      float64
		cached     float64
		output     float64
		most       float64
		emitted    int
		id         string
		unbilled   bool
	}{
		{
			name: "tool call cut off after a small delta", source: anthropicMessages, overflowed: []int{1},
			chunks: []string{sseEvent(start) + sseEvent(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"x"}}`), "data: " + unfinishedToolCall},
			input:  50, output: 275_000, most: 275_100,
		},
		{
			name: "tool call followed by final usage", source: anthropicMessages, overflowed: []int{1},
			chunks: []string{sseEvent(start), "data: " + unfinishedToolCall, `"}}` + "\n\n", sseEvent(`{"type":"message_delta","usage":{"output_tokens":280000}}`)},
			input:  50, output: 280_000, id: "msg_big",
		},
		{
			name: "tool call followed by final usage below its estimate", source: anthropicMessages, overflowed: []int{1},
			chunks: []string{sseEvent(start), "data: " + unfinishedToolCall, `"}}` + "\n\n", sseEvent(`{"type":"message_delta","usage":{"output_tokens":500}}`)},
			input:  50, output: 500, id: "msg_big",
		},
		{
			name: "tool call without final usage", source: anthropicMessages, overflowed: []int{1},
			chunks: []string{sseEvent(start), sseEvent(toolCall)},
			input:  50, output: 275_000, most: 275_100,
		},
		{
			name: "comment, start and tool call without final usage", source: anthropicMessages, overflowed: []int{0, 2},
			chunks: []string{comment + "\n\n", sseEvent(start), sseEvent(toolCall)},
			input:  50, output: 275_000, most: 275_100,
		},
		{
			name: "final usage followed by a tool call", source: anthropicMessages, overflowed: []int{1},
			chunks: []string{sseEvent(final), sseEvent(toolCall)},
			input:  287_500, output: 275_000, most: 275_100,
		},
		{
			name: "final usage followed by an unfinished tool call", source: anthropicMessages, overflowed: []int{1},
			chunks: []string{sseEvent(final), "data: " + unfinishedToolCall},
			input:  287_500, output: 275_000, most: 275_100,
		},
		{
			name: "comment before a response with no output", source: openAIResponses, overflowed: []int{0},
			chunks: []string{comment + "\n\n", sseEvent(completed(`{"input_tokens":50,"output_tokens":0,"total_tokens":50}`))},
			input:  50,
		},
		{
			name: "comment before a response with no usage at all", source: openAIResponses, overflowed: []int{0},
			chunks:   []string{comment + "\n\n", sseEvent(completed(`{"input_tokens":0,"output_tokens":0,"total_tokens":0}`))},
			unbilled: true,
		},
		{
			name: "arguments before a response that omits its output", source: openAIResponses, overflowed: []int{0},
			chunks: []string{sseEvent(`{"type":"response.function_call_arguments.delta","delta":"` + big + `"}`), sseEvent(completed(`{"input_tokens":50}`))},
			input:  50, output: 275_000, most: 275_100,
		},
		{
			name: "comment after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), comment + "\n\n"},
			input:  50, output: 15,
		},
		{
			name: "split comment after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), comment, "still-comment\n\n"},
			input:  50, output: 15,
		},
		{
			name: "unfinished comment after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), comment},
			input:  50, output: 15,
		},
		{
			name: "event id and comment after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), "id: evt-99\n" + comment + "\n\n"},
			input:  50, output: 15,
		},
		{
			name: "event id, retry and split comment after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), "id: evt-100\nretry: 5000\n" + comment, "keepalive-tail\n\n"},
			input:  50, output: 15,
		},
		{
			name: "comment and end marker after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), comment + "\ndata: [DONE]\n\n"},
			input:  50, output: 15,
		},
		{
			name: "comment and split end marker after final usage", source: anthropicMessages, overflowed: []int{2},
			chunks: []string{sseEvent(start), sseEvent(final), comment, "\ndata:   [DONE]  \n\n"},
			input:  50, output: 15,
		},
		{
			name: "echoed instructions with event headers", source: openAIResponses, overflowed: []int{0, 3},
			chunks: []string{
				typed("response.created", `{"type":"response.created","response":{"id":"resp_1","instructions":"`+big+`"}}`),
				typed("response.output_text.delta", outputText("Hello, ")),
				typed("response.output_text.delta", outputText("world!")),
				typed("response.completed", `{"type":"response.completed","response":{"id":"resp_1","instructions":"`+big+`","usage":{"input_tokens":300000,"output_tokens":4}}}`),
			},
			input: 300_000, output: 4, emitted: 13, id: "resp_1",
		},
		{
			name: "split echoed instructions", source: openAIResponses, overflowed: []int{0, 3},
			chunks: []string{
				`data: {"type":"response.created","response":{"id":"resp_2","instructions":"` + big,
				`"}}` + "\n\n" + sseEvent(outputText("Hello, ")),
				sseEvent(outputText("world!")),
				`data: {"type":"response.completed","response":{"id":"resp_2","instructions":"` + big,
				`","usage":{"input_tokens":300000,"output_tokens":4}}}` + "\n\n",
			},
			input: 300_000, output: 4, emitted: 13, id: "resp_2",
		},
		{
			name: "echoed instructions before the type, with event headers", source: openAIResponses, overflowed: []int{0, 2},
			chunks: []string{
				typed("response.created", `{"response":{"instructions":"`+big+`"},"type":"response.created"}`),
				typed("response.output_text.delta", outputText("Hello, world!")),
				typed("response.completed", `{"response":{"instructions":"`+big+`"},"type":"response.completed"}`),
			},
			input: 287_500, output: 4, emitted: 13,
		},
		{
			name: "echoed instructions before the type", source: openAIResponses, overflowed: []int{0, 2},
			chunks: []string{
				sseEvent(`{"response":{"instructions":"` + big + nested + `created"}`),
				sseEvent(outputText("Hello, world!")),
				sseEvent(`{"response":{"instructions":"` + big + nested + `completed"}`),
			},
			input: 287_500, output: 4, emitted: 13,
		},
		{
			name: "split echoed instructions before the type, with a short tail", source: openAIResponses, overflowed: []int{0, 3},
			chunks: []string{
				`data: {"response":{"instructions":"` + big, "tail" + nested + `created"}` + "\n\n",
				sseEvent(outputText("Hello, world!")),
				`data: {"response":{"instructions":"` + big, "tail" + nested + `completed"}` + "\n\n",
			},
			input: 287_500, output: 4, emitted: 13,
		},
		{
			name: "split echoed instructions before the type", source: openAIResponses, overflowed: []int{0, 3},
			chunks: []string{
				`data: {"response":{"instructions":"` + big, rest + nested + `created"}` + "\n\n",
				sseEvent(outputText("Hello, world!")),
				`data: {"response":{"instructions":"` + big, rest + nested + `completed"}` + "\n\n",
			},
			input: 287_500, output: 4, emitted: 13,
		},
		{
			name: "incomplete response with hidden reasoning", source: openAIResponses, overflowed: []int{0, 1},
			chunks: []string{
				sseEvent(`{"type":"response.created","response":{"id":"resp_3","model":"gpt-5.4-mini","instructions":"` + big + `"}}`),
				sseEvent(`{"type":"response.incomplete","response":{"id":"resp_3","model":"gpt-5.4-mini","instructions":"` + big + `",` + hiddenUsage + `}}`),
			},
			input: 250_000, cached: 50_000, output: 8_000, id: "resp_3",
		},
		{
			name: "split incomplete response before the type, with a short tail", source: openAIResponses, overflowed: []int{0},
			chunks: []string{
				`data: {"response":{"id":"resp_3","model":"gpt-5.4-mini","instructions":"` + big,
				`tail",` + hiddenUsage + `},"type":"response.incomplete"}` + "\n\n",
			},
			input: 250_000, cached: 50_000, output: 8_000, id: "resp_3",
		},
		{
			name: "split incomplete response before the type", source: openAIResponses, overflowed: []int{0},
			chunks: []string{
				`data: {"response":{"id":"resp_3","model":"gpt-5.4-mini","instructions":"` + big,
				rest + `",` + hiddenUsage + `},"type":"response.incomplete"}` + "\n\n",
			},
			input: 250_000, cached: 50_000, output: 8_000, id: "resp_3",
		},
		{
			name: "reasoning text and its reported tokens", source: vertexChat, overflowed: []int{0},
			chunks: []string{sseEvent(reasoningDelta), sseEvent(reasoningUsage("250001"))},
			input:  50, output: 250_001,
		},
		{
			name: "text snapshot and reported reasoning", source: vertexChat, overflowed: []int{0},
			chunks: []string{sseEvent(textDone), sseEvent(reasoningUsage("1000"))},
			input:  50, output: 276_000, most: 276_100,
		},
		{
			name: "deltas repeated by snapshots", source: openAIResponses, overflowed: []int{11, 12, 13, 14},
			chunks: append(slices.Repeat([]string{sseEvent(outputText(big[:100_000]))}, 11),
				sseEvent(textDone), sseEvent(partDone), sseEvent(itemDone),
				sseEvent(`{"type":"response.completed","response":{"id":"resp_snap","output":[{"content":[{"text":"`+big+`"}]}]}}`)),
			input: 287_500, output: 275_000,
		},
		{
			name: "snapshots without deltas", source: openAIResponses, overflowed: []int{0, 1, 2},
			chunks: []string{sseEvent(textDone), sseEvent(partDone), sseEvent(itemDone)},
			input:  287_500, output: 275_000, most: 275_100,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector, overflowed := collect(tc.source, tc.chunks...)
			if !slices.Equal(overflowed, tc.overflowed) {
				t.Fatalf("chunks %v overflowed, want %v", overflowed, tc.overflowed)
			}
			if tc.emitted > 0 && collector.EmittedOutputChars != tc.emitted {
				t.Fatalf("counted %d output characters, want %d", collector.EmittedOutputChars, tc.emitted)
			}
			for _, aborted := range []bool{false, true} {
				metered := collector.ToMeteredUsage(aborted, requestBytes)
				got := metered.Usage
				if tc.unbilled {
					if !aborted && got != nil {
						t.Fatalf("billed %+v for an empty response", got)
					}
					continue
				}
				if got == nil || got.InputTokens != tc.input || got.CacheCreationInputTokens != 0 || got.CacheReadInputTokens != tc.cached || got.OutputTokens < tc.output || got.OutputTokens > max(tc.output, tc.most) {
					t.Fatalf("aborted %v: billed %+v, want input %v, cached %v and output %v to %v", aborted, got, tc.input, tc.cached, tc.output, max(tc.output, tc.most))
				}
				if tc.id != "" && metered.MessageID != tc.id || tc.cached > 0 && metered.Model != "gpt-5.4-mini" {
					t.Fatalf("aborted %v: identified %q from %q, want %q", aborted, metered.MessageID, metered.Model, tc.id)
				}
			}
		})
	}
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
		oneByteChunks := slices.Repeat([]string{"c"}, 16)
		for _, chunk := range slices.Concat(oneByteChunks, []string{strings.Repeat("c", 484)}, oneByteChunks) {
			if err := collector.Push([]byte(chunk)); err != nil {
				t.Fatalf("%d-byte push: %v", len(chunk), err)
			}
			if &collector.buffered[0] != basePtr {
				t.Fatal("buffer backing array reallocated/cloned while appending small chunks below cap")
			}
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
