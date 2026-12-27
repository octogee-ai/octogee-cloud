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
	maxSSEMeteringBufferChars     = 1_000_000
	charsPerFallbackToken         = 4.0
	maxOversizedScannerTokenBytes = 128
	maxOversizedUsageBytes        = 4096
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

type oversizedEventKind int

const (
	oversizedKindOutput oversizedEventKind = iota
	oversizedKindComment
	oversizedKindLifecycle
	oversizedKindSnapshot
)

type sseLineMode uint8

const (
	sseLineStart sseLineMode = iota
	sseLineComment
	sseLineEventLeadWS
	sseLineEvent
	sseLineDataLeadWS
	sseLineData
	sseLineIgnore
)

type jsonKeyKind uint8

const (
	jsonKeyNone jsonKeyKind = iota
	jsonKeyType
	jsonKeyID
	jsonKeyModel
	jsonKeyUsage
	jsonKeyResponse
)

type jsonTypeScanner struct {
	started               bool
	done                  bool
	invalid               bool
	depth                 int
	inString              bool
	escaped               bool
	expectKey             bool
	expectColon           bool
	expectValue           bool
	keyKind               jsonKeyKind
	inResponseObj         bool
	respExpectKey         bool
	respExpectColon       bool
	respExpectValue       bool
	respKeyKind           jsonKeyKind
	capturingKey          bool
	capturingVal          bool
	captureForResp        bool
	captureKeyKind        jsonKeyKind
	strOverflow           bool
	strLen                int
	strBuf                [maxOversizedScannerTokenBytes]byte
	capturingUsage        bool
	usageForResponse      bool
	usageStartDepth       int
	usageOverflow         bool
	usageBuf              []byte
	topLevelType          string
	topLevelID            string
	topLevelModel         string
	topLevelUsageJSON     []byte
	topLevelUsageOverflow bool
	respID                string
	respModel             string
	respUsageJSON         []byte
	respUsageOverflow     bool
}

func (j *jsonTypeScanner) appendUsageByte(ch byte) {
	if j.usageOverflow {
		return
	}
	if len(j.usageBuf) >= maxOversizedUsageBytes {
		j.usageOverflow = true
		j.usageBuf = nil
		return
	}
	j.usageBuf = append(j.usageBuf, ch)
}

func (j *jsonTypeScanner) finishUsageCapture() {
	j.capturingUsage = false
	if j.usageOverflow {
		if j.usageForResponse {
			j.respUsageOverflow = true
			j.respUsageJSON = nil
		} else {
			j.topLevelUsageOverflow = true
			j.topLevelUsageJSON = nil
		}
		j.usageBuf = nil
		return
	}
	cloned := bytes.Clone(j.usageBuf)
	if j.usageForResponse {
		j.respUsageJSON = cloned
		j.respUsageOverflow = false
	} else {
		j.topLevelUsageJSON = cloned
		j.topLevelUsageOverflow = false
	}
	j.usageBuf = nil
}

func classifyJSONScannerKey(key string, forResponse bool) jsonKeyKind {
	switch key {
	case "id":
		return jsonKeyID
	case "model":
		return jsonKeyModel
	case "usage":
		return jsonKeyUsage
	case "type":
		if !forResponse {
			return jsonKeyType
		}
	case "response":
		if !forResponse {
			return jsonKeyResponse
		}
	}
	return jsonKeyNone
}

func (j *jsonTypeScanner) clearScalarTarget(kind jsonKeyKind, forResponse bool) {
	if forResponse {
		switch kind {
		case jsonKeyID:
			j.respID = ""
		case jsonKeyModel:
			j.respModel = ""
		}
		return
	}
	switch kind {
	case jsonKeyType:
		j.topLevelType = ""
	case jsonKeyID:
		j.topLevelID = ""
	case jsonKeyModel:
		j.topLevelModel = ""
	}
}

func (j *jsonTypeScanner) setScalarTarget(kind jsonKeyKind, forResponse bool, val string) {
	if forResponse {
		switch kind {
		case jsonKeyID:
			j.respID = val
		case jsonKeyModel:
			j.respModel = val
		}
		return
	}
	switch kind {
	case jsonKeyType:
		j.topLevelType = val
	case jsonKeyID:
		j.topLevelID = val
	case jsonKeyModel:
		j.topLevelModel = val
	}
}

func (j *jsonTypeScanner) feedByte(ch byte) {
	if j.done || j.invalid {
		return
	}
	if j.capturingUsage {
		j.appendUsageByte(ch)
	}
	if j.inString {
		if j.capturingKey || j.capturingVal {
			if j.strLen < len(j.strBuf) {
				j.strBuf[j.strLen] = ch
				j.strLen++
			} else {
				j.strOverflow = true
			}
		}
		if j.escaped {
			j.escaped = false
			return
		}
		if ch == '\\' {
			j.escaped = true
			return
		}
		if ch == '"' {
			j.inString = false
			if j.capturingKey {
				j.capturingKey = false
				var kind jsonKeyKind
				if !j.strOverflow {
					var key string
					if err := json.Unmarshal(j.strBuf[:j.strLen], &key); err == nil {
						kind = classifyJSONScannerKey(key, j.captureForResp)
					}
				}
				if j.captureForResp {
					j.respExpectKey = false
					j.respExpectColon = true
					j.respKeyKind = kind
				} else {
					j.expectKey = false
					j.expectColon = true
					j.keyKind = kind
				}
			} else if j.capturingVal {
				j.capturingVal = false
				if j.captureForResp {
					j.respExpectValue = false
					j.respKeyKind = jsonKeyNone
				} else {
					j.expectValue = false
					j.keyKind = jsonKeyNone
				}
				if !j.strOverflow {
					var val string
					if err := json.Unmarshal(j.strBuf[:j.strLen], &val); err == nil {
						j.setScalarTarget(j.captureKeyKind, j.captureForResp, val)
					} else {
						j.clearScalarTarget(j.captureKeyKind, j.captureForResp)
					}
				} else {
					j.clearScalarTarget(j.captureKeyKind, j.captureForResp)
				}
			}
		}
		return
	}

	switch ch {
	case ' ', '\t', '\n', '\r':
		return
	case '"':
		if !j.started {
			j.invalid = true
			return
		}
		j.inString = true
		j.escaped = false
		if j.depth == 1 && j.expectKey {
			j.capturingKey = true
			j.captureForResp = false
			j.strOverflow = false
			j.strBuf[0] = '"'
			j.strLen = 1
		} else if j.depth == 1 && j.expectValue {
			if j.keyKind == jsonKeyType || j.keyKind == jsonKeyID || j.keyKind == jsonKeyModel {
				j.capturingVal = true
				j.captureForResp = false
				j.captureKeyKind = j.keyKind
				j.strOverflow = false
				j.strBuf[0] = '"'
				j.strLen = 1
			} else {
				j.expectValue = false
				j.keyKind = jsonKeyNone
			}
		} else if j.depth == 2 && j.inResponseObj && j.respExpectKey {
			j.capturingKey = true
			j.captureForResp = true
			j.strOverflow = false
			j.strBuf[0] = '"'
			j.strLen = 1
		} else if j.depth == 2 && j.inResponseObj && j.respExpectValue {
			if j.respKeyKind == jsonKeyID || j.respKeyKind == jsonKeyModel {
				j.capturingVal = true
				j.captureForResp = true
				j.captureKeyKind = j.respKeyKind
				j.strOverflow = false
				j.strBuf[0] = '"'
				j.strLen = 1
			} else {
				j.respExpectValue = false
				j.respKeyKind = jsonKeyNone
			}
		}
	case '{':
		if !j.started {
			j.started = true
			j.depth = 1
			j.expectKey = true
			return
		}
		if j.depth == 1 && j.expectValue {
			kind := j.keyKind
			j.expectValue = false
			j.keyKind = jsonKeyNone
			switch kind {
			case jsonKeyResponse:
				j.inResponseObj = true
				j.respExpectKey = true
				j.respExpectColon = false
				j.respExpectValue = false
				j.respKeyKind = jsonKeyNone
			case jsonKeyUsage:
				j.capturingUsage = true
				j.usageForResponse = false
				j.usageStartDepth = 1
				j.usageOverflow = false
				j.usageBuf = append(j.usageBuf[:0], '{')
			default:
				j.clearScalarTarget(kind, false)
			}
		} else if j.depth == 2 && j.inResponseObj && j.respExpectValue {
			kind := j.respKeyKind
			j.respExpectValue = false
			j.respKeyKind = jsonKeyNone
			if kind == jsonKeyUsage {
				j.capturingUsage = true
				j.usageForResponse = true
				j.usageStartDepth = 2
				j.usageOverflow = false
				j.usageBuf = append(j.usageBuf[:0], '{')
			} else {
				j.clearScalarTarget(kind, true)
			}
		}
		j.depth++
	case '[':
		if !j.started {
			j.invalid = true
			return
		}
		if j.depth == 1 && j.expectValue {
			j.clearScalarTarget(j.keyKind, false)
			j.expectValue = false
			j.keyKind = jsonKeyNone
		} else if j.depth == 2 && j.inResponseObj && j.respExpectValue {
			j.clearScalarTarget(j.respKeyKind, true)
			j.respExpectValue = false
			j.respKeyKind = jsonKeyNone
		}
		j.depth++
	case '}':
		if !j.started || j.depth == 0 {
			j.invalid = true
			return
		}
		j.depth--
		if j.capturingUsage && j.depth == j.usageStartDepth {
			j.finishUsageCapture()
		}
		if j.depth == 1 && j.inResponseObj {
			j.inResponseObj = false
			j.respExpectKey = false
			j.respExpectColon = false
			j.respExpectValue = false
			j.respKeyKind = jsonKeyNone
		}
		if j.depth == 0 {
			j.done = true
		}
	case ']':
		if !j.started || j.depth <= 1 {
			j.invalid = true
			return
		}
		j.depth--
	case ':':
		if j.depth == 1 && j.expectColon {
			j.expectColon = false
			j.expectValue = true
		} else if j.depth == 2 && j.inResponseObj && j.respExpectColon {
			j.respExpectColon = false
			j.respExpectValue = true
		}
	case ',':
		if j.depth == 1 {
			j.expectKey = true
			j.expectColon = false
			j.expectValue = false
			j.keyKind = jsonKeyNone
		} else if j.depth == 2 && j.inResponseObj {
			j.respExpectKey = true
			j.respExpectColon = false
			j.respExpectValue = false
			j.respKeyKind = jsonKeyNone
		}
	default:
		if !j.started {
			j.invalid = true
			return
		}
		if j.depth == 1 && j.expectValue {
			j.clearScalarTarget(j.keyKind, false)
			j.expectValue = false
			j.keyKind = jsonKeyNone
		} else if j.depth == 2 && j.inResponseObj && j.respExpectValue {
			j.clearScalarTarget(j.respKeyKind, true)
			j.respExpectValue = false
			j.respKeyKind = jsonKeyNone
		}
	}
}

type sseOversizedEventScanner struct {
	lineMode          sseLineMode
	prefixLen         int
	prefix            [6]byte
	dataLinesFed      int
	dataTrimLen       int
	dataTrimPendingWS bool
	dataTrimOverflow  bool
	dataTrimBuf       [8]byte
	eventNameOverflow bool
	eventNameLen      int
	eventNameBuf      [maxOversizedScannerTokenBytes]byte
	jsonScanner       jsonTypeScanner
}

func (s *sseOversizedEventScanner) appendEventNameByte(ch byte) {
	if s.eventNameLen < len(s.eventNameBuf) {
		s.eventNameBuf[s.eventNameLen] = ch
		s.eventNameLen++
	} else {
		s.eventNameOverflow = true
	}
}

func (s *sseOversizedEventScanner) feedDataByte(ch byte) {
	s.jsonScanner.feedByte(ch)
	if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
		if s.dataTrimLen > 0 {
			s.dataTrimPendingWS = true
		}
		return
	}
	if s.dataTrimPendingWS {
		s.dataTrimOverflow = true
		return
	}
	if s.dataTrimLen < len(s.dataTrimBuf) {
		s.dataTrimBuf[s.dataTrimLen] = ch
		s.dataTrimLen++
	} else {
		s.dataTrimOverflow = true
	}
}

func (s *sseOversizedEventScanner) feed(b []byte) {
	for _, ch := range b {
		if ch == '\n' {
			s.lineMode = sseLineStart
			s.prefixLen = 0
			continue
		}
		if ch == '\r' {
			continue
		}
		switch s.lineMode {
		case sseLineStart:
			if s.prefixLen == 0 && ch == ':' {
				s.lineMode = sseLineComment
				continue
			}
			s.prefix[s.prefixLen] = ch
			s.prefixLen++
			if s.prefixLen == 5 && string(s.prefix[:5]) == "data:" {
				if s.dataLinesFed > 0 {
					s.feedDataByte('\n')
				}
				s.dataLinesFed++
				s.lineMode = sseLineDataLeadWS
			} else if s.prefixLen == 6 {
				if string(s.prefix[:6]) == "event:" {
					s.eventNameLen = 0
					s.eventNameOverflow = false
					s.lineMode = sseLineEventLeadWS
				} else {
					s.lineMode = sseLineIgnore
				}
			}
		case sseLineComment, sseLineIgnore:
			// Skip until '\n'.
		case sseLineEventLeadWS:
			if ch == ' ' || ch == '\t' {
				continue
			}
			s.lineMode = sseLineEvent
			s.appendEventNameByte(ch)
		case sseLineEvent:
			s.appendEventNameByte(ch)
		case sseLineDataLeadWS:
			if ch == ' ' || ch == '\t' {
				continue
			}
			s.lineMode = sseLineData
			s.feedDataByte(ch)
		case sseLineData:
			s.feedDataByte(ch)
		}
	}
}

func (s *sseOversizedEventScanner) resolvedEventType() string {
	eventType := s.jsonScanner.topLevelType
	if eventType == "" && !s.eventNameOverflow && s.eventNameLen > 0 {
		eventType = strings.TrimSpace(string(s.eventNameBuf[:s.eventNameLen]))
	}
	return eventType
}

func (s *sseOversizedEventScanner) classify() oversizedEventKind {
	// Any SSE event with no data: payload (comments, id:, retry:, event: only)
	// or a trimmed [DONE] sentinel produces no output in the normal parser.
	if s.dataTrimLen == 0 && !s.dataTrimOverflow {
		return oversizedKindComment
	}
	if !s.dataTrimOverflow && string(s.dataTrimBuf[:s.dataTrimLen]) == "[DONE]" {
		return oversizedKindComment
	}
	eventType := s.resolvedEventType()
	if isNonOutputLifecycleEventType(eventType) {
		return oversizedKindLifecycle
	}
	if isRedundantCompletionSnapshotEventType(eventType) {
		return oversizedKindSnapshot
	}
	return oversizedKindOutput
}

func (s *sseOversizedEventScanner) recoveredTerminalPayload() (*sseEventPayload, bool) {
	eventType := s.resolvedEventType()
	switch eventType {
	case "response.completed", "response.incomplete", "response.failed":
	default:
		return nil, false
	}
	j := &s.jsonScanner
	if j.respUsageOverflow || j.topLevelUsageOverflow {
		return nil, true
	}
	if len(j.respUsageJSON) > 0 {
		respFields := map[string]any{
			"usage": json.RawMessage(j.respUsageJSON),
		}
		if j.respID != "" {
			respFields["id"] = j.respID
		}
		if j.respModel != "" {
			respFields["model"] = j.respModel
		}
		rawResp, err := json.Marshal(respFields)
		if err != nil {
			return nil, true
		}
		return &sseEventPayload{
			usagePayload: usagePayload{
				Response: rawResp,
			},
			Type: eventType,
		}, false
	}
	if len(j.topLevelUsageJSON) > 0 {
		var usageVal any
		if err := json.Unmarshal(j.topLevelUsageJSON, &usageVal); err != nil {
			return nil, true
		}
		return &sseEventPayload{
			usagePayload: usagePayload{
				ID:    j.topLevelID,
				Model: j.topLevelModel,
				Usage: usageVal,
			},
			Type: eventType,
		}, false
	}
	return nil, false
}

type oversizedEventResult struct {
	kind             oversizedEventKind
	eventBytes       int
	recovered        *sseEventPayload
	unrecoveredUsage bool
}

func scanOversizedSSEEvent(raw []byte) oversizedEventResult {
	var scanner sseOversizedEventScanner
	scanner.feed(raw)
	kind := scanner.classify()
	var recovered *sseEventPayload
	var unrecoveredUsage bool
	if kind == oversizedKindLifecycle {
		recovered, unrecoveredUsage = scanner.recoveredTerminalPayload()
	}
	return oversizedEventResult{
		kind:             kind,
		eventBytes:       len(raw),
		recovered:        recovered,
		unrecoveredUsage: unrecoveredUsage,
	}
}

type oversizedEventTracker struct {
	scanner        sseOversizedEventScanner
	committedBytes int
	tail           []byte
}

func (t *oversizedEventTracker) feed(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	// Hold back up to 3 trailing bytes in tail so a split SSE boundary
	// (\n\n, \r\n\n, \n\r\n, \r\n\r\n) is never counted as event payload.
	if len(t.tail) == 0 {
		if len(chunk) <= 3 {
			t.tail = append([]byte(nil), chunk...)
			return
		}
		commit := chunk[:len(chunk)-3]
		t.scanner.feed(commit)
		t.committedBytes += len(commit)
		t.tail = append([]byte(nil), chunk[len(chunk)-3:]...)
		return
	}
	if len(chunk) >= 3 {
		t.scanner.feed(t.tail)
		t.committedBytes += len(t.tail)
		commit := chunk[:len(chunk)-3]
		t.scanner.feed(commit)
		t.committedBytes += len(commit)
		t.tail = append(t.tail[:0], chunk[len(chunk)-3:]...)
		return
	}
	combined := make([]byte, len(t.tail)+len(chunk))
	copy(combined, t.tail)
	copy(combined[len(t.tail):], chunk)
	if len(combined) <= 3 {
		t.tail = combined
		return
	}
	commit := combined[:len(combined)-3]
	t.scanner.feed(commit)
	t.committedBytes += len(commit)
	t.tail = append([]byte(nil), combined[len(combined)-3:]...)
}

func (t *oversizedEventTracker) finalize() oversizedEventResult {
	t.scanner.feed(t.tail)
	kind := t.scanner.classify()
	var recovered *sseEventPayload
	var unrecoveredUsage bool
	if kind == oversizedKindLifecycle {
		recovered, unrecoveredUsage = t.scanner.recoveredTerminalPayload()
	}
	return oversizedEventResult{
		kind:             kind,
		eventBytes:       t.committedBytes + len(t.tail),
		recovered:        recovered,
		unrecoveredUsage: unrecoveredUsage,
	}
}

func (t *oversizedEventTracker) cloneForPreview() oversizedEventTracker {
	cp := *t
	if len(t.scanner.jsonScanner.usageBuf) > 0 {
		cp.scanner.jsonScanner.usageBuf = bytes.Clone(t.scanner.jsonScanner.usageBuf)
	}
	return cp
}

type SSEUsageCollector struct {
	extract                  PayloadUsageExtractor
	buffered                 []byte
	bufferOverflowed         bool
	skippingOversized        bool
	oversized                oversizedEventTracker
	skippedOutputEventBytes  int
	maxSkippedSnapshotBytes  int
	unrecoveredTerminalUsage bool
	sawFinalOutputUsage      bool
	emittedVisibleChars      int
	emittedReasoningChars    int
	reportedReasoningTokens  float64
	Usage                    *model.AnthropicTokenUsage
	Model                    string
	MessageID                string
	InvalidUsageFields       []string
	ReportedCostUsd          *float64
	EmittedOutputChars       int
	ReceivedBytes            int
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

func isRedundantCompletionSnapshotEventType(eventType string) bool {
	switch eventType {
	case "response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.refusal.done",
		"response.function_call_arguments.done",
		"response.mcp_call_arguments.done",
		"response.custom_tool_call_input.done",
		"response.reasoning_text.done",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.done",
		"response.code_interpreter_call_code.done",
		"response.audio.done",
		"response.audio.transcript.done":
		return true
	default:
		return false
	}
}

func (c *SSEUsageCollector) commitOversizedEvent(res oversizedEventResult) {
	switch res.kind {
	case oversizedKindComment:
		// Comment/metadata-only events and [DONE] sentinels preserve authoritative usage and add 0 output bytes.
	case oversizedKindLifecycle:
		c.bufferOverflowed = true
		if res.recovered != nil {
			c.applyParsedEvent(res.recovered)
		}
		if res.unrecoveredUsage {
			c.unrecoveredTerminalUsage = true
		}
	case oversizedKindSnapshot:
		c.bufferOverflowed = true
		if res.eventBytes > c.maxSkippedSnapshotBytes {
			c.maxSkippedSnapshotBytes = res.eventBytes
		}
	default:
		c.bufferOverflowed = true
		c.sawFinalOutputUsage = false
		c.skippedOutputEventBytes += res.eventBytes
	}
}

func (c *SSEUsageCollector) consumeRemainderAfterOversized(chunk []byte) error {
	t := &c.oversized
	if len(t.tail) > 0 {
		prefixLen := len(chunk)
		if prefixLen > 3 {
			prefixLen = 3
		}
		var bridge [6]byte
		bridgeLen := copy(bridge[:], t.tail)
		bridgeLen += copy(bridge[bridgeLen:], chunk[:prefixLen])
		if idx, sepLen := splitSSEEventBoundary(bridge[:bridgeLen]); idx >= 0 {
			t.scanner.feed(bridge[:idx])
			eventBytes := t.committedBytes + idx
			kind := t.scanner.classify()
			var recovered *sseEventPayload
			var unrecoveredUsage bool
			if kind == oversizedKindLifecycle {
				recovered, unrecoveredUsage = t.scanner.recoveredTerminalPayload()
			}
			afterInChunk := idx + sepLen - len(t.tail)
			c.skippingOversized = false
			c.oversized = oversizedEventTracker{}
			c.commitOversizedEvent(oversizedEventResult{
				kind:             kind,
				eventBytes:       eventBytes,
				recovered:        recovered,
				unrecoveredUsage: unrecoveredUsage,
			})
			return c.pushBuffered(chunk[afterInChunk:])
		}
	}
	if idx, sepLen := splitSSEEventBoundary(chunk); idx >= 0 {
		t.scanner.feed(t.tail)
		t.scanner.feed(chunk[:idx])
		eventBytes := t.committedBytes + len(t.tail) + idx
		kind := t.scanner.classify()
		var recovered *sseEventPayload
		var unrecoveredUsage bool
		if kind == oversizedKindLifecycle {
			recovered, unrecoveredUsage = t.scanner.recoveredTerminalPayload()
		}
		c.skippingOversized = false
		c.oversized = oversizedEventTracker{}
		c.commitOversizedEvent(oversizedEventResult{
			kind:             kind,
			eventBytes:       eventBytes,
			recovered:        recovered,
			unrecoveredUsage: unrecoveredUsage,
		})
		return c.pushBuffered(chunk[idx+sepLen:])
	}
	t.feed(chunk)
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
			c.commitOversizedEvent(scanOversizedSSEEvent(ev))
			overflowedNow = true
		} else {
			c.processEvent(ev)
		}
		consumed += idx + sepLen
	}
	rem := c.buffered[consumed:]
	if len(rem)-trailingPartialSSEBoundaryLen(rem) > maxSSEMeteringBufferChars {
		c.skippingOversized = true
		c.oversized = oversizedEventTracker{}
		c.oversized.feed(rem)
		c.buffered = nil
		return errors.New("LLM broker SSE metering buffer exceeded cap")
	}
	if len(rem) == 0 {
		if cap(c.buffered) > maxSSEMeteringBufferChars {
			c.buffered = nil
		} else {
			c.buffered = c.buffered[:0]
		}
	} else if consumed > 0 {
		if cap(c.buffered) > 2*maxSSEMeteringBufferChars ||
			(cap(c.buffered) > maxSSEMeteringBufferChars && len(rem) <= maxSSEMeteringBufferChars/2) {
			c.buffered = bytes.Clone(rem)
		} else {
			c.buffered = c.buffered[:copy(c.buffered, rem)]
		}
	} else if cap(c.buffered) > 2*maxSSEMeteringBufferChars {
		c.buffered = bytes.Clone(rem)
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
		res := c.oversized.finalize()
		c.skippingOversized = false
		c.oversized = oversizedEventTracker{}
		c.buffered = nil
		c.commitOversizedEvent(res)
		return
	}
	if trailing := bytes.TrimSpace(c.buffered); len(trailing) > 0 {
		c.processEvent(trailing)
	}
	c.buffered = nil
}

func (c *SSEUsageCollector) ToMeteredUsage(aborted bool, requestBodyBytes int) MeteredUsage {
	hasFinalOutputUsage := c.sawFinalOutputUsage
	bufferOverflowed := c.bufferOverflowed
	skippedOutputBytes := c.skippedOutputEventBytes
	maxSkippedSnapshotBytes := c.maxSkippedSnapshotBytes
	unrecoveredTerminalUsage := c.unrecoveredTerminalUsage
	usage := c.Usage
	modelName := c.Model
	messageID := c.MessageID
	reportedCost := c.ReportedCostUsd
	reportedReasoning := c.reportedReasoningTokens
	if c.skippingOversized {
		preview := c.oversized.cloneForPreview()
		res := preview.finalize()
		switch res.kind {
		case oversizedKindComment:
		case oversizedKindLifecycle:
			bufferOverflowed = true
			if res.recovered != nil {
				extracted := c.extract(&res.recovered.usagePayload)
				if isTerminalUsageEvent(res.recovered, extracted, 0) {
					hasFinalOutputUsage = true
				}
				usage = MergeAnthropicUsage(usage, extracted.Usage)
				if extracted.ReasoningOutputTokens > reportedReasoning {
					reportedReasoning = extracted.ReasoningOutputTokens
				}
				if extracted.Model != "" {
					modelName = extracted.Model
				}
				if extracted.MessageID != "" {
					messageID = extracted.MessageID
				}
				if extracted.ReportedCostUsd != nil {
					reportedCost = extracted.ReportedCostUsd
				}
			}
			if res.unrecoveredUsage {
				unrecoveredTerminalUsage = true
			}
		case oversizedKindSnapshot:
			bufferOverflowed = true
			if res.eventBytes > maxSkippedSnapshotBytes {
				maxSkippedSnapshotBytes = res.eventBytes
			}
		default:
			bufferOverflowed = true
			hasFinalOutputUsage = false
			skippedOutputBytes += res.eventBytes
		}
	}
	if !aborted && bufferOverflowed && !hasFinalOutputUsage {
		aborted = true
	}
	if !aborted {
		return MeteredUsage{
			Usage:           usage,
			Model:           modelName,
			MessageID:       messageID,
			ReportedCostUsd: reportedCost,
		}
	}
	estimatedOutputTokens := 0.0
	if !hasFinalOutputUsage {
		if skippedOutputBytes > 0 {
			rawSkippedEst := math.Max(1, math.Ceil(float64(c.EmittedOutputChars+skippedOutputBytes)/charsPerFallbackToken))
			if reportedReasoning > 0 {
				estVisible := 0.0
				if c.emittedVisibleChars > 0 {
					estVisible = math.Max(1, math.Ceil(float64(c.emittedVisibleChars)/charsPerFallbackToken))
				}
				estReasoning := 0.0
				if c.emittedReasoningChars > 0 {
					estReasoning = math.Max(1, math.Ceil(float64(c.emittedReasoningChars)/charsPerFallbackToken))
				}
				// Skipped oversized events may themselves be reasoning deltas (e.g. Vertex
				// reasoning_content), so reconcile raw skipped bytes against visible+reported
				// reasoning instead of summing both.
				estimatedOutputTokens = math.Max(rawSkippedEst, estVisible+math.Max(reportedReasoning, estReasoning))
			} else {
				estimatedOutputTokens = rawSkippedEst
			}
		} else if reportedReasoning > 0 {
			estVisible := 0.0
			if c.emittedVisibleChars > 0 {
				estVisible = math.Max(1, math.Ceil(float64(c.emittedVisibleChars)/charsPerFallbackToken))
			} else if maxSkippedSnapshotBytes > 0 {
				estVisible = math.Max(1, math.Ceil(float64(maxSkippedSnapshotBytes)/charsPerFallbackToken))
			}
			estReasoning := 0.0
			if c.emittedReasoningChars > 0 {
				estReasoning = math.Max(1, math.Ceil(float64(c.emittedReasoningChars)/charsPerFallbackToken))
			}
			estimatedOutputTokens = estVisible + math.Max(reportedReasoning, estReasoning)
		} else if c.EmittedOutputChars > 0 {
			estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.EmittedOutputChars)/charsPerFallbackToken))
		} else if maxSkippedSnapshotBytes > 0 {
			estimatedOutputTokens = math.Max(1, math.Ceil(float64(maxSkippedSnapshotBytes)/charsPerFallbackToken))
		} else if unrecoveredTerminalUsage {
			estimatedOutputTokens = 1
		} else if !bufferOverflowed && c.ReceivedBytes > 0 {
			estimatedOutputTokens = math.Max(1, math.Ceil(float64(c.ReceivedBytes)/charsPerFallbackToken))
		}
	}
	estimatedInputTokens := 0.0
	if requestBodyBytes > 0 {
		estimatedInputTokens = math.Max(1, math.Ceil(float64(requestBodyBytes)/charsPerFallbackToken))
	}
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
		Model:           modelName,
		MessageID:       messageID,
		ReportedCostUsd: reportedCost,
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

func allHaveNonEmptyStringField(items []any, field string) bool {
	for _, item := range items {
		m := asObjectMap(item)
		if m == nil || nonEmptyString(m[field]) == "" {
			return false
		}
	}
	return len(items) > 0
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
		return ok && (len(choices) == 0 || allHaveNonEmptyStringField(choices, "finish_reason"))
	}
	if parsed.Candidates != nil {
		candidates, ok := parsed.Candidates.([]any)
		return ok && (len(candidates) == 0 || allHaveNonEmptyStringField(candidates, "finishReason"))
	}
	return deltaChars == 0
}

func (c *SSEUsageCollector) applyParsedEvent(parsed *sseEventPayload) {
	deltaCounts := emittedDeltaChars(parsed)
	deltaChars := deltaCounts.total()
	c.emittedVisibleChars += deltaCounts.visible
	c.emittedReasoningChars += deltaCounts.reasoning
	c.EmittedOutputChars += deltaChars
	extracted := c.extract(&parsed.usagePayload)
	if isTerminalUsageEvent(parsed, extracted, deltaChars) {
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

func (c *SSEUsageCollector) processEvent(raw []byte) {
	data := sseEventData(raw)
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return
	}
	var parsed sseEventPayload
	if err := json.Unmarshal(data, &parsed); err != nil {
		return
	}
	c.applyParsedEvent(&parsed)
}
