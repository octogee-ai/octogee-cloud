package provisioner

import (
	"os"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

func TestMountWithoutAValidOwnerWritesNothing(t *testing.T) {
	empty, malformed := "", "not-a-chat-user-id"
	for name, owner := range map[string]*string{"missing": nil, "empty": &empty, "malformed": &malformed} {
		l, rpc := isolatedMount(t, emptyRoster(), nil)
		token, member := "tok-alpha", "pppppppppppppppppppppppppp"
		snap := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: owner, CoachToken: "tok-coach",
			ProjectAgents: []BrokerProjectAgent{{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}}}
		if err := l.applyUserMountConfigPatch(t.Context(), snap); err == nil {
			t.Fatalf("%s owner: the mount must fail", name)
		}
		if _, err := os.Stat(mmsecrets.SecretsPath(l.OpenClawDir)); !os.IsNotExist(err) {
			t.Errorf("%s owner: chat secrets were written before the owner was validated: %v", name, err)
		}
		if _, err := os.Stat(l.AgentsDir); !os.IsNotExist(err) {
			t.Errorf("%s owner: agent directories were created before the owner was validated: %v", name, err)
		}
		if rpc.patch != nil || len(rpc.created) != 0 {
			t.Errorf("%s owner: the config was patched", name)
		}
		if rpc.reloads != 0 {
			t.Errorf("%s owner: the gateway was told to reload its secrets %d times", name, rpc.reloads)
		}
	}
}
