package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

type ownerCheckRPC struct {
	GatewayRPCClient
	patched bool
}

func (r *ownerCheckRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"entries": map[string]any{}}}, Hash: "base"}, nil
}

func (r *ownerCheckRPC) ConfigPatch(context.Context, any, string, []string) (ConfigPatchResult, error) {
	r.patched = true
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func TestMountWithoutAValidOwnerWritesNothing(t *testing.T) {
	empty, malformed := "", "not-a-chat-user-id"
	for name, owner := range map[string]*string{"missing": nil, "empty": &empty, "malformed": &malformed} {
		state := t.TempDir()
		rpc := &ownerCheckRPC{}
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
		token, member := "tok-alpha", "pppppppppppppppppppppppppp"
		snap := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: owner, CoachToken: "tok-coach",
			ProjectAgents: []BrokerProjectAgent{{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}}}
		if err := l.applyUserMountConfigPatch(t.Context(), snap); err == nil {
			t.Fatalf("%s owner: the mount must fail", name)
		}
		if _, err := os.Stat(mmsecrets.SecretsPath(state)); !os.IsNotExist(err) {
			t.Errorf("%s owner: chat secrets were written before the owner was validated: %v", name, err)
		}
		if _, err := os.Stat(l.AgentsDir); !os.IsNotExist(err) {
			t.Errorf("%s owner: agent directories were created before the owner was validated: %v", name, err)
		}
		if rpc.patched {
			t.Errorf("%s owner: the config was patched", name)
		}
	}
}
