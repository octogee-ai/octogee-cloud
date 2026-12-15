package provisioner

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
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

func TestGithubProjectAgentWorkingDirectory(t *testing.T) {
	const id, checkout, workspace = "octogee-alice-proj-app1-coach", "/oc/customers/alice/projects/app1", "/oc/customers/alice/.system/project-coaches/app1"
	for _, tc := range []struct {
		name     string
		checkout string
		current  map[string]any
		wantCwd  any
	}{
		{"ready checkout, sandbox unset", checkout, map[string]any{}, checkout},
		{"ready checkout, sandbox off", checkout, map[string]any{"entries": map[string]any{id: map[string]any{"sandbox": map[string]any{"mode": "off"}}}}, checkout},
		{"ready checkout, sandbox on", checkout, map[string]any{"entries": map[string]any{id: map[string]any{"sandbox": map[string]any{"mode": "all"}}}}, nil},
		{"ready checkout, sandbox on by default", checkout, map[string]any{"defaults": map[string]any{"sandbox": map[string]any{"mode": "all"}}}, nil},
		{"ready checkout, sandbox on by default with a default cwd", checkout, map[string]any{"defaults": map[string]any{"cwd": "/srv", "sandbox": map[string]any{"mode": "all"}}}, workspace},
		{"no checkout", "", map[string]any{}, nil},
		{"no checkout with a default cwd", "", map[string]any{"defaults": map[string]any{"cwd": "/srv"}}, workspace},
	} {
		entries := []map[string]any{{"id": id, "workspace": workspace}, {"id": "octogee-alice-proj-plain-coach", "workspace": "/oc/customers/alice/projects/plain"}}
		placeGithubProjectAgents(map[string]any{"agents": tc.current}, entries, map[string]string{id: tc.checkout})
		if entries[0]["cwd"] != tc.wantCwd {
			t.Errorf("%s: cwd = %v, want %v", tc.name, entries[0]["cwd"], tc.wantCwd)
		}
		if _, set := entries[1]["cwd"]; set {
			t.Errorf("%s: a project agent that is not GitHub-backed got a cwd", tc.name)
		}
	}
}

func (r *projectLocationRPC) AgentsCreate(_ context.Context, in map[string]any) (string, error) {
	name, _ := in["name"].(string)
	return name, nil
}

func TestSharedMountLeavesAGithubProjectAgentWhereItIs(t *testing.T) {
	lookup := projectAgentRepoServer(t, map[string]string{"app1/AGENTS.md": "guide", "app1/IDENTITY.md": "identity"}, http.StatusOK)
	rpc := &projectLocationRPC{current: map[string]any{"agents": map[string]any{
		"defaults": map[string]any{"cwd": "/srv/default"},
		"entries": map[string]any{
			"octogee-alice-coach":           map[string]any{},
			"octogee-alice-proj-app1-coach": map[string]any{"sandbox": map[string]any{"mode": "all"}},
		},
	}}}
	l, snap, _ := githubAgentMount(t, lookup, rpc)
	l.Isolated = false
	state, err := filepath.EvalSymlinks(l.OpenClawDir)
	if err != nil {
		t.Fatal(err)
	}
	l.OpenClawDir, l.CustomersDir, l.AgentsDir = state, filepath.Join(state, "customers"), filepath.Join(state, "agents")
	l.OpenClawConfig = filepath.Join(state, "openclaw.json")
	if err := os.WriteFile(l.OpenClawConfig, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l.mountProfiles = prebootconfig.BrokerProfileSweepOptions{
		AgentsDir:     l.AgentsDir,
		ReadAuthStore: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil },
		SecretsApply:  func(context.Context, prebootconfig.OpenClawSecretsPlan) error { return nil },
	}
	if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	entry := asMap(asMap(asMap(asMap(rpc.patch)["agents"])["entries"])["octogee-alice-proj-app1-coach"])
	if cwd, set := entry["cwd"]; set {
		t.Errorf("shared project agent cwd = %v, want it left as it is", cwd)
	}
	if sandbox, set := entry["sandbox"]; set {
		t.Errorf("shared project agent sandbox = %v, want it left as it is", sandbox)
	}
}
