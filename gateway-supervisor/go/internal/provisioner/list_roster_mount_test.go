package provisioner

import (
	"context"
	"path/filepath"
	"testing"
)

type listRosterRPC struct {
	GatewayRPCClient
	current map[string]any
	patch   any
}

func (r *listRosterRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: r.current, Hash: "base"}, nil
}

func (r *listRosterRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *listRosterRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func TestMountOverAListRosterWritesTheList(t *testing.T) {
	state := t.TempDir()
	rpc := &listRosterRPC{current: map[string]any{"agents": map[string]any{"list": []any{
		map[string]any{"id": "octogee-alice-coach", "name": "Octo (alice)", "model": "platform-openai/gpt-6-luna"},
	}}}}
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
	if err := l.applyUserMountConfigPatch(t.Context(), &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: &owner, CoachToken: "tok-coach"}); err != nil {
		t.Fatal(err)
	}
	agents := asMap(asMap(rpc.patch)["agents"])
	if entries, written := agents["entries"]; written {
		t.Errorf("agents.entries = %v, want no keyed roster written over a list roster", entries)
	}
	list, _ := agents["list"].([]any)
	ids := []any{}
	for _, entry := range list {
		ids = append(ids, asMap(entry)["id"])
	}
	if len(ids) != 2 || ids[0] != "octogee-alice-coach" || ids[1] != SafeDefaultAgentID {
		t.Errorf("agents.list ids = %v, want the coach and the safe default agent", ids)
	}
}
