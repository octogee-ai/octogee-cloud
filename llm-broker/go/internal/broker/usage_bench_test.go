package broker

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

type discardResponseWriter struct{ header http.Header }

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}

func embeddingsResponseBody(inputs, dims int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"object":"list","data":[`)
	for i := 0; i < inputs; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"object":"embedding","index":`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`,"embedding":[`)
		for d := 0; d < dims; d++ {
			if d > 0 {
				b.WriteByte(',')
			}
			b.WriteString("-0.0123456789")
		}
		b.WriteString("]}")
	}
	b.WriteString(`],"model":"text-embedding-3-small","usage":{"prompt_tokens":4096,"total_tokens":4096}}`)
	return b.Bytes()
}

func BenchmarkBufferedEmbeddingsResponse(b *testing.B) {
	for _, inputs := range []int{256, 2048} {
		body := embeddingsResponseBody(inputs, 1536)
		b.Run(strconv.Itoa(inputs)+"x1536", func(b *testing.B) {
			h := &BrokerHandler{}
			metering := &meteringContext{
				Pathname:        "/v1/embeddings",
				Record:          model.ModelBrokerTokenRecord{Provider: model.ProviderOpenAI},
				OnMeteringError: func(error) {},
			}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				upstream := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(body)),
				}
				h.writeBufferedUpstreamResponse(context.Background(), &discardResponseWriter{header: http.Header{}}, upstream, metering)
			}
		})
	}
}

func BenchmarkStreamingChatDelta(b *testing.B) {
	cases := map[string]struct {
		provider model.ModelBrokerProvider
		path     string
		event    string
	}{
		"anthropic": {model.ProviderAnthropic, "/v1/messages", "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" the quick brown fox\"}}\n\n"},
		"openai":    {model.ProviderOpenRouter, chatCompletionsPath, "data: {\"id\":\"gen-1\",\"object\":\"chat.completion.chunk\",\"created\":1765700000,\"model\":\"z-ai/glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\" the quick brown fox\"},\"finish_reason\":null}]}\n\n"},
	}
	for name, tc := range cases {
		b.Run(name, func(b *testing.B) {
			collector := NewSSEUsageCollector(UsageExtractorFor(tc.provider, tc.path))
			chunk := []byte(tc.event)
			b.ReportAllocs()
			for b.Loop() {
				_ = collector.Push(chunk)
			}
		})
	}
}
