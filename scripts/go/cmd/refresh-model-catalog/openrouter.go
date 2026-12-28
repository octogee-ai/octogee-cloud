package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type pricing struct {
	Input      float64 `json:"inputPerMTok"`
	Output     float64 `json:"outputPerMTok"`
	CacheRead  float64 `json:"cacheReadPerMTok"`
	CacheWrite float64 `json:"cacheWritePerMTok"`
}

type override struct {
	Input            *float64 `json:"inputPerMTok,omitempty"`
	Output           *float64 `json:"outputPerMTok,omitempty"`
	CacheRead        *float64 `json:"cacheReadPerMTok,omitempty"`
	CacheWrite       *float64 `json:"cacheWritePerMTok,omitempty"`
	AboveInputTokens int      `json:"aboveInputTokens"`
}

type entry struct {
	Provider               string     `json:"provider"`
	ID                     string     `json:"id"`
	Label                  string     `json:"label"`
	Source                 string     `json:"source"`
	API                    string     `json:"api,omitempty"`
	Aliases                []string   `json:"aliases,omitempty"`
	UpstreamID             string     `json:"upstreamId,omitempty"`
	ContextTokens          int        `json:"contextTokens,omitempty"`
	Input                  []string   `json:"input,omitempty"`
	MaxOutputTokens        int        `json:"maxOutputTokens,omitempty"`
	Reasoning              *bool      `json:"reasoning,omitempty"`
	ReasoningEfforts       []string   `json:"reasoningEfforts"`
	Pricing                *pricing   `json:"pricing,omitempty"`
	PricingOverrides       []override `json:"pricingOverrides,omitempty"`
	DefaultReasoningEffort string     `json:"defaultReasoningEffort,omitempty"`
}

var (
	modelID      = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._:-]*$`)
	decimal      = regexp.MustCompile(`^\d+(\.\d+)?$`)
	vendorPrefix = regexp.MustCompile(`^[^:]+: `)
	overrideKeys = []string{"min_prompt_tokens", "prompt", "completion", "input_cache_read", "input_cache_write"}
)

func object(value any) map[string]any { fields, _ := value.(map[string]any); return fields }
func list(value any) []any            { items, _ := value.([]any); return items }
func text(value any) string           { s, _ := value.(string); return s }

func positiveInteger(value any) int {
	n, _ := value.(float64)
	if n <= 0 || n != math.Trunc(n) || n > 1<<53-1 {
		return 0
	}
	return int(n)
}

func perMillion(value any) *float64 {
	if !decimal.MatchString(text(value)) {
		return nil
	}
	price, err := strconv.ParseFloat(text(value), 64)
	price *= 1_000_000
	if err != nil || math.IsInf(price, 0) {
		return nil
	}
	return &price
}

func tokenPricing(rates map[string]any) *pricing {
	input, output := perMillion(rates["prompt"]), perMillion(rates["completion"])
	if input == nil || output == nil {
		return nil
	}
	return &pricing{*input, *output, *cmp.Or(perMillion(rates["input_cache_read"]), input), *cmp.Or(perMillion(rates["input_cache_write"]), input)}
}

func pricingOverrides(rules []any) []override {
	var overrides []override
	for _, value := range rules {
		rule := object(value)
		threshold := positiveInteger(rule["min_prompt_tokens"])
		known := threshold > 0
		for key := range rule {
			known = known && slices.Contains(overrideKeys, key)
		}
		if known {
			overrides = append(overrides, override{perMillion(rule["prompt"]), perMillion(rule["completion"]), perMillion(rule["input_cache_read"]), perMillion(rule["input_cache_write"]), threshold})
		}
	}
	return overrides
}

func compatibleModel(model map[string]any, today string) (entry, bool) {
	architecture := object(model["architecture"])
	inputs, outputs, parameters := list(architecture["input_modalities"]), list(architecture["output_modalities"]), list(model["supported_parameters"])
	id := text(model["id"])
	expires, limited := model["expiration_date"].(string)
	label := strings.TrimSpace(vendorPrefix.ReplaceAllString(text(model["name"]), ""))
	context := positiveInteger(model["context_length"])
	if len(id) > 108 || !modelID.MatchString(id) || strings.HasSuffix(id, ":batch") || label == "" || context == 0 || limited && expires <= today ||
		!slices.Contains(parameters, any("tools")) || !slices.Contains(inputs, any("text")) || len(outputs) != 1 || outputs[0] != "text" {
		return entry{}, false
	}
	rates := object(model["pricing"])
	reasoning := slices.Contains(parameters, any("reasoning"))
	compatible := entry{
		Provider: "openrouter", ID: id, Label: label, Source: "openrouter",
		ContextTokens: context, Input: []string{"text"},
		MaxOutputTokens: min(positiveInteger(object(model["top_provider"])["max_completion_tokens"]), context),
		Reasoning:       &reasoning, ReasoningEfforts: []string{},
		Pricing: tokenPricing(rates), PricingOverrides: pricingOverrides(list(rates["overrides"])),
	}
	if slices.Contains(inputs, any("image")) {
		compatible.Input = append(compatible.Input, "image")
	}
	for _, effort := range []string{"high", "xhigh"} {
		if slices.Contains(list(object(model["reasoning"])["supported_efforts"]), any(effort)) {
			compatible.ReasoningEfforts = append(compatible.ReasoningEfforts, effort)
		}
	}
	return compatible, true
}

const idOrder = "_-:./0123456789abcdefghijklmnopqrstuvwxyz"

// compareIDs keeps the order the model pickers show: punctuation, digits, then letters in either case.
func compareIDs(a, b string) int {
	rank := func(x, y rune) int { return strings.IndexRune(idOrder, x) - strings.IndexRune(idOrder, y) }
	return cmp.Or(slices.CompareFunc([]rune(strings.ToLower(a)), []rune(strings.ToLower(b)), rank), strings.Compare(b, a))
}

func parseOpenRouter(payload []byte, today string) ([]entry, error) {
	var response any
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, err
	}
	var entries []entry
	for _, model := range list(object(response)["data"]) {
		if compatible, ok := compatibleModel(object(model), today); ok {
			entries = append(entries, compatible)
		}
	}
	if len(entries) == 0 {
		return nil, errors.New("OpenRouter returned no compatible agent models")
	}
	slices.SortFunc(entries, func(a, b entry) int { return compareIDs(a.ID, b.ID) })
	for i := range entries[1:] {
		if entries[i].ID == entries[i+1].ID {
			return nil, errors.New("OpenRouter returned duplicate model IDs: " + entries[i].ID)
		}
	}
	return entries, nil
}
