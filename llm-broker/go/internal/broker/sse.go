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
	Usage                   *model.AnthropicTokenUsage
	Model                   string
	MessageID               string
	InvalidUsageFields      []string
	ReportedCostUsd         *float64
	HasExplicitOutputTokens bool
}

// Match the original case-sensitive map lookups. An unrelated provider field
// such as "Usage" must never create a charge or clear a valid usage record.
type usagePayload struct {
	Model         any             `json:"model,case:strict"`
	ID            any             `json:"id,case:strict"`
	Usage         any             `json:"usage,case:strict"`
	UsageMetadata any             `json:"usageMetadata,case:strict"`
	Message       json.RawMessage `json:"message,case:strict"`
	Response      json.RawMessage `json:"response,case:strict"`
}

type sseEventPayload struct {
	usagePayload
	Type       any `json:"type,case:strict"`
	Delta      any `json:"delta,case:strict"`
	Choices    any `json:"choices,case:strict"`
	Candidates any `json:"candidates,case:strict"`
}

func nestedUsagePayload(raw json.RawMessage) *usagePayload {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var nested usagePayload
	if err := json.Unmarshal(raw, &nested); err != nil {
		return nil
	}
	return &nested
}

type PayloadUsageExtractor func(payload *usagePayload) PayloadExtraction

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

func hasValidNonNegativeField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	raw, exists := m[key]
	return exists && isValidNonNegativeNumber(raw)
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
	geminiUsageFields = []string{
		"promptTokenCount",
		"candidatesTokenCount",
		"thoughtsTokenCount",
		"cachedContentTokenCount",
		"totalTokenCount",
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

func ExtractAnthropicPayloadUsage(data *usagePayload) PayloadExtraction {
	msg := nestedUsagePayload(data.Message)
	modelVal := data.Model
	if modelVal == nil && msg != nil {
		modelVal = msg.Model
	}
	idVal := data.ID
	if idVal == nil && msg != nil {
		idVal = msg.ID
	}
	rawUsage := data.Usage
	if rawUsage == nil && msg != nil {
		rawUsage = msg.Usage
	}
	usageMap := asObjectMap(rawUsage)
	return PayloadExtraction{
		Usage:                   NormalizeAnthropicUsage(usageMap),
		Model:                   nonEmptyString(modelVal),
		MessageID:               nonEmptyString(idVal),
		InvalidUsageFields:      invalidFieldsInMap(rawUsage, anthropicUsageFields),
		HasExplicitOutputTokens: hasValidNonNegativeField(usageMap, "output_tokens"),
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

func ExtractOpenRouterPayloadUsage(data *usagePayload) PayloadExtraction {
	rawUsage := asObjectMap(data.Usage)
	var reportedCost *float64
	if rawUsage != nil {
		if costVal, exists := rawUsage["cost"]; exists && isValidNonNegativeNumber(costVal) {
			f, _ := model.AsFiniteFloat64(costVal)
			reportedCost = &f
		}
	}
	return PayloadExtraction{
		Usage:                   normalizeOpenAIUsage(rawUsage, false),
		Model:                   nonEmptyString(data.Model),
		MessageID:               nonEmptyString(data.ID),
		InvalidUsageFields:      invalidFieldsInMap(rawUsage, openAIUsageFields),
		ReportedCostUsd:         reportedCost,
		HasExplicitOutputTokens: hasValidNonNegativeField(rawUsage, "completion_tokens"),
	}
}

func ExtractOpenAIResponsesUsage(data *usagePayload) PayloadExtraction {
	resp := nestedUsagePayload(data.Response)
	if resp == nil {
		resp = data
	}
	rawUsage := asObjectMap(resp.Usage)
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
		Usage:                   normalizeOpenAIUsage(chatUsage, false),
		Model:                   nonEmptyString(resp.Model),
		MessageID:               nonEmptyString(resp.ID),
		InvalidUsageFields:      invalid,
		HasExplicitOutputTokens: hasValidNonNegativeField(rawUsage, "output_tokens"),
	}
}

func normalizeGeminiUsageMetadata(rawMeta map[string]any) *model.AnthropicTokenUsage {
	if rawMeta == nil {
		return nil
	}
	promptTokens := positiveOrZero(rawMeta["promptTokenCount"])
	cachedTokens := math.Min(promptTokens, positiveOrZero(rawMeta["cachedContentTokenCount"]))
	candidatesTokens := positiveOrZero(rawMeta["candidatesTokenCount"])
	thoughtsTokens := positiveOrZero(rawMeta["thoughtsTokenCount"])
	totalTokenCount := positiveOrZero(rawMeta["totalTokenCount"])
	candidatesIncludesThoughts := totalTokenCount > 0 && thoughtsTokens > 0 && promptTokens+candidatesTokens >= totalTokenCount
	outputTokens := candidatesTokens
	if !candidatesIncludesThoughts {
		outputTokens += thoughtsTokens
	}
	u := model.AnthropicTokenUsage{
		InputTokens:              promptTokens - cachedTokens,
		OutputTokens:             outputTokens,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     cachedTokens,
	}
	if TotalTokens(u) <= 0 {
		return nil
	}
	return &u
}

func ExtractVertexChatCompletionsUsage(data *usagePayload) PayloadExtraction {
	rawUsage := asObjectMap(data.Usage)
	if data.Usage == nil && data.UsageMetadata != nil {
		rawMeta := asObjectMap(data.UsageMetadata)
		return PayloadExtraction{
			Usage:                   normalizeGeminiUsageMetadata(rawMeta),
			Model:                   nonEmptyString(data.Model),
			MessageID:               nonEmptyString(data.ID),
			InvalidUsageFields:      invalidFieldsInMap(rawMeta, geminiUsageFields),
			HasExplicitOutputTokens: hasValidNonNegativeField(rawMeta, "candidatesTokenCount") || hasValidNonNegativeField(rawMeta, "thoughtsTokenCount"),
		}
	}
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
		Usage:                   normalizeOpenAIUsage(rawUsage, true),
		Model:                   nonEmptyString(data.Model),
		MessageID:               nonEmptyString(data.ID),
		InvalidUsageFields:      invalid,
		HasExplicitOutputTokens: hasValidNonNegativeField(rawUsage, "completion_tokens") || hasValidNonNegativeField(completionDetails, "reasoning_tokens"),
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
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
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

func serializedValueChars(v any) int {
	if s, ok := v.(string); ok {
		return utf16Len(s)
	}
	if v == nil {
		return 0
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return utf16Len(string(raw))
}

func candidateDeltaChars(candidates any) int {
	arr, ok := candidates.([]any)
	if !ok {
		return 0
	}
	chars := 0
	for _, candidate := range arr {
		content := asObjectMap(asObjectMap(candidate)["content"])
		parts, ok := content["parts"].([]any)
		if !ok {
			continue
		}
		for _, part := range parts {
			record := asObjectMap(part)
			if record == nil {
				continue
			}
			chars += stringLengthSum(record, []string{"text"})
			if fc := asObjectMap(record["functionCall"]); fc != nil {
				chars += stringLengthSum(fc, []string{"name"})
				chars += serializedValueChars(fc["args"])
			}
			if exec := asObjectMap(record["executableCode"]); exec != nil {
				chars += stringLengthSum(exec, []string{"code"})
			}
		}
	}
	return chars
}

func emittedDeltaChars(data *sseEventPayload) int {
	chars := 0
	if s, ok := data.Delta.(string); ok {
		chars += utf16Len(s)
	} else if delta := asObjectMap(data.Delta); delta != nil {
		chars += stringLengthSum(delta, []string{"text", "thinking", "partial_json"})
	}
	return chars + choiceDeltaChars(data.Choices) + candidateDeltaChars(data.Candidates)
}

type SSEUsageCollector struct {
	extract             PayloadUsageExtractor
	buffered            []byte
	bufferOverflowed    bool
	skippingOversized   bool
	skipTail            []byte
	sawFinalOutputUsage bool
	Usage               *model.AnthropicTokenUsage
	Model               string
	MessageID           string
	InvalidUsageFields  []string
	ReportedCostUsd     *float64
	EmittedOutputChars  int
	ReceivedBytes       int
}

func NewSSEUsageCollector(extractor PayloadUsageExtractor) *SSEUsageCollector {
	return &SSEUsageCollector{extract: extractor}
}

func saveSkipTail(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	if len(b) > 3 {
		b = b[len(b)-3:]
	}
	return append([]byte(nil), b...)
}

func (c *SSEUsageCollector) consumeRemainderAfterOversized(chunk []byte) error {
	if len(c.skipTail) > 0 {
		combined := make([]byte, len(c.skipTail)+len(chunk))
		copy(combined, c.skipTail)
		copy(combined[len(c.skipTail):], chunk)
		if idx, sepLen := splitSSEEventBoundary(combined); idx >= 0 {
			c.skippingOversized = false
			c.skipTail = nil
			return c.pushBuffered(combined[idx+sepLen:])
		}
		c.skipTail = saveSkipTail(combined)
		return nil
	}
	if idx, sepLen := splitSSEEventBoundary(chunk); idx >= 0 {
		c.skippingOversized = false
		return c.pushBuffered(chunk[idx+sepLen:])
	}
	c.skipTail = saveSkipTail(chunk)
	return nil
}

func (c *SSEUsageCollector) pushBuffered(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	c.buffered = append(c.buffered, data...)
	overflowedNow := false
	consumed := 0
	for {
		idx, sepLen := splitSSEEventBoundary(c.buffered[consumed:])
		if idx < 0 {
			break
		}
		if idx > maxSSEMeteringBufferChars {
			c.bufferOverflowed = true
			c.sawFinalOutputUsage = false
			overflowedNow = true
		} else {
			c.processEvent(c.buffered[consumed : consumed+idx])
		}
		consumed += idx + sepLen
	}
	rem := c.buffered[consumed:]
	if len(rem)-trailingPartialSSEBoundaryLen(rem) > maxSSEMeteringBufferChars {
		c.bufferOverflowed = true
		c.sawFinalOutputUsage = false
		c.skippingOversized = true
		c.skipTail = saveSkipTail(rem)
		c.buffered = nil
		return errors.New("LLM broker SSE metering buffer exceeded cap")
	}
	c.buffered = c.buffered[:copy(c.buffered, rem)]
	if overflowedNow {
		return errors.New("LLM broker SSE metering buffer exceeded cap")
	}
	return nil
}

func (c *SSEUsageCollector) Push(chunk []byte) error {
	c.ReceivedBytes += len(chunk)
	if c.skippingOversized {
		return c.consumeRemainderAfterOversized(chunk)
	}
	return c.pushBuffered(chunk)
}

func (c *SSEUsageCollector) Finish() {
	if c.skippingOversized {
		c.skipTail = nil
		c.buffered = nil
		return
	}
	if trailing := bytes.TrimSpace(c.buffered); len(trailing) > 0 {
		c.processEvent(trailing)
	}
	c.buffered = nil
}

func (c *SSEUsageCollector) ToMeteredUsage(aborted bool, requestBodyBytes int) MeteredUsage {
	hasFinalOutputUsage := c.sawFinalOutputUsage
	if !aborted && c.bufferOverflowed && !hasFinalOutputUsage {
		aborted = true
	}
	if !aborted {
		return MeteredUsage{
			Usage:           c.Usage,
			Model:           c.Model,
			MessageID:       c.MessageID,
			ReportedCostUsd: c.ReportedCostUsd,
		}
	}
	estimatedOutputTokens := 0.0
	if !hasFinalOutputUsage {
		if c.bufferOverflowed && c.ReceivedBytes > 0 {
			fallbackChars := math.Max(float64(c.EmittedOutputChars), float64(c.ReceivedBytes))
			estimatedOutputTokens = math.Max(1, math.Ceil(fallbackChars/charsPerFallbackToken))
		} else if c.EmittedOutputChars > 0 {
			estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.EmittedOutputChars)/charsPerFallbackToken))
		} else if c.ReceivedBytes > 0 {
			estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.ReceivedBytes)/charsPerFallbackToken))
		}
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
	} else if estimatedOutputTokens > 0 || estimatedInputTokens > 0 {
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

func sseEventData(raw []byte) []byte {
	var data []byte
	dataLines := 0
	for len(raw) > 0 {
		var line []byte
		line, raw, _ = bytes.Cut(raw, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		value = bytes.TrimLeft(value, " \t")
		if dataLines == 0 {
			data = value
		} else {
			if dataLines == 1 {
				data = bytes.Clone(data)
			}
			data = append(append(data, '\n'), value...)
		}
		dataLines++
	}
	return bytes.TrimSpace(data)
}

func trailingPartialSSEBoundaryLen(b []byte) int {
	switch {
	case bytes.HasSuffix(b, []byte("\r\n\r")):
		return 3
	case bytes.HasSuffix(b, []byte("\r\n")), bytes.HasSuffix(b, []byte("\n\r")):
		return 2
	case bytes.HasSuffix(b, []byte("\r")), bytes.HasSuffix(b, []byte("\n")):
		return 1
	default:
		return 0
	}
}

func hasNonEmptyStringField(items []any, field string) bool {
	for _, item := range items {
		if m := asObjectMap(item); m != nil && nonEmptyString(m[field]) != "" {
			return true
		}
	}
	return false
}

func isTerminalUsageEvent(parsed *sseEventPayload, extracted PayloadExtraction, deltaChars int) bool {
	if !extracted.HasExplicitOutputTokens {
		return false
	}
	if parsed.Usage == nil && len(parsed.Response) == 0 && parsed.UsageMetadata == nil {
		return false
	}
	eventType := nonEmptyString(parsed.Type)
	switch eventType {
	case "message_delta", "message_stop", "response.completed", "response.incomplete", "response.failed":
		return true
	case "message_start", "content_block_start", "content_block_delta", "content_block_stop":
		return false
	}
	if strings.HasPrefix(eventType, "response.") {
		return false
	}
	if parsed.Choices != nil {
		choices, ok := parsed.Choices.([]any)
		return ok && (len(choices) == 0 || hasNonEmptyStringField(choices, "finish_reason"))
	}
	if parsed.Candidates != nil {
		candidates, ok := parsed.Candidates.([]any)
		return ok && (len(candidates) == 0 || hasNonEmptyStringField(candidates, "finishReason"))
	}
	return deltaChars == 0
}

func (c *SSEUsageCollector) processEvent(raw []byte) {
	data := sseEventData(raw)
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return
	}
	var parsed sseEventPayload
	if err := json.Unmarshal(data, &parsed); err != nil {
		return
	}
	deltaChars := emittedDeltaChars(&parsed)
	c.EmittedOutputChars += deltaChars
	extracted := c.extract(&parsed.usagePayload)
	if isTerminalUsageEvent(&parsed, extracted, deltaChars) {
		c.sawFinalOutputUsage = true
	} else if deltaChars > 0 {
		c.sawFinalOutputUsage = false
	}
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
