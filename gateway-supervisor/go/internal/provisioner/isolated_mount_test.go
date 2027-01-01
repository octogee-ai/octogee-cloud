package provisioner

import (
	"context"
	"path/filepath"
	"testing"
)

// mountPatchRPC answers a mount with one config and records what the mount changed.
type mountPatchRPC struct {
	GatewayRPCClient
	current any
	patch   any
	created []string
	reloads int
}

func (r *mountPatchRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: r.current, Hash: "base"}, nil
}

func (r *mountPatchRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *mountPatchRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	r.reloads++
	return SecretsReloadResult{OK: true}, nil
}

func (r *mountPatchRPC) AgentsCreate(_ context.Context, in map[string]any) (string, error) {
	name, _ := in["name"].(string)
	r.created = append(r.created, name)
	return name, nil
}

func emptyRoster() map[string]any {
	return map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
}

func isolatedMount(t *testing.T, current any, env map[string]string) (*LifecycleService, *mountPatchRPC) {
	t.Helper()
	state := t.TempDir()
	rpc := &mountPatchRPC{current: current}
	return &LifecycleService{
		OpenClawDir:  state,
		CustomersDir: filepath.Join(state, "customers"),
		AgentsDir:    filepath.Join(state, "agents"),
		Isolated:     true,
		BuilderSlug:  "alice",
		LookupEnv:    func(name string) string { return env[name] },
		Log:          func(string) {},
		RPC:          rpc,
		ConfigCache:  &ConfigCache{},
	}, rpc
}

var coachChannel = []ChannelBinding{{Scope: "workspace", Kind: "coach-dm", ChannelID: "dddddddddddddddddddddddddd"}}

// isolatedMountPatch mounts alice, whose projects are given, and returns the config patch.
func isolatedMountPatch(t *testing.T, current any, env map[string]string, projects ...BrokerProjectAgent) map[string]any {
	t.Helper()
	return isolatedMountPatchIn(t, coachChannel, current, env, projects...)
}

// withAndWithoutACoachChannel runs a mount for a user whose coach channel exists and for one whose channel is not made yet.
func withAndWithoutACoachChannel(t *testing.T, mount func(t *testing.T, channels []ChannelBinding)) {
	t.Run("with a coach channel", func(t *testing.T) { mount(t, coachChannel) })
	t.Run("before the coach channel is made", func(t *testing.T) { mount(t, nil) })
}

func isolatedMountPatchIn(t *testing.T, channels []ChannelBinding, current any, env map[string]string, projects ...BrokerProjectAgent) map[string]any {
	t.Helper()
	l, rpc := isolatedMount(t, current, env)
	owner := "oooooooooooooooooooooooooo"
	snap := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: &owner, CoachToken: "tok-coach", ProjectAgents: projects, Channels: channels}
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	if len(rpc.created) != 0 {
		t.Fatalf("an isolated mount created agents outside its patch: %v", rpc.created)
	}
	return asMap(rpc.patch)
}

func TestIsolatedMountNamesTheOwnerAndEnablesChat(t *testing.T) {
	patch := isolatedMountPatch(t, emptyRoster(), nil)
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
	}, nil)
	if _, written := asMap(patch["commands"])["ownerAllowFrom"]; written {
		t.Errorf("an existing owner list must be left as it is: %v", patch["commands"])
	}
}
