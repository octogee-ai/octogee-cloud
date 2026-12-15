package provisioner

import (
	"context"
	"path/filepath"
	"testing"
)

type chatEndpointRPC struct {
	GatewayRPCClient
	current map[string]any
	patch   any
}

func (r *chatEndpointRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: r.current, Hash: "base"}, nil
}

func (r *chatEndpointRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *chatEndpointRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func TestIsolatedMountKeepsTheChatEndpointOfAnAccount(t *testing.T) {
	state := t.TempDir()
	rpc := &chatEndpointRPC{current: map[string]any{
		"agents": map[string]any{"entries": map[string]any{}},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{
			"alice-coach": map[string]any{"baseUrl": "https://chat.example"},
		}}},
	}}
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
	account := asMap(asMap(asMap(asMap(asMap(rpc.patch)["channels"])["mattermost"])["accounts"])["alice-coach"])
	if account["baseUrl"] != "https://chat.example" {
		t.Errorf("coach account baseUrl = %v, want the endpoint already set on the isolated gateway", account["baseUrl"])
	}
}

func TestMountedAccountBaseURL(t *testing.T) {
	const mmURL = "http://mattermost:8065"
	current := func(baseURL any) any {
		account := map[string]any{}
		if baseURL != nil {
			account["baseUrl"] = baseURL
		}
		return map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": account}}}}
	}
	mounting := map[string]any{"baseUrl": PlatformMattermostBaseURL}
	for _, tc := range []struct {
		name          string
		current       any
		mounting      map[string]any
		platformOwned bool
		mmURL         string
		want          any
	}{
		{"shared, resolved endpoint kept", current(mmURL), mounting, true, mmURL, mmURL},
		{"shared, other endpoint replaced", current("https://chat.example"), mounting, true, mmURL, PlatformMattermostBaseURL},
		{"shared, no MM_URL", current(""), mounting, true, "", PlatformMattermostBaseURL},
		{"shared, no account", map[string]any{}, mounting, true, mmURL, PlatformMattermostBaseURL},
		{"isolated, existing endpoint kept", current("https://chat.example"), mounting, false, mmURL, "https://chat.example"},
		{"isolated, mounted endpoint", current(nil), map[string]any{"baseUrl": "https://mounted.example"}, false, mmURL, "https://mounted.example"},
		{"isolated, no endpoint", current(nil), map[string]any{}, false, mmURL, PlatformMattermostBaseURL},
	} {
		if got := mountedAccountBaseURL(tc.current, "alice-coach", tc.mounting, tc.platformOwned, tc.mmURL); got != tc.want {
			t.Errorf("%s: baseUrl = %v, want %v", tc.name, got, tc.want)
		}
	}
}
