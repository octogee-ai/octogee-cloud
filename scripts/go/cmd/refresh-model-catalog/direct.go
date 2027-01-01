package main

import "strings"

type claudeModel struct {
	id, label string
	vertexID  string
	context   int
	efforts   []string
}

var claudeModels = []claudeModel{
	{"claude-opus-5-5", "Claude Opus 5.5", "", 1_000_000, []string{"high", "xhigh"}},
	{"claude-sonnet-5-5", "Claude Sonnet 5.5", "", 1_000_000, []string{"high", "xhigh"}},
	{"claude-haiku-5-5", "Claude Haiku 5.5", "", 1_000_000, []string{"high", "xhigh"}},
	{"claude-fable-5-1", "Claude Fable 5.1", "claude-fable-5-1", 1_000_000, []string{"high"}},
	{"claude-opus-5", "Claude Opus 5", "claude-opus-5", 1_000_000, []string{"high"}},
	{"claude-sonnet-5", "Claude Sonnet 5", "claude-sonnet-5", 1_000_000, []string{"high"}},
	{"claude-opus-4-8", "Claude Opus 4.8", "claude-opus-4-8", 1_000_000, []string{"high"}},
	{"claude-sonnet-4-6", "Claude Sonnet 4.6", "claude-sonnet-4-6", 0, []string{}},
	{"claude-haiku-4-5", "Claude Haiku 4.5", "claude-haiku-4-5@20251001", 0, []string{}},
}

func (m claudeModel) entry(provider, source string) entry {
	e := entry{Provider: provider, ID: provider + "/" + m.id, Label: m.label, Source: source, Aliases: []string{m.id}, ContextTokens: m.context, ReasoningEfforts: m.efforts}
	if m.context > 0 {
		e.Input = []string{"text", "image"}
	}
	return e
}

func openAIModel(id, label string, price pricing, long ...override) entry {
	reasoning := true
	return entry{
		Provider: "openai", ID: id, Label: label, Source: "openai",
		ContextTokens: 1_050_000, MaxOutputTokens: 128_000, Input: []string{"text", "image"},
		Reasoning: &reasoning, ReasoningEfforts: []string{"high", "xhigh"},
		Pricing: &price, PricingOverrides: long,
	}
}

func geminiModel(id, label string, price pricing, long ...override) entry {
	reasoning := true
	return entry{
		Provider: "vertex", ID: "vertex/" + id, Label: label, Source: "vertex",
		API: "openai-completions", Aliases: []string{id}, UpstreamID: "google/" + id,
		ContextTokens: 1_048_576, MaxOutputTokens: 65_536, Input: []string{"text", "image"},
		Reasoning: &reasoning, ReasoningEfforts: []string{"high"},
		Pricing: &price, PricingOverrides: long,
	}
}

// Prices are US dollars per million tokens: input, output, cache read, cache write.
func above(tokens int, input, output, cacheRead, cacheWrite float64) override {
	return override{Input: &input, Output: &output, CacheRead: &cacheRead, CacheWrite: &cacheWrite, AboveInputTokens: tokens}
}

func directModels() []entry {
	var models []entry
	for _, model := range claudeModels {
		models = append(models, model.entry("anthropic", "openclaw-release"))
	}
	return append(models,
		openAIModel("gpt-6.3-astra", "GPT-6.3 Astra", pricing{8, 40, 0.4, 10}, above(272_000, 16, 60, 0.8, 20)),
		openAIModel("gpt-6.2-astra", "GPT-6.2 Astra", pricing{8, 40, 0.4, 10}, above(272_000, 16, 60, 0.8, 20)),
		openAIModel("gpt-6.2-sol", "GPT-6.2 Sol", pricing{2, 10, 0.1, 2.5}, above(272_000, 4, 15, 0.2, 5)),
		openAIModel("gpt-6-luna", "GPT-6 Luna", pricing{0.1, 0.5, 0.01, 0.125}),
		openAIModel("gpt-6.1-terra", "GPT-6.1 Terra", pricing{1, 5, 0.05, 1.25}),
		openAIModel("gpt-6.1-sol", "GPT-6.1 Sol", pricing{2, 10, 0.1, 2.5}),
		openAIModel("gpt-6-sol", "GPT-6 Sol", pricing{2, 10, 0.2, 2.5}, above(272_000, 4, 15, 0.4, 5)),
		openAIModel("gpt-6-astra", "GPT-6 Astra", pricing{10, 50, 1, 12.5}, above(272_000, 20, 75, 2, 25)),
		openAIModel("gpt-5.6-sol", "GPT-5.6 Sol", pricing{4, 20, 0.4, 5}, above(272_000, 8, 30, 0.8, 10)),
		openAIModel("gpt-5.6-terra", "GPT-5.6 Terra", pricing{2, 12, 0.2, 2.5}, above(272_000, 4, 18, 0.4, 5)),
		openAIModel("gpt-5.6-luna", "GPT-5.6 Luna", pricing{0.2, 1.2, 0.02, 0.25}, above(272_000, 0.4, 1.8, 0.04, 0.5)),
		entry{Provider: "openai", ID: "gpt-5.4-mini", Label: "GPT-5.4 Mini", Source: "openai", ContextTokens: 400_000, Input: []string{"text", "image"}, ReasoningEfforts: []string{}},
	)
}

func metaModel() entry {
	reasoning, long := true, above(200_000, 0.3, 1.5, 0.012, 0)
	long.CacheWrite = nil
	return entry{
		Provider: "meta", ID: "muse-ember-1.0", Label: "Muse Ember (max)", Source: "meta",
		ContextTokens: 1_048_576, MaxOutputTokens: 524_288, Input: []string{"text", "image"},
		Reasoning: &reasoning, ReasoningEfforts: []string{},
		Pricing: &pricing{0.1, 0.5, 0.004, 0}, PricingOverrides: []override{long},
	}
}

func vertexModels() []entry {
	var models []entry
	for _, model := range claudeModels {
		if model.vertexID != "" {
			e := model.entry("vertex", "vertex")
			e.API, e.UpstreamID = "anthropic-messages", model.vertexID
			models = append(models, e)
		}
	}
	return append(models,
		geminiModel("gemini-3.1-flash-lite", "Gemini 3.1 Flash Lite", pricing{0.25, 1.5, 0.025, 0}),
		geminiModel("gemini-3.5-flash-lite", "Gemini 3.5 Flash Lite", pricing{0.3, 2.5, 0.03, 0}),
		geminiModel("gemini-3-flash-preview", "Gemini 3 Flash Preview", pricing{0.5, 3, 0.05, 0}),
		geminiModel("gemini-3.8-flash", "Gemini 3.8 Flash", pricing{1.5, 7.5, 0.15, 0}),
		geminiModel("gemini-3.5-flash", "Gemini 3.5 Flash", pricing{1.5, 9, 0.15, 0}),
		geminiModel("gemini-3.1-pro-preview", "Gemini 3.1 Pro Preview", pricing{2, 12, 0.2, 0}, above(200_000, 4, 18, 0.4, 0)),
		geminiModel("gemini-4-hydrogen", "Gemini 4 Hydrogen", pricing{1.5, 7.5, 0.075, 0}),
		geminiModel("gemini-4-neon", "Gemini 4 Neon", pricing{3, 15, 0.15, 0}),
		geminiModel("gemini-4-carbon", "Gemini 4 Carbon", pricing{4, 20, 0.2, 0}),
	)
}

// directIDs are the ids OpenClaw's bundled manifests use for the models listed here.
func directIDs() map[string]map[string]bool {
	ids := map[string]map[string]bool{"anthropic": {}, "openai": {}, "google": {}}
	for _, model := range directModels() {
		ids[model.Provider][strings.TrimPrefix(model.ID, "anthropic/")] = true
	}
	for _, model := range vertexModels() {
		if model.API == "openai-completions" {
			ids["google"][strings.TrimPrefix(model.ID, "vertex/")] = true
		}
	}
	return ids
}
