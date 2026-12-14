package provisioner

import (
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"reflect"
	"slices"
	"testing"
)

func TestSharedActivationRoster(t *testing.T) {
	const id = "octogee-alice-coach"
	const account = "alice-coach"
	const project = "octogee-alice-proj-app1-coach"
	const home = "/root/customers/alice/.system/project-coaches/app1"
	ref := map[string]any{"source": "exec", "provider": "gcp-secret-manager", "id": "__OPENCLAW_REDACTED__"}
	search := map[string]any{"remote": map[string]any{"apiKey": ref}}
	owner := map[string]any{"id": id, "memory": map[string]any{"search": search}, "model": "replaced", "default": true}
	private := map[string]any{"id": project, "workspace": home, "cwd": "wrong"}
	direct := map[string]any{"agentId": id, "match": map[string]any{"channel": "mattermost", "accountId": account}}
	peer := map[string]any{"agentId": id, "match": map[string]any{"channel": "mattermost", "accountId": account, "peer": map[string]any{"kind": "channel", "id": "prev"}}}
	p := &sourcetransferstage.SharedProjection{Slug: "alice", Agents: []map[string]any{owner, private}, Private: map[string]bool{project: true}, Bindings: []map[string]any{direct}, Accounts: map[string]any{account: map[string]any{"botToken": map[string]any{"source": "file"}, "baseUrl": "old"}}}
	for _, kind := range []string{"list", "entries"} {
		t.Run(kind, func(t *testing.T) {
			old := map[string]any{"model": "keep", "tools": map[string]any{"profile": "minimal", "alsoAllow": []any{"old"}}}
			agents := map[string]any{"defaults": map[string]any{"cwd": "fallback"}}
			if kind == "list" {
				old["id"] = id
				agents[kind] = []any{old}
			} else {
				agents[kind] = map[string]any{id: old}
			}
			current := map[string]any{"agents": agents, "bindings": []any{direct, peer}, "channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{account: map[string]any{"baseUrl": "resolved"}}}}}
			before := sysconfig.CloneValue(current)
			result, err := sharedPatchForTarget(current, p, "resolved")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(current, before) || ref["id"] != "__OPENCLAW_REDACTED__" {
				t.Fatal("mutated original input")
			}
			if !slices.Equal(result.Routing, []string{account}) || !slices.Equal(result.RestartExisting, result.Routing) {
				t.Fatal("old peer removal not scheduled")
			}
			if len(accountRoutingChanges([]any{direct}, p.Bindings)) != 0 {
				t.Fatal("duplicate routing activation")
			}
			if asMap(asMap(asMap(asMap(result.Patch["channels"])["mattermost"])["accounts"])[account])["baseUrl"] != "resolved" {
				t.Fatal("source endpoint carried to target")
			}
			var coach, proj map[string]any
			for _, agent := range fullAgentListFromCurrent(result.Patch) {
				if agent["id"] == id {
					coach = agent
				} else if agent["id"] == project {
					proj = agent
				}
			}
			if coach["model"] != "keep" || coach["default"] != nil || proj["cwd"] != home {
				t.Fatal("wrong local settings")
			}
			tools := asMap(coach["tools"])
			if asMap(tools["fs"])["workspaceOnly"] != true {
				t.Fatal("missing shared tool policy")
			}
			bound := asMap(coach["memorySearch"])
			if kind == "entries" {
				bound = asMap(asMap(coach["memory"])["search"])
				for _, key := range []string{"profile", "alsoAllow"} {
					if val, ok := tools[key]; !ok || val != nil {
						t.Fatal("missing tool policy removal", key)
					}
				}
			}
			if asMap(asMap(bound["remote"])["apiKey"])["id"] != "agent-embedding-token-openai-"+id {
				t.Fatal("embedding reference not rebound")
			}
		})
	}
	owner["memory"] = map[string]any{"extra": true, "search": search}
	if _, err := sharedPatchForTarget(map[string]any{}, p, ""); err == nil {
		t.Fatal("accepted unsupported stable memory conversion")
	}
}
func TestRosterKeyConversion(t *testing.T) {
	const id = "octogee-alice-coach"
	current := map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"tools": map[string]any{"allow": []any{"old"}}}}}}
	entry := map[string]any{"id": id, "tools": map[string]any{"alsoAllow": []any{"new"}}, "memorySearch": map[string]any{"enabled": true}}
	next := UserAgentRosterPatch(current, "alice", []map[string]any{entry})
	agent := asMap(asMap(next["entries"])[id])
	if val, ok := asMap(agent["tools"])["allow"]; !ok || val != nil {
		t.Fatal("allow retained")
	}
	if asMap(asMap(agent["memory"])["search"])["enabled"] != true || agent["memorySearch"] != nil {
		t.Fatal("missing keyed memory search")
	}
}
