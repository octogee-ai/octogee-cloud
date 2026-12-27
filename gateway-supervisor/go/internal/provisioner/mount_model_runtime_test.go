package provisioner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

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
	rpc := &sharedMountPatchRPC{current: current}
	if err := runSharedMountPatch(t, t.Context(), snap, current, rpc); err != nil {
		t.Fatal(err)
	}
	return asMap(rpc.patch)
}

func runSharedMountPatch(t *testing.T, ctx context.Context, snap *BrokerUserSnapshot, current map[string]any, rpc GatewayRPCClient) error {
	t.Helper()
	return sharedMountLifecycle(t, snap, current, rpc).applyUserMountConfigPatch(ctx, snap)
}

func sharedMountLifecycle(t *testing.T, snap *BrokerUserSnapshot, current map[string]any, rpc GatewayRPCClient) *LifecycleService {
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
	return l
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

type remountReloadRPC struct {
	*sharedMountPatchRPC
	mode           string
	cancel         context.CancelFunc
	reads, reloads int
}

func (r *remountReloadRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	r.reloads++
	if r.mode == "nack" {
		return SecretsReloadResult{}, nil
	}
	if r.mode == "invalid" {
		return SecretsReloadResult{}, &OpenclawWireError{Code: "rpc-error", ServerCode: "INVALID_REQUEST"}
	}
	if r.reloads == 1 || r.mode == "twice" {
		return SecretsReloadResult{}, &OpenclawWireError{Code: "rpc-error", ServerCode: "UNAVAILABLE"}
	}
	return SecretsReloadResult{OK: true, WarningCount: 1}, nil
}

func (r *remountReloadRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	if r.reloads == 0 {
		return r.sharedMountPatchRPC.ConfigGet(ctx)
	}
	r.reads++
	if r.mode == "cancel" {
		r.cancel()
	}
	if r.mode == "missing" {
		return ConfigGetResult{}, nil
	}
	if r.reads == 1 {
		return ConfigGetResult{}, &OpenclawWireError{Code: "connect-failed"}
	}
	if r.reads == 2 || r.mode == "timeout" {
		return ConfigGetResult{ConfigRevisionHash: "a", AppliedConfigHash: "old"}, nil
	}
	return ConfigGetResult{ConfigRevisionHash: "b", AppliedConfigHash: "b"}, nil
}

func TestSharedRemountSecretsReload(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		reloads int
		ok      bool
	}{
		{"superseded", 2, true}, {"twice", 2, false}, {"invalid", 1, false}, {"nack", 1, false},
		{"cancel", 1, false}, {"missing", 1, false}, {"timeout", 1, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cfg := userModelResidueConfig()
				rpc := &remountReloadRPC{sharedMountPatchRPC: &sharedMountPatchRPC{current: cfg}, mode: tc.mode, cancel: cancel}
				err := runSharedMountPatch(t, ctx, &BrokerUserSnapshot{}, cfg, rpc)
				if (err == nil) != tc.ok || rpc.reloads != tc.reloads || tc.reloads == 2 && rpc.reads != 3 || (tc.mode == "nack" || tc.mode == "invalid") && rpc.reads != 0 {
					t.Fatalf("reloads=%d reads=%d err=%v", rpc.reloads, rpc.reads, err)
				}
			})
		})
	}
}

type retryProjectRPC struct {
	*sharedMountPatchRPC
	reloads int
}

func (r *retryProjectRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	r.reloads++
	return SecretsReloadResult{OK: r.reloads > 1}, nil
}

func TestSharedProjectRetryReloadsPersistedProfilesBeforeReadiness(t *testing.T) {
	token, pending, id := "project-token", "provisioning", "activation"
	snap := &BrokerUserSnapshot{ProjectAgents: []BrokerProjectAgent{{Enabled: true, ProjectID: "old", Token: &token, Status: &pending, ActivationID: &id}}}
	cfg := userModelResidueConfig()
	rpc := &retryProjectRPC{sharedMountPatchRPC: &sharedMountPatchRPC{current: cfg}}
	l := sharedMountLifecycle(t, snap, cfg, rpc)
	writes := 0
	profiles := map[string]map[string]any{}
	l.mountProfiles.ReadAuthStore = func(_ context.Context, dir string) (map[string]any, error) {
		return profiles[filepath.Base(filepath.Dir(dir))], nil
	}
	l.mountProfiles.SecretsApply = func(_ context.Context, plan prebootconfig.OpenClawSecretsPlan) error {
		writes++
		for _, target := range plan.Targets {
			profiles[target.AgentID] = map[string]any{"profiles": map[string]any{"anthropic:default": map[string]any{"type": "api_key", "provider": "anthropic", "keyRef": map[string]any{"id": target.Ref.ID}}}}
		}
		return nil
	}
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err == nil || rpc.reloads != 1 {
		t.Fatalf("expected failed first reload, got %v (%d reloads)", err, rpc.reloads)
	}
	if profiles["octogee-alice-proj-old-coach"] == nil || writes == 0 {
		t.Fatal("first mount did not persist the project profile")
	}
	firstWrites := writes
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil || rpc.reloads != 2 {
		t.Fatalf("retry must refresh the running gateway, got %v (%d reloads)", err, rpc.reloads)
	}
	if writes != firstWrites {
		t.Fatalf("retry rewrote unchanged profiles: %d writes before, %d after", firstWrites, writes)
	}
}
