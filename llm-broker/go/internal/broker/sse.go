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
	maxSSEMeteringBufferChars  = 1_000_000
	charsPerFallbackToken      = 4.0
	maxSSEEventPrefixScanBytes = 4096
	maxSSEHeaderScanBytes      = 16 * 1024
)

type PayloadExtraction struct {
	Usage                   *model.AnthropicTokenUsage
	Model                   string
	MessageID               string
	InvalidUsageFields      []string
	ReportedCostUsd         *float64
	HasExplicitOutputTokens bool
	ReasoningOutputTokens   float64
}

// Match exact case-sensitive JSON keys via map[string]json.RawMessage so an
// unrelated provider field such as "Usage" or "UsageMetadata" can never create
// a charge or overwrite valid usage under encoding/json's case-insensitive
// struct matching.
type usagePayload struct {
	Model         any
	ModelVersion  any
	ID            any
	ResponseID    any
	Usage         any
	UsageMetadata any
	Message       json.RawMessage
	Response      json.RawMessage
}

type sseEventPayload struct {
	usagePayload
	Type       any
	Delta      any
	Choices    any
	Candidates any
}

func decodeExactJSONValue(fields map[string]json.RawMessage, key string) any {
	raw, ok := fields[key]
	if !ok || len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return v
}

func rawJSONObject(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	return trimmed
}

func (p *usagePayload) populateFromFields(fields map[string]json.RawMessage) {
	*p = usagePayload{
		Model:         decodeExactJSONValue(fields, "model"),
		ModelVersion:  decodeExactJSONValue(fields, "modelVersion"),
		ID:            decodeExactJSONValue(fields, "id"),
		ResponseID:    decodeExactJSONValue(fields, "responseId"),
		Usage:         decodeExactJSONValue(fields, "usage"),
		UsageMetadata: decodeExactJSONValue(fields, "usageMetadata"),
		Message:       rawJSONObject(fields["message"]),
		Response:      rawJSONObject(fields["response"]),
	}
}

func (p *usagePayload) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	p.populateFromFields(fields)
	return nil
}

func (p *sseEventPayload) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	p.usagePayload.populateFromFields(fields)
	p.Type = decodeExactJSONValue(fields, "type")
	p.Delta = decodeExactJSONValue(fields, "delta")
	p.Choices = decodeExactJSONValue(fields, "choices")
	p.Candidates = decodeExactJSONValue(fields, "candidates")
	return nil
}

func nestedUsagePayload(raw json.RawMessage) *usagePayload {
	trimmed := rawJSONObject(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var nested usagePayload
	if err := json.Unmarshal(trimmed, &nested); err != nil {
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

func validNonNegativeField(m map[string]any, key string) *float64 {
	if m == nil {
		return nil
	}
	raw, exists := m[key]
	if !exists {
		return nil
	}
	f, ok := model.AsFiniteFloat64(raw)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return nil
	}
	return &f
}

func hasValidNonNegativeField(m map[string]any, key string) bool {
	return validNonNegativeField(m, key) != nil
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
		"toolUsePromptTokenCount",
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

func openAIOutputTokens(data map[string]any, includeReasoning bool) (outputTokens float64, reasoningTokens float64) {
	completionCount := validNonNegativeField(data, "completion_tokens")
	completionTokens := 0.0
	if completionCount != nil {
		completionTokens = *completionCount
	}
	if !includeReasoning {
		return completionTokens, 0
	}
	details := asObjectMap(data["completion_tokens_details"])
	if reasoningCount := validNonNegativeField(details, "reasoning_tokens"); reasoningCount != nil {
		reasoningTokens = *reasoningCount
	}
	promptTokens := positiveOrZero(data["prompt_tokens"])
	totalTokenCount := positiveOrZero(data["total_tokens"])
	completionIncludesReasoning := totalTokenCount > 0 && reasoningTokens > 0 && promptTokens+completionTokens >= totalTokenCount
	if completionIncludesReasoning {
		return completionTokens, reasoningTokens
	}
	return completionTokens + reasoningTokens, reasoningTokens
}

func normalizeOpenAIUsage(rawUsage map[string]any, includeReasoning bool) (*model.AnthropicTokenUsage, float64) {
	if rawUsage == nil {
		return nil, 0
	}
	details := asObjectMap(rawUsage["prompt_tokens_details"])
	promptTokens := positiveOrZero(rawUsage["prompt_tokens"])
	cachedTokens := math.Min(promptTokens, positiveOrZero(details["cached_tokens"]))
	outputTokens, reasoningTokens := openAIOutputTokens(rawUsage, includeReasoning)
	u := model.AnthropicTokenUsage{
		InputTokens:              promptTokens - cachedTokens,
		OutputTokens:             outputTokens,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     cachedTokens,
	}
	if TotalTokens(u) <= 0 {
		return nil, 0
	}
	return &u, reasoningTokens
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
	usage, _ := normalizeOpenAIUsage(rawUsage, false)
	return PayloadExtraction{
		Usage:                   usage,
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
	usage, _ := normalizeOpenAIUsage(chatUsage, false)
	return PayloadExtraction{
		Usage:                   usage,
		Model:                   nonEmptyString(resp.Model),
		MessageID:               nonEmptyString(resp.ID),
		InvalidUsageFields:      invalid,
		HasExplicitOutputTokens: hasValidNonNegativeField(rawUsage, "output_tokens"),
	}
}

func normalizeGeminiUsageMetadata(rawMeta map[string]any) (*model.AnthropicTokenUsage, float64) {
	if rawMeta == nil {
		return nil, 0
	}
	promptTokens := positiveOrZero(rawMeta["promptTokenCount"])
	toolUsePromptTokens := positiveOrZero(rawMeta["toolUsePromptTokenCount"])
	totalPromptTokens := promptTokens + toolUsePromptTokens
	cachedTokens := math.Min(totalPromptTokens, positiveOrZero(rawMeta["cachedContentTokenCount"]))
	candidatesTokens := 0.0
	if candidatesCount := validNonNegativeField(rawMeta, "candidatesTokenCount"); candidatesCount != nil {
		candidatesTokens = *candidatesCount
	}
	thoughtsTokens := 0.0
	if thoughtsCount := validNonNegativeField(rawMeta, "thoughtsTokenCount"); thoughtsCount != nil {
		thoughtsTokens = *thoughtsCount
	}
	totalTokenCount := positiveOrZero(rawMeta["totalTokenCount"])
	candidatesIncludesThoughts := totalTokenCount > 0 && thoughtsTokens > 0 && totalPromptTokens+candidatesTokens >= totalTokenCount
	outputTokens := candidatesTokens
	if !candidatesIncludesThoughts {
		outputTokens += thoughtsTokens
	}
	u := model.AnthropicTokenUsage{
		InputTokens:              totalPromptTokens - cachedTokens,
		OutputTokens:             outputTokens,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     cachedTokens,
	}
	if TotalTokens(u) <= 0 {
		return nil, 0
	}
	return &u, thoughtsTokens
}

func ExtractVertexChatCompletionsUsage(data *usagePayload) PayloadExtraction {
	modelName := nonEmptyString(data.Model)
	if modelName == "" {
		modelName = nonEmptyString(data.ModelVersion)
	}
	messageID := nonEmptyString(data.ID)
	if messageID == "" {
		messageID = nonEmptyString(data.ResponseID)
	}
	rawUsage := asObjectMap(data.Usage)
	if data.Usage == nil && data.UsageMetadata != nil {
		rawMeta := asObjectMap(data.UsageMetadata)
		usage, reasoningTokens := normalizeGeminiUsageMetadata(rawMeta)
		candidatesCount := validNonNegativeField(rawMeta, "candidatesTokenCount")
		return PayloadExtraction{
			Usage:                   usage,
			Model:                   modelName,
			MessageID:               messageID,
			InvalidUsageFields:      invalidFieldsInMap(rawMeta, geminiUsageFields),
			HasExplicitOutputTokens: candidatesCount != nil,
			ReasoningOutputTokens:   reasoningTokens,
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
	usage, reasoningTokens := normalizeOpenAIUsage(rawUsage, true)
	completionCount := validNonNegativeField(rawUsage, "completion_tokens")
	return PayloadExtraction{
		Usage:                   usage,
		Model:                   modelName,
		MessageID:               messageID,
		InvalidUsageFields:      invalid,
		HasExplicitOutputTokens: completionCount != nil,
		ReasoningOutputTokens:   reasoningTokens,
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

type emittedCharCounts struct {
	visible   int
	reasoning int
}

func (e emittedCharCounts) total() int {
	return e.visible + e.reasoning
}

func (e *emittedCharCounts) add(other emittedCharCounts) {
	e.visible += other.visible
	e.reasoning += other.reasoning
}

func choiceDeltaChars(choices any) emittedCharCounts {
	arr, ok := choices.([]any)
	if !ok {
		return emittedCharCounts{}
	}
	var counts emittedCharCounts
	for _, choice := range arr {
		delta := asObjectMap(asObjectMap(choice)["delta"])
		if delta == nil {
			continue
		}
		counts.visible += stringLengthSum(delta, []string{"content"})
		counts.visible += toolCallArgumentChars(delta["tool_calls"])
		counts.reasoning += stringLengthSum(delta, []string{"reasoning", "reasoning_content"})
	}
	return counts
}

func serializedValueChars(v any) int {
	if s, ok := v.(string); ok {
		return utf16Len(s)
	}
	if v == nil {
		return 0
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 0
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	return utf16Len(string(raw))
}

func candidateDeltaChars(candidates any) emittedCharCounts {
	arr, ok := candidates.([]any)
	if !ok {
		return emittedCharCounts{}
	}
	var counts emittedCharCounts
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
			textChars := stringLengthSum(record, []string{"text"})
			if thought, _ := record["thought"].(bool); thought {
				counts.reasoning += textChars
			} else {
				counts.visible += textChars
			}
			if fc := asObjectMap(record["functionCall"]); fc != nil {
				counts.visible += stringLengthSum(fc, []string{"name"})
				counts.visible += serializedValueChars(fc["args"])
			}
			if exec := asObjectMap(record["executableCode"]); exec != nil {
				counts.visible += stringLengthSum(exec, []string{"code"})
			}
		}
	}
	return counts
}

func emittedDeltaChars(data *sseEventPayload) emittedCharCounts {
	var counts emittedCharCounts
	if s, ok := data.Delta.(string); ok {
		counts.visible += utf16Len(s)
	} else if delta := asObjectMap(data.Delta); delta != nil {
		counts.visible += stringLengthSum(delta, []string{"text", "partial_json"})
		counts.reasoning += stringLengthSum(delta, []string{"thinking"})
	}
	counts.add(choiceDeltaChars(data.Choices))
	counts.add(candidateDeltaChars(data.Candidates))
	return counts
}

type SSEUsageCollector struct {
	extract                    PayloadUsageExtractor
	buffered                   []byte
	bufferOverflowed           bool
	skippingOversized          bool
	skippingNonOutputLifecycle bool
	skipTail                   []byte
	skippedOutputEventBytes    int
	sawFinalOutputUsage        bool
	emittedVisibleChars        int
	emittedReasoningChars      int
	reportedReasoningTokens    float64
	Usage                      *model.AnthropicTokenUsage
	Model                      string
	MessageID                  string
	InvalidUsageFields         []string
	ReportedCostUsd            *float64
	EmittedOutputChars         int
	ReceivedBytes              int
}

func NewSSEUsageCollector(extractor PayloadUsageExtractor) *SSEUsageCollector {
	return &SSEUsageCollector{extract: extractor}
}

func isNonOutputLifecycleEventType(eventType string) bool {
	switch eventType {
	case "response.created", "response.queued", "response.in_progress",
		"response.completed", "response.incomplete", "response.failed",
		"message_start", "message_stop", "ping":
		return true
	default:
		return false
	}
}

func skipJSONTokenValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	var closeDelim json.Delim
	switch delim {
	case '{':
		closeDelim = '}'
	case '[':
		closeDelim = ']'
	default:
		return nil
	}
	for {
		if !dec.More() {
			end, err := dec.Token()
			if err != nil {
				return err
			}
			if end != closeDelim {
				return errors.New("mismatched JSON delimiter")
			}
			return nil
		}
		if delim == '{' {
			if _, err := dec.Token(); err != nil {
				return err
			}
		}
		if err := skipJSONTokenValue(dec); err != nil {
			return err
		}
	}
}

func extractTopLevelJSONTypePrefix(data []byte) string {
	if len(data) > maxSSEEventPrefixScanBytes {
		data = data[:maxSSEEventPrefixScanBytes]
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return ""
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ""
		}
		key, ok := keyTok.(string)
		if !ok {
			return ""
		}
		if key == "type" {
			valTok, err := dec.Token()
			if err != nil {
				return ""
			}
			if s, ok := valTok.(string); ok {
				return s
			}
			return ""
		}
		if err := skipJSONTokenValue(dec); err != nil {
			return ""
		}
	}
	return ""
}

func isNonOutputLifecycleSSEEvent(raw []byte) bool {
	rem := raw
	if len(rem) > maxSSEHeaderScanBytes {
		rem = rem[:maxSSEHeaderScanBytes]
	}
	var eventName string
	var dataPrefix []byte
	for len(rem) > 0 && len(dataPrefix) < maxSSEEventPrefixScanBytes {
		var line []byte
		line, rem, _ = bytes.Cut(rem, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if val, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			eventName = string(bytes.TrimSpace(val))
			continue
		}
		if val, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			val = bytes.TrimLeft(val, " \t")
			remaining := maxSSEEventPrefixScanBytes - len(dataPrefix)
			if len(dataPrefix) > 0 {
				if remaining <= 1 {
					break
				}
				dataPrefix = append(dataPrefix, '\n')
				remaining--
			}
			if len(val) > remaining {
				val = val[:remaining]
			}
			dataPrefix = append(dataPrefix, val...)
		}
	}
	if dataType := extractTopLevelJSONTypePrefix(bytes.TrimSpace(dataPrefix)); dataType != "" {
		return isNonOutputLifecycleEventType(dataType)
	}
	return isNonOutputLifecycleEventType(eventName)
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
			if !c.skippingNonOutputLifecycle && idx > len(c.skipTail) {
				c.skippedOutputEventBytes += idx - len(c.skipTail)
			}
			c.skippingOversized = false
			c.skippingNonOutputLifecycle = false
			c.skipTail = nil
			return c.pushBuffered(combined[idx+sepLen:])
		}
		if !c.skippingNonOutputLifecycle {
			c.skippedOutputEventBytes += len(chunk)
		}
		c.skipTail = saveSkipTail(combined)
		return nil
	}
	if idx, sepLen := splitSSEEventBoundary(chunk); idx >= 0 {
		if !c.skippingNonOutputLifecycle {
			c.skippedOutputEventBytes += idx
		}
		c.skippingOversized = false
		c.skippingNonOutputLifecycle = false
		return c.pushBuffered(chunk[idx+sepLen:])
	}
	if !c.skippingNonOutputLifecycle {
		c.skippedOutputEventBytes += len(chunk)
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
		ev := c.buffered[consumed : consumed+idx]
		if idx > maxSSEMeteringBufferChars {
			c.bufferOverflowed = true
			if !isNonOutputLifecycleSSEEvent(ev) {
				c.sawFinalOutputUsage = false
				c.skippedOutputEventBytes += idx
			}
			overflowedNow = true
		} else {
			c.processEvent(ev)
		}
		consumed += idx + sepLen
	}
	rem := c.buffered[consumed:]
	if len(rem)-trailingPartialSSEBoundaryLen(rem) > maxSSEMeteringBufferChars {
		c.bufferOverflowed = true
		nonOutputLifecycle := isNonOutputLifecycleSSEEvent(rem)
		if !nonOutputLifecycle {
			c.sawFinalOutputUsage = false
			c.skippedOutputEventBytes += len(rem)
		}
		c.skippingOversized = true
		c.skippingNonOutputLifecycle = nonOutputLifecycle
		c.skipTail = saveSkipTail(rem)
		c.buffered = nil
		return errors.New("LLM broker SSE metering buffer exceeded cap")
	}
	if len(rem) == 0 {
		if cap(c.buffered) > maxSSEMeteringBufferChars {
			c.buffered = nil
		} else {
			c.buffered = c.buffered[:0]
		}
	} else if cap(c.buffered) > maxSSEMeteringBufferChars {
		c.buffered = bytes.Clone(rem)
	} else {
		c.buffered = c.buffered[:copy(c.buffered, rem)]
	}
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
		c.skippingOversized = false
		c.skippingNonOutputLifecycle = false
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
		if c.skippedOutputEventBytes > 0 {
			if c.reportedReasoningTokens > 0 {
				estVisible := math.Max(1, math.Ceil(float64(c.emittedVisibleChars+c.skippedOutputEventBytes)/charsPerFallbackToken))
				estReasoning := 0.0
				if c.emittedReasoningChars > 0 {
					estReasoning = math.Max(1, math.Ceil(float64(c.emittedReasoningChars)/charsPerFallbackToken))
				}
				estimatedOutputTokens = estVisible + math.Max(c.reportedReasoningTokens, estReasoning)
			} else {
				fallbackChars := float64(c.EmittedOutputChars + c.skippedOutputEventBytes)
				estimatedOutputTokens = math.Max(1, math.Ceil(fallbackChars/charsPerFallbackToken))
			}
		} else if c.reportedReasoningTokens > 0 {
			estVisible := 0.0
			if c.emittedVisibleChars > 0 {
				estVisible = math.Max(1, math.Ceil(float64(c.emittedVisibleChars)/charsPerFallbackToken))
			}
			estReasoning := 0.0
			if c.emittedReasoningChars > 0 {
				estReasoning = math.Max(1, math.Ceil(float64(c.emittedReasoningChars)/charsPerFallbackToken))
			}
			estimatedOutputTokens = estVisible + math.Max(c.reportedReasoningTokens, estReasoning)
		} else if c.EmittedOutputChars > 0 {
			estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.EmittedOutputChars)/charsPerFallbackToken))
		} else if !c.bufferOverflowed && c.ReceivedBytes > 0 {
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
	deltaCounts := emittedDeltaChars(&parsed)
	deltaChars := deltaCounts.total()
	c.emittedVisibleChars += deltaCounts.visible
	c.emittedReasoningChars += deltaCounts.reasoning
	c.EmittedOutputChars += deltaChars
	extracted := c.extract(&parsed.usagePayload)
	if isTerminalUsageEvent(&parsed, extracted, deltaChars) {
		c.sawFinalOutputUsage = true
	} else if deltaChars > 0 {
		c.sawFinalOutputUsage = false
	}
	c.Usage = MergeAnthropicUsage(c.Usage, extracted.Usage)
	if extracted.ReasoningOutputTokens > c.reportedReasoningTokens {
		c.reportedReasoningTokens = extracted.ReasoningOutputTokens
	}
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
