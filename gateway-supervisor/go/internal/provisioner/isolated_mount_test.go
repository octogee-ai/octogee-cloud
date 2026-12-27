package provisioner

import (
	"context"
	"path/filepath"
	"testing"
)

type mountPatchRPC struct {
	GatewayRPCClient
	current any
	patch   any
}

func (r *mountPatchRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: r.current, Hash: "base"}, nil
}

func (r *mountPatchRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *mountPatchRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func isolatedMountPatch(t *testing.T, current map[string]any) map[string]any {
	t.Helper()
	state := t.TempDir()
	rpc := &mountPatchRPC{current: current}
	l := &LifecycleService{
		OpenClawDir:  state,
		CustomersDir: filepath.Join(state, "customers"),
		AgentsDir:    filepath.Join(state, "agents"),
		Isolated:     true,
		BuilderSlug:  "alice",
		LookupEnv:    func(string) string { return "" },
		Log:          func(string) {},
		RPC:          rpc,
		ConfigCache:  &ConfigCache{},
	}
	owner := "oooooooooooooooooooooooooo"
	snap := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: &owner, CoachToken: "tok-coach",
		Channels: []ChannelBinding{{Scope: "workspace", Kind: "coach-dm", ChannelID: "dddddddddddddddddddddddddd"}}}
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	return asMap(rpc.patch)
}

func TestIsolatedMountNamesTheOwnerAndEnablesChat(t *testing.T) {
	patch := isolatedMountPatch(t, map[string]any{"agents": map[string]any{"entries": map[string]any{}}})
	owners, _ := asMap(patch["commands"])["ownerAllowFrom"].([]any)
	if len(owners) != 1 || owners[0] != "mattermost:oooooooooooooooooooooooooo" {
		t.Errorf("commands.ownerAllowFrom = %v, want the owner's chat identity", asMap(patch["commands"])["ownerAllowFrom"])
	}
	if enabled := asMap(asMap(patch["channels"])["mattermost"])["enabled"]; enabled != true {
		t.Errorf("channels.mattermost.enabled = %v, want true", enabled)
	}
	inherit := asMap(asMap(asMap(patch["agents"])["defaults"])["authInheritance"])
	if inherit["agentId"] != SafeDefaultAgentID {
		t.Errorf("agents.defaults.authInheritance = %v, want the safe default agent", inherit)
	}
}

func TestIsolatedMountKeepsAnOwnerListAlreadySet(t *testing.T) {
	patch := isolatedMountPatch(t, map[string]any{
		"agents":   map[string]any{"entries": map[string]any{}},
		"commands": map[string]any{"ownerAllowFrom": []any{"mattermost:eeeeeeeeeeeeeeeeeeeeeeeeee"}},
	})
	if _, written := asMap(patch["commands"])["ownerAllowFrom"]; written {
		t.Errorf("an existing owner list must be left as it is: %v", patch["commands"])
	}
}
