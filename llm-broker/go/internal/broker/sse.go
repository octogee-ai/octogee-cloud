package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

const (
	maxSSEMeteringBufferChars = 1_000_000
	charsPerFallbackToken     = 4.0
)

type PayloadExtraction struct {
	Usage              *model.AnthropicTokenUsage
	Model              string
	MessageID          string
	InvalidUsageFields []string
	ReportedCostUsd    *float64
}

type PayloadUsageExtractor func(payload any) PayloadExtraction

type MeteredUsage struct {
	Usage           *model.AnthropicTokenUsage
	Model           string
	MessageID       string
	ReportedCostUsd *float64
}

func asObjectMap(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

func nonEmptyString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func isValidNonNegativeNumber(v any) bool {
	f, ok := model.AsFiniteFloat64(v)
	return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0
}

var (
	anthropicUsageFields = []string{
		"input_tokens",
		"output_tokens",
		"cache_creation_input_tokens",
		"cache_read_input_tokens",
	}
	openAIUsageFields = []string{
		"prompt_tokens",
		"completion_tokens",
		"total_tokens",
	}
)

func invalidFieldsInMap(v any, fields []string) []string {
	m := asObjectMap(v)
	if m == nil {
		return nil
	}
	var invalid []string
	for _, field := range fields {
		raw, exists := m[field]
		if !exists {
			continue
		}
		if !isValidNonNegativeNumber(raw) {
			invalid = append(invalid, field)
		}
	}
	return invalid
}

func ExtractAnthropicPayloadUsage(payload any) PayloadExtraction {
	data := asObjectMap(payload)
	if data == nil {
		return PayloadExtraction{}
	}
	msg := asObjectMap(data["message"])
	modelVal := data["model"]
	if modelVal == nil && msg != nil {
		modelVal = msg["model"]
	}
	idVal := data["id"]
	if idVal == nil && msg != nil {
		idVal = msg["id"]
	}
	rawUsage := data["usage"]
	if rawUsage == nil && msg != nil {
		rawUsage = msg["usage"]
	}
	return PayloadExtraction{
		Usage:              NormalizeAnthropicUsage(asObjectMap(rawUsage)),
		Model:              nonEmptyString(modelVal),
		MessageID:          nonEmptyString(idVal),
		InvalidUsageFields: invalidFieldsInMap(rawUsage, anthropicUsageFields),
	}
}

func openAIOutputTokens(data map[string]any, includeReasoning bool) float64 {
	completionTokens := positiveOrZero(data["completion_tokens"])
	if !includeReasoning {
		return completionTokens
	}
	details := asObjectMap(data["completion_tokens_details"])
	reasoningTokens := positiveOrZero(details["reasoning_tokens"])
	promptTokens := positiveOrZero(data["prompt_tokens"])
	totalTokenCount := positiveOrZero(data["total_tokens"])
	completionIncludesReasoning := totalTokenCount > 0 && reasoningTokens > 0 && promptTokens+completionTokens >= totalTokenCount
	if completionIncludesReasoning {
		return completionTokens
	}
	return completionTokens + reasoningTokens
}

func normalizeOpenAIUsage(rawUsage map[string]any, includeReasoning bool) *model.AnthropicTokenUsage {
	if rawUsage == nil {
		return nil
	}
	details := asObjectMap(rawUsage["prompt_tokens_details"])
	promptTokens := positiveOrZero(rawUsage["prompt_tokens"])
	cachedTokens := math.Min(promptTokens, positiveOrZero(details["cached_tokens"]))
	u := model.AnthropicTokenUsage{
		InputTokens:              promptTokens - cachedTokens,
		OutputTokens:             openAIOutputTokens(rawUsage, includeReasoning),
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     cachedTokens,
	}
	if TotalTokens(u) <= 0 {
		return nil
	}
	return &u
}

func ExtractOpenRouterPayloadUsage(payload any) PayloadExtraction {
	data := asObjectMap(payload)
	if data == nil {
		return PayloadExtraction{}
	}
	rawUsage := asObjectMap(data["usage"])
	var reportedCost *float64
	if rawUsage != nil {
		if costVal, exists := rawUsage["cost"]; exists && isValidNonNegativeNumber(costVal) {
			f, _ := model.AsFiniteFloat64(costVal)
			reportedCost = &f
		}
	}
	return PayloadExtraction{
		Usage:              normalizeOpenAIUsage(rawUsage, false),
		Model:              nonEmptyString(data["model"]),
		MessageID:          nonEmptyString(data["id"]),
		InvalidUsageFields: invalidFieldsInMap(rawUsage, openAIUsageFields),
		ReportedCostUsd:    reportedCost,
	}
}

func ExtractOpenAIResponsesUsage(payload any) PayloadExtraction {
	data := asObjectMap(payload)
	if data == nil {
		return PayloadExtraction{}
	}
	resp := asObjectMap(data["response"])
	if resp == nil {
		resp = data
	}
	rawUsage := asObjectMap(resp["usage"])
	details := asObjectMap(rawUsage["input_tokens_details"])
	var chatUsage map[string]any
	if rawUsage != nil {
		chatUsage = map[string]any{
			"prompt_tokens":         rawUsage["input_tokens"],
			"completion_tokens":     rawUsage["output_tokens"],
			"total_tokens":          rawUsage["total_tokens"],
			"prompt_tokens_details": details,
		}
	}
	invalid := invalidFieldsInMap(rawUsage, []string{"input_tokens", "output_tokens", "total_tokens"})
	for _, f := range invalidFieldsInMap(details, []string{"cached_tokens"}) {
		invalid = append(invalid, "input_tokens_details."+f)
	}
	return PayloadExtraction{
		Usage:              normalizeOpenAIUsage(chatUsage, false),
		Model:              nonEmptyString(resp["model"]),
		MessageID:          nonEmptyString(resp["id"]),
		InvalidUsageFields: invalid,
	}
}

func ExtractVertexChatCompletionsUsage(payload any) PayloadExtraction {
	data := asObjectMap(payload)
	if data == nil {
		return PayloadExtraction{}
	}
	rawUsage := asObjectMap(data["usage"])
	promptDetails := asObjectMap(rawUsage["prompt_tokens_details"])
	completionDetails := asObjectMap(rawUsage["completion_tokens_details"])
	invalid := invalidFieldsInMap(rawUsage, openAIUsageFields)
	for _, f := range invalidFieldsInMap(promptDetails, []string{"cached_tokens"}) {
		invalid = append(invalid, "prompt_tokens_details."+f)
	}
	for _, f := range invalidFieldsInMap(completionDetails, []string{"reasoning_tokens"}) {
		invalid = append(invalid, "completion_tokens_details."+f)
	}
	return PayloadExtraction{
		Usage:              normalizeOpenAIUsage(rawUsage, true),
		Model:              nonEmptyString(data["model"]),
		MessageID:          nonEmptyString(data["id"]),
		InvalidUsageFields: invalid,
	}
}

func UsageExtractorFor(provider model.ModelBrokerProvider, pathname string) PayloadUsageExtractor {
	if (provider == model.ProviderOpenAI || provider == model.ProviderMeta) && pathname == "/v1/responses" {
		return ExtractOpenAIResponsesUsage
	}
	if provider == model.ProviderVertex {
		if pathname == chatCompletionsPath {
			return ExtractVertexChatCompletionsUsage
		}
		return ExtractAnthropicPayloadUsage
	}
	if provider == model.ProviderAnthropic {
		return ExtractAnthropicPayloadUsage
	}
	return ExtractOpenRouterPayloadUsage
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func stringLengthSum(record map[string]any, keys []string) int {
	chars := 0
	for _, k := range keys {
		if s, ok := record[k].(string); ok {
			chars += utf16Len(s)
		}
	}
	return chars
}

func toolCallArgumentChars(toolCalls any) int {
	arr, ok := toolCalls.([]any)
	if !ok {
		return 0
	}
	chars := 0
	for _, call := range arr {
		fn := asObjectMap(asObjectMap(call)["function"])
		if fn != nil {
			if args, ok := fn["arguments"].(string); ok {
				chars += utf16Len(args)
			}
		}
	}
	return chars
}

func choiceDeltaChars(choices any) int {
	arr, ok := choices.([]any)
	if !ok {
		return 0
	}
	chars := 0
	for _, choice := range arr {
		delta := asObjectMap(asObjectMap(choice)["delta"])
		if delta == nil {
			continue
		}
		chars += stringLengthSum(delta, []string{"content", "reasoning", "reasoning_content"})
		chars += toolCallArgumentChars(delta["tool_calls"])
	}
	return chars
}

func emittedDeltaCharsFromPayload(payload any) int {
	data := asObjectMap(payload)
	if data == nil {
		return 0
	}
	chars := 0
	if s, ok := data["delta"].(string); ok {
		chars += utf16Len(s)
	} else if delta := asObjectMap(data["delta"]); delta != nil {
		chars += stringLengthSum(delta, []string{"text", "thinking", "partial_json"})
	}
	return chars + choiceDeltaChars(data["choices"])
}

type SSEUsageCollector struct {
	extract            PayloadUsageExtractor
	buffered           []byte
	bufferOverflowed   bool
	Usage              *model.AnthropicTokenUsage
	Model              string
	MessageID          string
	InvalidUsageFields []string
	ReportedCostUsd    *float64
	EmittedOutputChars int
	ReceivedBytes      int
}

func NewSSEUsageCollector(extractor PayloadUsageExtractor) *SSEUsageCollector {
	return &SSEUsageCollector{extract: extractor}
}

func (c *SSEUsageCollector) Push(chunk []byte) error {
	c.ReceivedBytes += len(chunk)
	if c.bufferOverflowed {
		return nil
	}
	c.buffered = append(c.buffered, chunk...)
	if len(c.buffered) > maxSSEMeteringBufferChars {
		c.bufferOverflowed = true
		c.buffered = nil
		return errors.New("LLM broker SSE metering buffer exceeded cap")
	}
	c.processCompleteEvents()
	return nil
}

func (c *SSEUsageCollector) Finish() {
	if c.bufferOverflowed {
		return
	}
	trailing := strings.TrimSpace(string(c.buffered))
	if trailing != "" {
		c.processEvent(trailing)
	}
	c.buffered = nil
}

func (c *SSEUsageCollector) ToMeteredUsage(aborted bool, requestBodyBytes int) MeteredUsage {
	if !aborted {
		return MeteredUsage{
			Usage:           c.Usage,
			Model:           c.Model,
			MessageID:       c.MessageID,
			ReportedCostUsd: c.ReportedCostUsd,
		}
	}
	estimatedOutputTokens := 0.0
	if c.EmittedOutputChars > 0 {
		estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.EmittedOutputChars)/charsPerFallbackToken))
	} else if c.ReceivedBytes > 0 {
		estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.ReceivedBytes)/charsPerFallbackToken))
	}
	estimatedInputTokens := 0.0
	if requestBodyBytes > 0 {
		estimatedInputTokens = math.Max(1, math.Ceil(float64(requestBodyBytes)/charsPerFallbackToken))
	}
	usage := c.Usage
	if usage != nil {
		promptTokens := usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens
		inTok := usage.InputTokens
		if promptTokens == 0 && estimatedInputTokens > 0 {
			inTok = estimatedInputTokens
		}
		cp := model.AnthropicTokenUsage{
			InputTokens:              inTok,
			OutputTokens:             math.Max(usage.OutputTokens, estimatedOutputTokens),
			CacheCreationInputTokens: usage.CacheCreationInputTokens,
			CacheReadInputTokens:     usage.CacheReadInputTokens,
		}
		usage = &cp
	} else if estimatedOutputTokens > 0 {
		usage = &model.AnthropicTokenUsage{
			InputTokens:  estimatedInputTokens,
			OutputTokens: estimatedOutputTokens,
		}
	}
	return MeteredUsage{
		Usage:           usage,
		Model:           c.Model,
		MessageID:       c.MessageID,
		ReportedCostUsd: c.ReportedCostUsd,
	}
}

func splitSSEEventBoundary(b []byte) (idx int, sepLen int) {
	n := len(b)
	for i := 0; i < n; i++ {
		if b[i] == '\n' {
			if i+1 < n && b[i+1] == '\n' {
				return i, 2
			}
			if i+2 < n && b[i+1] == '\r' && b[i+2] == '\n' {
				return i, 3
			}
		} else if b[i] == '\r' && i+1 < n && b[i+1] == '\n' {
			if i+2 < n && b[i+2] == '\n' {
				return i, 3
			}
			if i+3 < n && b[i+2] == '\r' && b[i+3] == '\n' {
				return i, 4
			}
		}
	}
	return -1, 0
}

func (c *SSEUsageCollector) processCompleteEvents() {
	for {
		idx, sepLen := splitSSEEventBoundary(c.buffered)
		if idx < 0 {
			return
		}
		part := string(c.buffered[:idx])
		c.buffered = c.buffered[idx+sepLen:]
		c.processEvent(part)
	}
}

func (c *SSEUsageCollector) processEvent(raw string) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var dataLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimLeft(line[len("data:"):], " \t")
			dataLines = append(dataLines, val)
		}
	}
	data := strings.TrimSpace(strings.Join(dataLines, "\n"))
	if data == "" || data == "[DONE]" {
		return
	}
	var parsed any
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return
	}
	c.EmittedOutputChars += emittedDeltaCharsFromPayload(parsed)
	extracted := c.extract(parsed)
	c.Usage = MergeAnthropicUsage(c.Usage, extracted.Usage)
	if extracted.Model != "" {
		c.Model = extracted.Model
	}
	if extracted.MessageID != "" {
		c.MessageID = extracted.MessageID
	}
	if extracted.ReportedCostUsd != nil {
		c.ReportedCostUsd = extracted.ReportedCostUsd
	}
	if len(extracted.InvalidUsageFields) > 0 {
		c.InvalidUsageFields = append(c.InvalidUsageFields, extracted.InvalidUsageFields...)
	}
}

func copyBytes(b []byte) []byte {
	return bytes.Clone(b)
}
