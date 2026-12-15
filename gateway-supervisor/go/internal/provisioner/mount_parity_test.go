package provisioner

import (
	"context"
	"path/filepath"
	"testing"
)

type memorySearchRPC struct {
	GatewayRPCClient
	patch any
}

func (r *memorySearchRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"entries": map[string]any{}}}, Hash: "base"}, nil
}

func (r *memorySearchRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *memorySearchRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func TestMountAcceptsEveryEmbeddingsFlagSpelling(t *testing.T) {
	for _, flag := range []string{"1", "yes", "on", "TRUE"} {
		state := t.TempDir()
		rpc := &memorySearchRPC{}
		l := &LifecycleService{
			OpenClawDir:  state,
			CustomersDir: filepath.Join(state, "customers"),
			AgentsDir:    filepath.Join(state, "agents"),
			Isolated:     true,
			BuilderSlug:  "alice",
			LookupEnv: func(name string) string {
				return map[string]string{"OPENAI_EMBEDDINGS_ENABLED": flag}[name]
			},
			Log:         func(string) {},
			RPC:         rpc,
			ConfigCache: &ConfigCache{},
		}
		owner, member, token := "oooooooooooooooooooooooooo", "pppppppppppppppppppppppppp", "tok-alpha"
		snap := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: &owner, CoachToken: "tok-coach",
			ProjectAgents: []BrokerProjectAgent{{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}}}
		if err := l.applyUserMountConfigPatch(t.Context(), snap); err != nil {
			t.Fatal(err)
		}
		entries := asMap(asMap(asMap(rpc.patch)["agents"])["entries"])
		for _, id := range []string{"octogee-alice-coach", "octogee-alice-proj-alpha-coach"} {
			if asMap(asMap(entries[id])["memory"])["search"] == nil {
				t.Errorf("OPENAI_EMBEDDINGS_ENABLED=%s: %s has no memory search", flag, id)
			}
		}
	}
}

func TestDuplicateProjectAgentsBindOnce(t *testing.T) {
	member, token := "pppppppppppppppppppppppppp", "tok-alpha"
	agent := BrokerProjectAgent{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}
	bindings := BuildUserBindings("alice", nil, []BrokerProjectAgent{agent, agent})
	count := 0
	for _, binding := range bindings {
		if asMap(binding["match"])["accountId"] == "alice-proj-alpha" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("project account bindings = %d, want 1: %v", count, bindings)
	}
}
