package broker

import (
	"encoding/json"
	"strings"
)

type ModelTokenPricing struct {
	InputPerMTok      float64 `json:"inputPerMTok"`
	OutputPerMTok     float64 `json:"outputPerMTok"`
	CacheReadPerMTok  float64 `json:"cacheReadPerMTok"`
	CacheWritePerMTok float64 `json:"cacheWritePerMTok"`
}

type ModelTokenPricingOverride struct {
	AboveInputTokens  float64  `json:"aboveInputTokens"`
	InputPerMTok      *float64 `json:"inputPerMTok,omitempty"`
	OutputPerMTok     *float64 `json:"outputPerMTok,omitempty"`
	CacheReadPerMTok  *float64 `json:"cacheReadPerMTok,omitempty"`
	CacheWritePerMTok *float64 `json:"cacheWritePerMTok,omitempty"`
}

type ModelCatalogEntry struct {
	Provider               string                      `json:"provider"`
	ID                     string                      `json:"id"`
	Label                  string                      `json:"label"`
	Source                 string                      `json:"source"`
	API                    string                      `json:"api,omitempty"`
	Aliases                []string                    `json:"aliases,omitempty"`
	UpstreamID             string                      `json:"upstreamId,omitempty"`
	ContextTokens          *int                        `json:"contextTokens,omitempty"`
	Input                  []string                    `json:"input,omitempty"`
	MaxOutputTokens        *int                        `json:"maxOutputTokens,omitempty"`
	Reasoning              *bool                       `json:"reasoning,omitempty"`
	Pricing                *ModelTokenPricing          `json:"pricing,omitempty"`
	PricingOverrides       []ModelTokenPricingOverride `json:"pricingOverrides,omitempty"`
	ReasoningEfforts       []string                    `json:"reasoningEfforts"`
	DefaultReasoningEffort string                      `json:"defaultReasoningEffort,omitempty"`
}

type ResolvedHouseModel struct {
	Ref             string
	Provider        string
	UpstreamModelID string
}

const (
	OpenRouterPlatformProviderID = "platform-openrouter"
	OpenAIPlatformProviderID     = "platform-openai"
	VertexPlatformProviderID     = "platform-vertex"
	DefaultHouseModelRef         = "platform-openai/gpt-6-luna"
)

var (
	brokerModelCatalog   []ModelCatalogEntry
	routableModelCatalog []ModelCatalogEntry
)

func intPtr(v int) *int           { return &v }
func boolPtr(v bool) *bool        { return &v }
func floatPtr(v float64) *float64 { return &v }

func init() {
	type claudeDef struct {
		id               string
		label            string
		vertexID         string
		reasoningEfforts []string
		contextTokens    *int
		input            []string
	}
	claudeModels := []claudeDef{
		{id: "claude-opus-5-5", label: "Claude Opus 5.5", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high", "xhigh"}},
		{id: "claude-sonnet-5-5", label: "Claude Sonnet 5.5", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high", "xhigh"}},
		{id: "claude-haiku-5-5", label: "Claude Haiku 5.5", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high", "xhigh"}},
		{id: "claude-fable-5-1", label: "Claude Fable 5.1", vertexID: "claude-fable-5-1", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high"}},
		{id: "claude-opus-5", label: "Claude Opus 5", vertexID: "claude-opus-5", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high"}},
		{id: "claude-sonnet-5", label: "Claude Sonnet 5", vertexID: "claude-sonnet-5", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high"}},
		{id: "claude-opus-4-8", label: "Claude Opus 4.8", vertexID: "claude-opus-4-8", contextTokens: intPtr(1000000), input: []string{"text", "image"}, reasoningEfforts: []string{"high"}},
		{id: "claude-sonnet-4-6", label: "Claude Sonnet 4.6", vertexID: "claude-sonnet-4-6", reasoningEfforts: []string{}},
		{id: "claude-haiku-4-5", label: "Claude Haiku 4.5", vertexID: "claude-haiku-4-5@20251001", reasoningEfforts: []string{}},
	}

	directCatalog := make([]ModelCatalogEntry, 0, len(claudeModels)+12)
	for _, cm := range claudeModels {
		directCatalog = append(directCatalog, ModelCatalogEntry{
			Provider:         "anthropic",
			ID:               "anthropic/" + cm.id,
			Label:            cm.label,
			Source:           "openclaw-release",
			Aliases:          []string{cm.id},
			ContextTokens:    cm.contextTokens,
			Input:            cm.input,
			ReasoningEfforts: cm.reasoningEfforts,
		})
	}
	directCatalog = append(directCatalog,
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6.3-astra", Label: "GPT-6.3 Astra", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 8, OutputPerMTok: 40, CacheReadPerMTok: 0.4, CacheWritePerMTok: 10},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(16), OutputPerMTok: floatPtr(60),
				CacheReadPerMTok: floatPtr(0.8), CacheWritePerMTok: floatPtr(20),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6.2-astra", Label: "GPT-6.2 Astra", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 8, OutputPerMTok: 40, CacheReadPerMTok: 0.4, CacheWritePerMTok: 10},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(16), OutputPerMTok: floatPtr(60),
				CacheReadPerMTok: floatPtr(0.8), CacheWritePerMTok: floatPtr(20),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6.2-sol", Label: "GPT-6.2 Sol", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 2, OutputPerMTok: 10, CacheReadPerMTok: 0.1, CacheWritePerMTok: 2.5},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(4), OutputPerMTok: floatPtr(15),
				CacheReadPerMTok: floatPtr(0.2), CacheWritePerMTok: floatPtr(5),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6-luna", Label: "GPT-6 Luna", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing:          &ModelTokenPricing{InputPerMTok: 0.1, OutputPerMTok: 0.5, CacheReadPerMTok: 0.01, CacheWritePerMTok: 0.125},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6.1-terra", Label: "GPT-6.1 Terra", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing:          &ModelTokenPricing{InputPerMTok: 1, OutputPerMTok: 5, CacheReadPerMTok: 0.05, CacheWritePerMTok: 1.25},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6.1-sol", Label: "GPT-6.1 Sol", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing:          &ModelTokenPricing{InputPerMTok: 2, OutputPerMTok: 10, CacheReadPerMTok: 0.1, CacheWritePerMTok: 2.5},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6-sol", Label: "GPT-6 Sol", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 2, OutputPerMTok: 10, CacheReadPerMTok: 0.2, CacheWritePerMTok: 2.5},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(4), OutputPerMTok: floatPtr(15),
				CacheReadPerMTok: floatPtr(0.4), CacheWritePerMTok: floatPtr(5),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-6-astra", Label: "GPT-6 Astra", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 10, OutputPerMTok: 50, CacheReadPerMTok: 1.0, CacheWritePerMTok: 12.5},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(20), OutputPerMTok: floatPtr(75.0),
				CacheReadPerMTok: floatPtr(2.0), CacheWritePerMTok: floatPtr(25.0),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-5.6-sol", Label: "GPT-5.6 Sol", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 4, OutputPerMTok: 20, CacheReadPerMTok: 0.4, CacheWritePerMTok: 5.0},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(8), OutputPerMTok: floatPtr(30.0),
				CacheReadPerMTok: floatPtr(0.8), CacheWritePerMTok: floatPtr(10.0),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-5.6-terra", Label: "GPT-5.6 Terra", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 2, OutputPerMTok: 12, CacheReadPerMTok: 0.2, CacheWritePerMTok: 2.5},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(4), OutputPerMTok: floatPtr(18.0),
				CacheReadPerMTok: floatPtr(0.4), CacheWritePerMTok: floatPtr(5.0),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-5.6-luna", Label: "GPT-5.6 Luna", Source: "openai",
			ContextTokens: intPtr(1050000), MaxOutputTokens: intPtr(128000),
			Input: []string{"text", "image"}, Reasoning: boolPtr(true),
			Pricing: &ModelTokenPricing{InputPerMTok: 0.2, OutputPerMTok: 1.2, CacheReadPerMTok: 0.02, CacheWritePerMTok: 0.25},
			PricingOverrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 272000, InputPerMTok: floatPtr(0.4), OutputPerMTok: floatPtr(1.8),
				CacheReadPerMTok: floatPtr(0.04), CacheWritePerMTok: floatPtr(0.5),
			}},
			ReasoningEfforts: []string{"high", "xhigh"},
		},
		ModelCatalogEntry{
			Provider: "openai", ID: "gpt-5.4-mini", Label: "GPT-5.4 Mini", Source: "openai",
			ContextTokens: intPtr(400000), Input: []string{"text", "image"},
			ReasoningEfforts: []string{},
		},
	)

	var openrouterRaw []ModelCatalogEntry
	if err := json.Unmarshal([]byte(openrouterCatalogJSON), &openrouterRaw); err != nil {
		panic(err)
	}

	modelCatalog := make([]ModelCatalogEntry, 0, len(directCatalog)+1+len(openrouterRaw))
	modelCatalog = append(modelCatalog, directCatalog...)
	modelCatalog = append(modelCatalog, ModelCatalogEntry{
		Provider: "meta", ID: "muse-ember-1.0", Label: "Muse Ember (max)", Source: "meta",
		ContextTokens: intPtr(1048576), MaxOutputTokens: intPtr(524288),
		Input: []string{"text", "image"}, Reasoning: boolPtr(true),
		ReasoningEfforts: []string{},
		Pricing:          &ModelTokenPricing{InputPerMTok: 0.10, OutputPerMTok: 0.50, CacheReadPerMTok: 0.004, CacheWritePerMTok: 0},
		PricingOverrides: []ModelTokenPricingOverride{{
			AboveInputTokens: 200000, InputPerMTok: floatPtr(0.30), OutputPerMTok: floatPtr(1.50), CacheReadPerMTok: floatPtr(0.012),
		}},
	})
	for _, entry := range openrouterRaw {
		if entry.ID == "google/gemini-3.1-flash-lite-preview" {
			continue
		}
		if entry.ReasoningEfforts == nil {
			entry.ReasoningEfforts = []string{}
		}
		if entry.ID == "z-ai/glm-5.2" {
			entry.ReasoningEfforts = []string{"high", "xhigh"}
			entry.DefaultReasoningEffort = "xhigh"
		}
		modelCatalog = append(modelCatalog, entry)
	}

	vertexGeminiDefs := []struct {
		id        string
		label     string
		pricing   ModelTokenPricing
		overrides []ModelTokenPricingOverride
	}{
		{id: "gemini-3.1-flash-lite", label: "Gemini 3.1 Flash Lite", pricing: ModelTokenPricing{InputPerMTok: 0.25, OutputPerMTok: 1.5, CacheReadPerMTok: 0.025}},
		{id: "gemini-3.5-flash-lite", label: "Gemini 3.5 Flash Lite", pricing: ModelTokenPricing{InputPerMTok: 0.3, OutputPerMTok: 2.5, CacheReadPerMTok: 0.03}},
		{id: "gemini-3-flash-preview", label: "Gemini 3 Flash Preview", pricing: ModelTokenPricing{InputPerMTok: 0.5, OutputPerMTok: 3, CacheReadPerMTok: 0.05}},
		{id: "gemini-3.8-flash", label: "Gemini 3.8 Flash", pricing: ModelTokenPricing{InputPerMTok: 1.5, OutputPerMTok: 7.5, CacheReadPerMTok: 0.15}},
		{id: "gemini-3.5-flash", label: "Gemini 3.5 Flash", pricing: ModelTokenPricing{InputPerMTok: 1.5, OutputPerMTok: 9, CacheReadPerMTok: 0.15}},
		{
			id: "gemini-3.1-pro-preview", label: "Gemini 3.1 Pro Preview",
			pricing: ModelTokenPricing{InputPerMTok: 2, OutputPerMTok: 12, CacheReadPerMTok: 0.2},
			overrides: []ModelTokenPricingOverride{{
				AboveInputTokens: 200000, InputPerMTok: floatPtr(4), OutputPerMTok: floatPtr(18),
				CacheReadPerMTok: floatPtr(0.4), CacheWritePerMTok: floatPtr(0),
			}},
		},
		{id: "gemini-4-hydrogen", label: "Gemini 4 Hydrogen", pricing: ModelTokenPricing{InputPerMTok: 1.5, OutputPerMTok: 7.5, CacheReadPerMTok: 0.075}},
		{id: "gemini-4-neon", label: "Gemini 4 Neon", pricing: ModelTokenPricing{InputPerMTok: 3, OutputPerMTok: 15, CacheReadPerMTok: 0.15}},
		{id: "gemini-4-carbon", label: "Gemini 4 Carbon", pricing: ModelTokenPricing{InputPerMTok: 4, OutputPerMTok: 20, CacheReadPerMTok: 0.2}},
	}

	vertexCatalog := make([]ModelCatalogEntry, 0, len(claudeModels)+len(vertexGeminiDefs))
	for _, cm := range claudeModels {
		if cm.vertexID == "" {
			continue
		}
		vertexCatalog = append(vertexCatalog, ModelCatalogEntry{
			Provider:         "vertex",
			ID:               "vertex/" + cm.id,
			Label:            cm.label,
			Source:           "vertex",
			API:              "anthropic-messages",
			Aliases:          []string{cm.id},
			UpstreamID:       cm.vertexID,
			ContextTokens:    cm.contextTokens,
			Input:            cm.input,
			ReasoningEfforts: cm.reasoningEfforts,
		})
	}
	for _, vg := range vertexGeminiDefs {
		p := vg.pricing
		vertexCatalog = append(vertexCatalog, ModelCatalogEntry{
			Provider:         "vertex",
			ID:               "vertex/" + vg.id,
			Label:            vg.label,
			Source:           "vertex",
			API:              "openai-completions",
			Aliases:          []string{vg.id},
			UpstreamID:       "google/" + vg.id,
			ContextTokens:    intPtr(1048576),
			MaxOutputTokens:  intPtr(65536),
			Input:            []string{"text", "image"},
			Reasoning:        boolPtr(true),
			ReasoningEfforts: []string{"high"},
			Pricing:          &p,
			PricingOverrides: vg.overrides,
		})
	}

	routableModelCatalog = append(modelCatalog, vertexCatalog...)
	brokerModelCatalog = routableModelCatalog
}

func ModelCatalogForProvider(provider string) []ModelCatalogEntry {
	out := make([]ModelCatalogEntry, 0)
	for _, entry := range brokerModelCatalog {
		if entry.Provider == provider {
			out = append(out, entry)
		}
	}
	return out
}

func ModelCatalogEntryFor(provider string, modelID string) *ModelCatalogEntry {
	for i := range brokerModelCatalog {
		entry := &brokerModelCatalog[i]
		if entry.Provider != provider {
			continue
		}
		if entry.ID == modelID || entry.UpstreamID == modelID {
			return entry
		}
		for _, alias := range entry.Aliases {
			if alias == modelID {
				return entry
			}
		}
	}
	return nil
}

func ModelRefForCatalogEntry(entry ModelCatalogEntry) string {
	switch entry.Provider {
	case "openrouter":
		return OpenRouterPlatformProviderID + "/" + entry.ID
	case "meta":
		return "platform-meta/" + entry.ID
	case "openai":
		return OpenAIPlatformProviderID + "/" + entry.ID
	case "vertex":
		return VertexPlatformProviderID + "/" + strings.TrimPrefix(entry.ID, "vertex/")
	default:
		return entry.ID
	}
}

func CatalogEntryForModelRef(ref string) *ModelCatalogEntry {
	for i := range routableModelCatalog {
		if ModelRefForCatalogEntry(routableModelCatalog[i]) == ref {
			return &routableModelCatalog[i]
		}
	}
	return nil
}

func ResolveHouseModel(ref string) *ResolvedHouseModel {
	entry := CatalogEntryForModelRef(ref)
	if entry == nil {
		return nil
	}
	upstreamID := entry.ID
	if entry.Provider == "anthropic" || entry.Provider == "vertex" {
		upstreamID = strings.Replace(entry.ID, entry.Provider+"/", "", 1)
	}
	return &ResolvedHouseModel{
		Ref:             ref,
		Provider:        entry.Provider,
		UpstreamModelID: upstreamID,
	}
}
