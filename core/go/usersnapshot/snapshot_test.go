package usersnapshot

import (
	"reflect"
	"testing"
)

func TestModelDials(t *testing.T) {
	const (
		house    = "platform-openai/gpt-6-luna"
		primary  = "platform-openai/gpt-6.1-terra"
		fallback = "platform-openrouter/z-ai/glm-5.2"
		custom   = "platform-meta/muse-ember-1.0"
	)
	for _, tc := range []struct {
		name           string
		dials          map[string]any
		house, primary string
		fallbacks      []string
	}{
		{"absent", nil, house, primary, []string{fallback}},
		{"null", map[string]any{"freeTierModelRef": nil, "builderAgentModelRef": nil, "builderAgentFallbackModelRef": nil}, house, primary, []string{}},
		{"stale primary", map[string]any{"builderAgentModelRef": "platform-openai/retired", "builderAgentFallbackModelRef": custom}, house, primary, []string{custom}},
		{"stale fallback", map[string]any{"builderAgentModelRef": custom, "builderAgentFallbackModelRef": "platform-openai/retired"}, house, custom, []string{fallback}},
		{"invalid", map[string]any{"freeTierModelRef": "retired", "builderAgentModelRef": true, "builderAgentFallbackModelRef": 1}, house, primary, []string{fallback}},
		{"custom", map[string]any{"freeTierModelRef": primary, "builderAgentModelRef": custom, "builderAgentFallbackModelRef": house}, primary, custom, []string{house}},
		{"duplicate", map[string]any{"builderAgentModelRef": custom, "builderAgentFallbackModelRef": custom}, house, custom, []string{}},
		{"default duplicates primary", map[string]any{"builderAgentModelRef": fallback}, house, fallback, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotHouse, gotBuilder := ModelDials(tc.dials)
			want := map[string]any{"primary": tc.primary, "fallbacks": tc.fallbacks}
			if gotHouse != tc.house || !reflect.DeepEqual(gotBuilder, want) {
				t.Fatalf("got %q %#v, want %q %#v", gotHouse, gotBuilder, tc.house, want)
			}
		})
	}
}
