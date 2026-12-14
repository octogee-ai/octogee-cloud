package provisioner

import (
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func toolList(t *testing.T, tools map[string]any, key string) []string {
	t.Helper()
	switch v := tools[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				t.Fatalf("%s holds a non-string entry: %v", key, v)
			}
			out = append(out, s)
		}
		return out
	}
	t.Fatalf("%s is not a tool list: %v", key, tools[key])
	return nil
}

func TestSharedMountAgentsCarryThePlatformToolPolicy(t *testing.T) {
	member, token := "pppppppppppppppppppppppppp", "tok-alpha"
	coach := BuildUserAgentEntry("alice", "/oc/customers/alice", "/oc/agents/octogee-alice-coach/agent", "Octo", "🐙", "model", false, false, nil)
	projects := BuildProjectAgentEntries("alice", "/oc/customers/alice", "/oc/agents",
		[]BrokerProjectAgent{{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}}, "model", false, func(string) string { return "" })
	if len(projects) != 1 {
		t.Fatalf("project entries = %v", projects)
	}

	coachTools := asMap(coach["tools"])
	if got := toolList(t, coachTools, "alsoAllow"); !slices.Equal(got, sysconfig.UserWorkflowTools()) {
		t.Errorf("coach alsoAllow = %v, want the platform workflow tools %v", got, sysconfig.UserWorkflowTools())
	}
	if got := toolList(t, coachTools, "deny"); !slices.Equal(got, sysconfig.UserCodeDeniedTools()) {
		t.Errorf("coach deny = %v, want %v", got, sysconfig.UserCodeDeniedTools())
	}

	projectTools := asMap(projects[0]["tools"])
	if got := toolList(t, projectTools, "alsoAllow"); !slices.Equal(got, sysconfig.ProjectAgentAllowedTools()) {
		t.Errorf("project agent alsoAllow = %v, want %v", got, sysconfig.ProjectAgentAllowedTools())
	}
	if got := toolList(t, projectTools, "deny"); !slices.Equal(got, sysconfig.ProjectAgentDeniedTools()) {
		t.Errorf("project agent deny = %v, want %v", got, sysconfig.ProjectAgentDeniedTools())
	}
	senders := asMap(asMap(projectTools["toolsBySender"])["*"])
	if got := toolList(t, senders, "deny"); !slices.Equal(got, sysconfig.ProductivityToolNames()) {
		t.Errorf("project agent toolsBySender deny = %v, want %v", got, sysconfig.ProductivityToolNames())
	}
}
