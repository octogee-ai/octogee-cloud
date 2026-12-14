package provisioner

import (
	"context"
	"net/http"
	"testing"
)

type projectLocationRPC struct {
	GatewayRPCClient
	current map[string]any
	patch   any
}

func (r *projectLocationRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: r.current, Hash: "base"}, nil
}

func (r *projectLocationRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *projectLocationRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func TestMountPlacesAGithubProjectAgentInItsWorkspace(t *testing.T) {
	lookup := projectAgentRepoServer(t, map[string]string{"app1/AGENTS.md": "guide", "app1/IDENTITY.md": "identity"}, http.StatusOK)
	rpc := &projectLocationRPC{current: map[string]any{"agents": map[string]any{
		"defaults": map[string]any{"cwd": "/srv/default"},
		"entries":  map[string]any{"octogee-alice-proj-app1-coach": map[string]any{"sandbox": map[string]any{"mode": "all"}}},
	}}}
	l, snap, workspace := githubAgentMount(t, lookup, rpc)
	l.BuilderSlug = "alice"
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	entry := asMap(asMap(asMap(asMap(rpc.patch)["agents"])["entries"])["octogee-alice-proj-app1-coach"])
	if entry["cwd"] != workspace {
		t.Errorf("project agent cwd = %v, want its workspace %s", entry["cwd"], workspace)
	}
	if mode := asMap(entry["sandbox"])["mode"]; mode != "all" {
		t.Errorf("project agent sandbox = %v, want the current sandbox kept", entry["sandbox"])
	}
}
