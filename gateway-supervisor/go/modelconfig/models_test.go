package modelconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestOwnedModelPolicy(t *testing.T) {
	const coach = "octogee-alice-coach"
	const project = "octogee-alice-proj-app-coach"
	const foreign = "octogee-bob-coach"
	const builder = "platform-openai/gpt-6.1-terra"
	const picked = "anthropic/claude-opus-5"
	sys := map[string]any{"agentModels": map[string]any{project: selection(picked), foreign: selection(picked)}}
	in := Input{Slug: "alice", BuilderDefault: selection(builder, defaultHouse), House: "not-in-catalog", System: sys}
	for _, tc := range []struct {
		tier             string
		isolated, active bool
		owner, proj      string
		trim             bool
	}{
		{"catalog", false, false, builder, picked, false},
		{"house_only", false, true, defaultHouse, defaultHouse, true},
		{"house_only", true, true, "openai/gpt-5", picked, false},
		{"house_only", true, false, defaultHouse, defaultHouse, true},
	} {
		sys["modelCredential"] = map[string]any{"active": tc.active, "provider": "openai"}
		in.Policy = map[string]any{"modelAccess": tc.tier}
		in.Isolated = tc.isolated
		items := []map[string]any{{"id": coach, "tools": map[string]any{"fs": "preserve", "allow": []string{"read"}}}, {"id": project}, {"id": foreign, "model": "keep"}}
		in.Mount(items)
		if asObject(items[0]["model"])["primary"] != tc.owner || asObject(items[1]["model"])["primary"] != tc.proj || items[2]["model"] != "keep" {
			t.Fatalf("bad mount %+v", items)
		}
		tools := asObject(items[0]["tools"])
		if tools["fs"] != "preserve" || (tools["profile"] == "minimal") != tc.trim || (tools["allow"] == nil) != tc.trim {
			t.Errorf("tools: %v", tools)
		}
		if tc.trim {
			in.Policy = map[string]any{"modelAccess": "catalog"}
			in.Mount(items)
			if !equal(items[0]["tools"], map[string]any{"fs": "preserve"}) {
				t.Fatal("did not restore inherited tools")
			}
		}
	}
	in.Isolated = false
	sys["agentModels"] = map[string]any{coach: selection("claude-cli/claude-opus-5", picked)}
	if got, _ := in.forAgent(coach); got["primary"] != picked {
		t.Fatalf("shared agent kept private ref or lost fallback: %v", got)
	}
	in.Isolated = true
	if got, _ := in.forAgent(coach); got["primary"] != "claude-cli/claude-opus-5" {
		t.Fatal(got)
	}
}

func TestModelPatchPreservesSiblings(t *testing.T) {
	input := Input{Slug: "alice", Policy: map[string]any{"modelAccess": "house_only"}}
	for _, keyed := range []bool{true, false} {
		coach := map[string]any{"id": "octogee-alice-coach", "tools": map[string]any{"allow": []string{"read"}}}
		foreign := map[string]any{"id": "octogee-bob-coach", "model": "keep"}
		agents := map[string]any{"list": []any{coach, foreign, "malformed"}}
		if keyed {
			agents = map[string]any{"entries": map[string]any{"octogee-alice-coach": coach, "octogee-bob-coach": foreign}}
		}
		patch, paths, err := input.Patch(map[string]any{"agents": agents})
		if err != nil || len(paths) == 0 {
			t.Fatal(err)
		}
		out := asObject(patch["agents"])
		if keyed {
			if len(asObject(out["entries"])) != 1 || asObject(out["entries"])["octogee-bob-coach"] != nil {
				t.Fatal("modified foreign agent")
			}
		} else if list, _ := out["list"].([]any); len(list) != 3 || !equal(list[1], foreign) || list[2] != "malformed" {
			t.Fatal("lost a sibling")
		}
		if coach["model"] != nil {
			t.Fatal("mutated original")
		}
	}
}

func TestConfigLeaseAndHashRetry(t *testing.T) {
	dir := t.TempDir()
	count := 0
	err := Apply(context.Background(), dir, Input{Slug: "alice"}, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if _, err := os.Stat(filepath.Join(dir, "system_config.sync.lock")); err != nil {
			t.Error(err)
		}
		if method == "config.get" {
			count++
			return []byte(fmt.Sprintf(`{"hash":"h%d","config":{"agents":{"entries":{"octogee-alice-coach":{}}}}}`, count)), nil
		}
		if method != "config.patch" || params["baseHash"] != fmt.Sprintf("h%d", count) {
			t.Fatal(params)
		}
		if count == 1 {
			return nil, errors.New("config changed since last load")
		}
		return []byte(`{"ok":true}`), nil
	})
	if err != nil || count != 2 {
		t.Fatal(err, count)
	}
	if _, err := os.Stat(filepath.Join(dir, "system_config.sync.lock")); !os.IsNotExist(err) {
		t.Error("lease leaked")
	}
}

func TestSafeModelRef(t *testing.T) {
	const coach = "octogee-alice-coach"
	const builder = "platform-openai/gpt-6.1-terra"
	const picked = "anthropic/claude-opus-5"
	for _, tc := range []struct {
		name string
		in   Input
		want string
	}{
		{"default", Input{Slug: "alice"}, defaultHouse},
		{"house only", Input{Slug: "alice", Policy: map[string]any{"modelAccess": "house_only"}, House: builder, System: map[string]any{"agentModels": map[string]any{coach: selection(picked)}}}, builder},
		{"house only outside the catalog", Input{Slug: "alice", Policy: map[string]any{"modelAccess": "house_only"}, House: "not-in-catalog"}, defaultHouse},
		{"coach selection", Input{Slug: "alice", BuilderDefault: selection(builder), System: map[string]any{"agentModels": map[string]any{coach: selection(picked)}}}, picked},
		{"private coach selection", Input{Slug: "alice", BuilderDefault: selection(builder), System: map[string]any{"agentModels": map[string]any{coach: selection("claude-cli/claude-opus-5")}}}, builder},
		{"builder default with a private fallback", Input{Slug: "alice", BuilderDefault: selection(builder, "claude-cli/claude-opus-5")}, defaultHouse},
	} {
		if got := tc.in.SafeModelRef(); got != tc.want {
			t.Errorf("%s: SafeModelRef() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
