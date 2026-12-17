package prebootconfig

import (
	"regexp"
	"strings"
)

const (
	OpenRouterPlatformProviderID = "platform-openrouter"
	OpenAIPlatformProviderID     = "platform-openai"
	VertexPlatformProviderID     = "platform-vertex"
	MetaPlatformProviderID       = "platform-meta"
	DefaultUserAgentModelRef     = "platform-openai/gpt-6.1-terra"
)

var safeAgentIDRe = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func IsSafeAgentID(agentID string) bool {
	return safeAgentIDRe.MatchString(agentID)
}

type ModelCatalogEntry struct {
	Provider           string
	ID                 string
	API                string
	UpstreamID         string
	ContextTokens      int
	Input              []string
	HasMaxOutputTokens bool
	MaxOutputTokens    int
	HasReasoning       bool
	Reasoning          bool
}

type claudeModelSpec struct {
	id            string
	vertexID      string
	contextTokens int
	input         []string
}

var claudeModels = []claudeModelSpec{
	{id: "claude-opus-5-5", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-sonnet-5-5", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-haiku-5-5", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-fable-5-1", vertexID: "claude-fable-5-1", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-opus-5", vertexID: "claude-opus-5", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-sonnet-5", vertexID: "claude-sonnet-5", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-opus-4-8", vertexID: "claude-opus-4-8", contextTokens: 1_000_000, input: []string{"text", "image"}},
	{id: "claude-sonnet-4-6", vertexID: "claude-sonnet-4-6"},
	{id: "claude-haiku-4-5", vertexID: "claude-haiku-4-5@20251001"},
}

var vertexGeminiModelIDs = []string{
	"gemini-3.1-flash-lite",
	"gemini-3.5-flash-lite",
	"gemini-3-flash-preview",
	"gemini-3.8-flash",
	"gemini-3.5-flash",
	"gemini-3.1-pro-preview",
	"gemini-4-hydrogen",
	"gemini-4-neon",
	"gemini-4-carbon",
}

var directCatalogEntries = []ModelCatalogEntry{
	{Provider: "openai", ID: "gpt-6.3-astra", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6.2-astra", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6.2-sol", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6-luna", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6.1-terra", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6.1-sol", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6-sol", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-6-astra", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-5.6-sol", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-5.6-terra", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-5.6-luna", ContextTokens: 1_050_000, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 128_000, HasReasoning: true, Reasoning: true},
	{Provider: "openai", ID: "gpt-5.4-mini", ContextTokens: 400_000, Input: []string{"text", "image"}},
	{Provider: "meta", ID: "muse-ember-1.0", ContextTokens: 1_048_576, Input: []string{"text", "image"}, HasMaxOutputTokens: true, MaxOutputTokens: 524_288, HasReasoning: true, Reasoning: true},
}

func allBrokerModelCatalog() []ModelCatalogEntry {
	out := make([]ModelCatalogEntry, 0, len(claudeModels)*2+len(directCatalogEntries)+len(openRouterCatalogEntries)+len(vertexGeminiModelIDs))
	for _, c := range claudeModels {
		if c.vertexID == "" {
			continue
		}
		out = append(out, ModelCatalogEntry{
			Provider:      "anthropic",
			ID:            "anthropic/" + c.id,
			ContextTokens: c.contextTokens,
			Input:         c.input,
		})
	}
	out = append(out, directCatalogEntries...)
	out = append(out, openRouterCatalogEntries...)
	for _, c := range claudeModels {
		if c.vertexID == "" {
			continue
		}
		out = append(out, ModelCatalogEntry{
			Provider:      "vertex",
			ID:            "vertex/" + c.id,
			API:           "anthropic-messages",
			UpstreamID:    c.vertexID,
			ContextTokens: c.contextTokens,
			Input:         c.input,
		})
	}
	for _, id := range vertexGeminiModelIDs {
		out = append(out, ModelCatalogEntry{
			Provider:           "vertex",
			ID:                 "vertex/" + id,
			API:                "openai-completions",
			UpstreamID:         "google/" + id,
			ContextTokens:      1_048_576,
			Input:              []string{"text", "image"},
			HasMaxOutputTokens: true,
			MaxOutputTokens:    65_536,
			HasReasoning:       true,
			Reasoning:          true,
		})
	}
	return out
}

var brokerModelCatalog = allBrokerModelCatalog()

func ModelCatalogForProvider(provider string) []ModelCatalogEntry {
	var out []ModelCatalogEntry
	for _, entry := range brokerModelCatalog {
		if entry.Provider == provider {
			out = append(out, entry)
		}
	}
	return out
}

func ModelRefForCatalogEntry(entry ModelCatalogEntry) string {
	switch entry.Provider {
	case "openrouter":
		return OpenRouterPlatformProviderID + "/" + entry.ID
	case "meta":
		return MetaPlatformProviderID + "/" + entry.ID
	case "openai":
		return OpenAIPlatformProviderID + "/" + entry.ID
	case "vertex":
		return VertexPlatformProviderID + "/" + strings.TrimPrefix(entry.ID, "vertex/")
	default:
		return entry.ID
	}
}

func PlatformModelRefs() []string {
	out := make([]string, len(brokerModelCatalog))
	for i, entry := range brokerModelCatalog {
		out[i] = ModelRefForCatalogEntry(entry)
	}
	return out
}

var popularModelAliases = map[string]string{
	"platform-openai/gpt-6-astra":                 "astra",
	"platform-openrouter/openai/gpt-6-astra":      "astra-openrouter",
	"anthropic/claude-opus-5":                     "opus",
	"anthropic/claude-fable-5-1":                  "fable",
	"platform-openrouter/x-ai/grok-4.6":           "grok",
	"platform-openrouter/google/gemini-3.8-flash": "gemini",
}

func CanonicalUserModelDefinition(modelRef string) map[string]any {
	if alias, ok := popularModelAliases[modelRef]; ok {
		return map[string]any{"alias": alias}
	}
	switch modelRef {
	case "platform-openrouter/deepseek/deepseek-v4-pro":
		return map[string]any{"alias": "deepseek"}
	case "platform-openrouter/z-ai/glm-5.2":
		return map[string]any{"alias": "glm", "params": map[string]any{"thinking": "xhigh"}}
	case "anthropic/claude-sonnet-4-6":
		return map[string]any{"alias": "sonnet", "params": map[string]any{"cacheRetention": "short"}}
	case "anthropic/claude-haiku-4-5":
		return map[string]any{"alias": "haiku", "params": map[string]any{"cacheRetention": "short"}}
	default:
		return map[string]any{}
	}
}
