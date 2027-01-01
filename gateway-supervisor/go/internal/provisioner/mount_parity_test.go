package provisioner

import "testing"

func TestMountAcceptsEveryEmbeddingsFlagSpelling(t *testing.T) {
	member, token := "pppppppppppppppppppppppppp", "tok-alpha"
	project := BrokerProjectAgent{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}
	withAndWithoutACoachChannel(t, func(t *testing.T, channels []ChannelBinding) {
		for _, flag := range []string{"1", "yes", "on", "TRUE"} {
			patch := isolatedMountPatchIn(t, channels, emptyRoster(), map[string]string{"OPENAI_EMBEDDINGS_ENABLED": flag}, project)
			entries := asMap(asMap(patch["agents"])["entries"])
			for _, id := range []string{"octogee-alice-coach", "octogee-alice-proj-alpha-coach"} {
				if asMap(asMap(entries[id])["memory"])["search"] == nil {
					t.Errorf("OPENAI_EMBEDDINGS_ENABLED=%s: %s has no memory search", flag, id)
				}
			}
		}
	})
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
