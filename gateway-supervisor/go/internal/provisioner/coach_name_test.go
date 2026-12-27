package provisioner

import (
	"context"
	"path/filepath"
	"testing"
)

type coachNameRPC struct {
	GatewayRPCClient
	patch any
}

func (r *coachNameRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"entries": map[string]any{}}}, Hash: "base"}, nil
}

func (r *coachNameRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *coachNameRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func TestMountNamesAnUnnamedCoachOcto(t *testing.T) {
	state := t.TempDir()
	rpc := &coachNameRPC{}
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
	coach := asMap(asMap(asMap(asMap(rpc.patch)["agents"])["entries"])["octogee-alice-coach"])
	if coach["name"] != "Octo (alice)" || asMap(coach["identity"])["name"] != "Octo" {
		t.Errorf("coach name = %v, identity = %v, want the platform coach name Octo", coach["name"], coach["identity"])
	}
}
