package provisioner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
)

type sharedMountPatchRPC struct {
	GatewayRPCClient
	current map[string]any
	patch   any
}

func (r *sharedMountPatchRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: r.current, Hash: "base"}, nil
}

func (r *sharedMountPatchRPC) AgentsCreate(_ context.Context, in map[string]any) (string, error) {
	name, _ := in["name"].(string)
	return name, nil
}

func (r *sharedMountPatchRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *sharedMountPatchRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func sharedMountPatch(t *testing.T, snap *BrokerUserSnapshot, current map[string]any) map[string]any {
	t.Helper()
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCLAW_DIR", state)
	configPath := filepath.Join(state, "openclaw.json")
	raw, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"ANTHROPIC_BASE_URL": "http://llm-broker:3010", "PLATFORM_OPENAI_BASE_URL": "http://llm-broker:3010/v1"}
	rpc := &sharedMountPatchRPC{current: current}
	l := &LifecycleService{
		OpenClawDir:    state,
		OpenClawConfig: configPath,
		CustomersDir:   filepath.Join(state, "customers"),
		AgentsDir:      filepath.Join(state, "agents"),
		LookupEnv:      func(name string) string { return env[name] },
		Log:            func(string) {},
		RPC:            rpc,
		ConfigCache:    &ConfigCache{},
		mountProfiles: prebootconfig.BrokerProfileSweepOptions{
			AgentsDir:     filepath.Join(state, "agents"),
			ReadAuthStore: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil },
			SecretsApply:  func(context.Context, prebootconfig.OpenClawSecretsPlan) error { return nil },
		},
	}
	owner := "oooooooooooooooooooooooooo"
	snap.Slug, snap.CustomerMMUserID, snap.CoachToken = "alice", &owner, "tok-coach"
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	return asMap(rpc.patch)
}

func userModelResidueConfig() map[string]any {
	return map[string]any{
		"agents": map[string]any{
			"entries": map[string]any{
				"octogee-alice-coach":          map[string]any{"model": "platform-openai/gpt-6-luna", "agentRuntime": map[string]any{"id": "claude-cli"}},
				"octogee-alice-proj-old-coach": map[string]any{"model": map[string]any{"primary": "openai-codex/gpt-5.6-luna", "fallbacks": []any{}}, "agentRuntime": map[string]any{"id": "codex"}},
				"octogee-bob-coach":            map[string]any{"model": "claude-cli/claude-opus-5"},
			},
			"defaults": map[string]any{
				"model":        map[string]any{"primary": "platform-openai/gpt-6-luna", "fallbacks": []any{}},
				"models":       map[string]any{"claude-cli/claude-opus-5": map[string]any{}, "platform-openai/gpt-6-luna": map[string]any{}},
				"agentRuntime": map[string]any{"id": "claude-cli"},
			},
		},
		"auth": map[string]any{"profiles": map[string]any{
			"anthropic:claude-cli": map[string]any{"provider": "claude-cli", "mode": "oauth"},
			"anthropic:default":    map[string]any{"provider": "anthropic", "mode": "api_key"},
		}},
		"models": map[string]any{"providers": map[string]any{
			"anthropic":       map[string]any{"baseUrl": "http://llm-broker:3010"},
			"platform-openai": map[string]any{"baseUrl": "http://llm-broker:3010/v1", "models": []any{}},
			"claude-cli":      map[string]any{"baseUrl": "http://claude"},
		}},
	}
}

func patchRemoves(m map[string]any, key string) bool {
	value, present := m[key]
	return present && value == nil
}

func TestSharedMountRemovesTheUserModelCredentialRuntime(t *testing.T) {
	patch := sharedMountPatch(t, &BrokerUserSnapshot{}, userModelResidueConfig())
	agents := asMap(patch["agents"])
	entries := asMap(agents["entries"])
	stale := asMap(entries["octogee-alice-proj-old-coach"])
	if model := asMap(stale["model"]); model["primary"] != "platform-openai/gpt-6-luna" {
		t.Errorf("stale project agent model = %v, want the safe catalog model", stale["model"])
	}
	if !patchRemoves(stale, "agentRuntime") {
		t.Errorf("stale project agent agentRuntime = %v, want it removed", stale)
	}
	if !patchRemoves(asMap(entries["octogee-alice-coach"]), "agentRuntime") {
		t.Errorf("coach agentRuntime = %v, want it removed", entries["octogee-alice-coach"])
	}
	if _, touched := entries["octogee-bob-coach"]; touched {
		t.Errorf("another user's agent was patched: %v", entries["octogee-bob-coach"])
	}
	defaults := asMap(agents["defaults"])
	if !patchRemoves(asMap(defaults["models"]), "claude-cli/claude-opus-5") {
		t.Errorf("agents.defaults.models = %v, want the non-catalog model removed", defaults["models"])
	}
	if !patchRemoves(defaults, "agentRuntime") {
		t.Errorf("agents.defaults = %v, want agentRuntime removed", defaults)
	}
	profiles := asMap(asMap(patch["auth"])["profiles"])
	if !patchRemoves(profiles, "anthropic:claude-cli") {
		t.Errorf("auth.profiles = %v, want the subscription profile removed", profiles)
	}
	if _, touched := profiles["anthropic:default"]; touched {
		t.Errorf("auth.profiles = %v, want the platform profile kept", profiles)
	}
	if providers := asMap(asMap(patch["models"])["providers"]); !patchRemoves(providers, "claude-cli") || len(providers) != 1 {
		t.Errorf("models.providers = %v, want only the subscription provider removed", providers)
	}
}

func TestSharedMountKeepsTheRuntimeOfAnActiveUserKey(t *testing.T) {
	snap := &BrokerUserSnapshot{BYOTActive: true, SystemConfig: map[string]any{"byot": map[string]any{"provider": "anthropic"}}}
	patch := sharedMountPatch(t, snap, userModelResidueConfig())
	if _, touched := patch["auth"]; touched {
		t.Errorf("auth = %v, want an active user key left to its own sync", patch["auth"])
	}
	if _, touched := asMap(asMap(patch["agents"])["entries"])["octogee-alice-proj-old-coach"]; touched {
		t.Errorf("stale project agent was patched for an active user key")
	}
}
