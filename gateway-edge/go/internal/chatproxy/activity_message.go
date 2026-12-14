package chatproxy

import (
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
)

const (
	activityMessageMaxRunes   = 4000
	activityIdentityMaxLength = 512
	maxSafeInteger            = 1<<53 - 1
)

var (
	activityPublicTextBlocks = map[string]bool{"text": true, "input_text": true, "output_text": true}
	activityPrivateBlocks    = map[string]bool{"toolCall": true, "toolUse": true, "functionCall": true, "thinking": true, "reasoning": true, "redacted_thinking": true}
)

func activityConversationText(message map[string]any) string {
	blocks, isList := message["content"].([]any)
	if !isList {
		blocks = []any{message["content"]}
	}
	var parts []string
	hasPrivate := false
	for _, block := range blocks {
		value := block
		if part, ok := block.(map[string]any); ok {
			kind, _ := part["type"].(string)
			hasPrivate = hasPrivate || activityPrivateBlocks[kind]
			value = nil
			if activityPublicTextBlocks[kind] {
				value = part["text"]
			}
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, strings.TrimSpace(text))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if hasPrivate {
		return ""
	}
	text, _ := message["text"].(string)
	return text
}

func activityIdentityFields(metadata map[string]any) map[string]any {
	identity := map[string]any{}
	for _, key := range []string{"id", "runId", "idempotencyKey", "mirrorOrigin"} {
		if value, ok := metadata[key].(string); ok && value != "" && len(value) <= activityIdentityMaxLength {
			identity[key] = value
		}
	}
	if seq, ok := metadata["seq"].(float64); ok && seq > 0 && seq <= maxSafeInteger && seq == float64(int64(seq)) {
		identity["seq"] = int64(seq)
	}
	return identity
}

func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	default:
		return true
	}
}

func activityConversationMessage(value any) map[string]any {
	message, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	metadata, _ := message["__openclaw"].(map[string]any)
	role, _ := message["role"].(string)
	if role != "user" && role != "assistant" {
		return nil
	}
	if phase, _ := message["phase"].(string); phase == "commentary" {
		return nil
	}
	if truthy(message["openclawStreamFallback"]) || truthy(metadata["importedFrom"]) || truthy(metadata["cliSessionId"]) || truthy(metadata["externalId"]) {
		return nil
	}
	timestamp, ok := message["timestamp"].(float64)
	if !ok {
		return nil
	}
	content := activityConversationText(message)
	if strings.TrimSpace(content) == "" {
		return nil
	}
	content = logging.RedactSecrets(content, logging.RedactOptions{})
	if runes := []rune(content); len(runes) > activityMessageMaxRunes {
		content = string(runes[:activityMessageMaxRunes])
	}
	out := map[string]any{"role": role, "content": content, "timestamp": timestamp, "__openclaw": activityIdentityFields(metadata)}
	for key, v := range activityIdentityFields(map[string]any{"idempotencyKey": message["idempotencyKey"]}) {
		out[key] = v
	}
	if api, _ := message["api"].(string); api == "cli" {
		out["api"] = "cli"
	}
	return out
}
