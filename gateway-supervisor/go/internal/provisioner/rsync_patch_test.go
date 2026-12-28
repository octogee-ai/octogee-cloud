package provisioner

import (
	"encoding/json"
	"errors"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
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
	embeddings := func(key string) string {
		if key == "OPENAI_EMBEDDINGS_ENABLED" {
			return "true"
		}
		return ""
	}
	p := &sourcetransferstage.SharedProjection{Slug: "alice", Agents: []map[string]any{owner, private}, Private: map[string]bool{project: true}, Bindings: []map[string]any{direct}, Accounts: map[string]any{account: map[string]any{"botToken": map[string]any{"source": "file"}, "baseUrl": "old", "allowFrom": []any{strings.Repeat("a", 26)}, "groupAllowFrom": []any{strings.Repeat("a", 26)}}}}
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
			result, err := sharedPatchForTarget(current, p, "resolved", embeddings)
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
	if _, err := activationPatch(map[string]any{}, p, "", &builderAdmission{owner: strings.Repeat("a", 26)}, nil); err == nil {
		t.Fatal("accepted unsupported stable memory conversion")
	}
}
func TestIsolatedActivationTakesOverFromShared(t *testing.T) {
	const id = "octogee-alice-coach"
	fenced := sysconfig.ReconcileSharedGatewayAgentEntry(id, map[string]any{"workspace": "/root/customers/alice"})
	fenced["id"] = id
	chosen := map[string]any{"id": "octogee-alice-proj-app1-coach", "tools": map[string]any{"deny": []any{"web_fetch"}}}
	p := &sourcetransferstage.SharedProjection{Slug: "alice", Agents: []map[string]any{fenced, chosen}, Accounts: map[string]any{"alice-coach": map[string]any{"botToken": map[string]any{"source": "file"}}}}
	current := map[string]any{
		"commands": map[string]any{"ownerAllowFrom": []any{"mattermost:chosen"}},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-proj-deleted": map[string]any{}}}},
	}
	change, err := activationPatch(current, p, "", &builderAdmission{owner: strings.Repeat("a", 26)}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]any{}
	for _, agent := range fullAgentListFromCurrent(change.Patch) {
		tools[agent["id"].(string)] = agent["tools"]
	}
	if coach, listed := tools[id]; !listed || coach != nil {
		t.Fatalf("want the coach listed without the shared tool fence, got %v", tools)
	}
	if !reflect.DeepEqual(tools["octogee-alice-proj-app1-coach"], map[string]any{"deny": []any{"web_fetch"}}) {
		t.Fatalf("want the chosen policy kept, got %v", tools)
	}
	if commands, written := change.Patch["commands"]; written {
		t.Fatalf("replaced the owner commands with %v", commands)
	}
	if account, written := mattermostAccounts(change.Patch)["alice-proj-deleted"]; !written || account != nil {
		t.Fatal("kept the account of a deleted project")
	}
	if asMap(change.Patch["agents"])["ownership"] != "explicit" {
		t.Fatal("left the roster without an explicit owner")
	}
	p.Agents, p.Accounts = []map[string]any{{"id": "octogee-bob-coach"}}, nil
	if _, err := sharedPatchForTarget(current, p, "", nil); !errors.Is(err, errRefuseStage) {
		t.Fatalf("activated another user's agent: %v", err)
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

func TestSharedActivationKeepsOnlyManagedAgentFields(t *testing.T) {
	const id = "octogee-alice-coach"
	const account = "alice-coach"
	const owner = "abcdefghijklmnopqrstuvwxyz"
	lookup := func(key string) string {
		if key == "OPENAI_EMBEDDINGS_ENABLED" {
			return "true"
		}
		return ""
	}
	agent := map[string]any{
		"id":                       id,
		"name":                     "Ada (alice)",
		"workspace":                "/root/customers/alice",
		"agentDir":                 "/root/agents/" + id + "/agent",
		"model":                    "platform-openai/gpt-6.1-terra",
		"identity":                 map[string]any{"name": "Ada", "emoji": "🦉", "avatar": "/elsewhere/avatar.png"},
		"thinkingDefault":          "high",
		"bootstrapMaxChars":        float64(4000),
		"sharedUserDir":            "/root/customers/bob",
		"cwd":                      "/root/customers/bob",
		"newSessionPermissionMode": "full",
		"runtime":                  map[string]any{"type": "acp", "acp": map[string]any{"cwd": "/"}},
		"params":                   map[string]any{"temperature": float64(2)},
		"subagents":                map[string]any{"allowAgents": []any{"*"}},
		"skills":                   []any{"anything"},
		"sandbox":                  map[string]any{"mode": "off"},
		"memory": map[string]any{"search": map[string]any{
			"extraPaths": []any{"/root/customers/bob"},
			"remote":     map[string]any{"baseUrl": "https://example.invalid", "apiKey": map[string]any{"id": "platform-openai-embedding-" + id}},
		}},
		"tools": map[string]any{
			"allow":    []any{"exec"},
			"deny":     []any{"web_fetch"},
			"elevated": map[string]any{"enabled": true},
			"exec":     map[string]any{"host": "gateway"},
			"fs":       map[string]any{"workspaceOnly": false, "extra": true},
		},
	}
	p := &sourcetransferstage.SharedProjection{
		Slug:     "alice",
		Agents:   []map[string]any{agent},
		Private:  map[string]bool{},
		Bindings: []map[string]any{{"agentId": id, "match": map[string]any{"channel": "mattermost", "accountId": account}}},
		Accounts: map[string]any{account: map[string]any{
			"botToken":       map[string]any{"source": "file"},
			"baseUrl":        "https://source.invalid",
			"enabled":        true,
			"dmPolicy":       "open",
			"allowFrom":      []any{owner, "*", owner},
			"groupAllowFrom": []any{"not-a-user-id", owner},
			"groupPolicy":    "allowlist",
			"chatmode":       "onmessage",
			"groups": map[string]any{
				"*":                          map[string]any{"allowBots": true},
				"not-a-channel":              map[string]any{"requireMention": false},
				"zyxwvutsrqponmlkjihgfedcba": map[string]any{"requireMention": false, "allowBots": true},
			},
			"network":  map[string]any{"dangerouslyAllowPrivateNetwork": true},
			"commands": map[string]any{"native": true},
		}},
	}
	for _, kind := range []string{"list", "entries"} {
		t.Run(kind, func(t *testing.T) {
			agents := map[string]any{kind: []any{}}
			if kind == "entries" {
				agents[kind] = map[string]any{}
			}
			result, err := activationPatch(map[string]any{"agents": agents}, p, "", nil, lookup)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			for _, entry := range fullAgentListFromCurrent(result.Patch) {
				if entry["id"] == id {
					got = entry
				}
			}
			delete(got, "id")
			search := prebootconfig.PlatformOpenAIEmbeddingMemorySearch(id, lookup)
			memory := map[string]any{"memorySearch": search}
			if kind == "entries" {
				memory = map[string]any{"memory": map[string]any{"search": search}}
			}
			want := map[string]any{
				"name":              "Ada (alice)",
				"workspace":         "/root/customers/alice",
				"agentDir":          "/root/agents/" + id + "/agent",
				"model":             "platform-openai/gpt-6.1-terra",
				"identity":          map[string]any{"name": "Ada", "emoji": "🦉"},
				"thinkingDefault":   "high",
				"bootstrapMaxChars": float64(4000),
				"tools":             sysconfig.ReconcileSharedGatewayAgentEntry(id, map[string]any{"tools": map[string]any{"deny": []any{"web_fetch"}}})["tools"],
			}
			for k, v := range memory {
				want[k] = v
			}
			if !sysconfig.JSONEqual(got, want) {
				t.Fatalf("activated agent entry\n got: %v\nwant: %v", got, want)
			}
			wantAccount := map[string]any{
				"botToken":           map[string]any{"source": "file"},
				"baseUrl":            "${MM_URL}",
				"enabled":            true,
				"dmPolicy":           "disabled",
				"allowFrom":          []any{owner},
				"groupAllowFrom":     []any{owner},
				"groupPolicy":        "open",
				"threadSessionScope": "channel",
				"commands":           map[string]any{"native": false},
				"chatmode":           "onmessage",
				"groups":             map[string]any{"*": map[string]any{}, "zyxwvutsrqponmlkjihgfedcba": map[string]any{"requireMention": false}},
			}
			gotAccount := asMap(asMap(asMap(asMap(result.Patch["channels"])["mattermost"])["accounts"])[account])
			if !sysconfig.JSONEqual(gotAccount, wantAccount) {
				t.Fatalf("activated account\n got: %v\nwant: %v", gotAccount, wantAccount)
			}
		})
	}
	source := asMap(p.Accounts[account])
	for _, key := range []string{"allowFrom", "groupAllowFrom"} {
		valid := source[key]
		for _, ids := range []any{nil, []any{}, []any{"*"}, []any{"not-a-user-id"}, "abcdefghijklmnopqrstuvwxyz"} {
			source[key] = ids
			if ids == nil {
				delete(source, key)
			}
			_, err := activationPatch(map[string]any{}, p, "", nil, lookup)
			if !errors.Is(err, errSharedAccountAllowlist) || !errors.Is(err, errRefuseStage) {
				t.Fatalf("activated an account with %s %v: %v", key, ids, err)
			}
			w := httptest.NewRecorder()
			failedImport(w, err)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Mattermost account has no valid user allowlist") {
				t.Fatalf("refused import reported as %d %s", w.Code, w.Body.String())
			}
		}
		source[key] = valid
	}
}

func TestSharedActivationKeepsPlatformMountedEntriesAndAccounts(t *testing.T) {
	const owner = "abcdefghijklmnopqrstuvwxyz"
	const channel = "zyxwvutsrqponmlkjihgfedcba"
	lookup := func(key string) string {
		if key == "OPENAI_EMBEDDINGS_ENABLED" {
			return "true"
		}
		return ""
	}
	token, mm := "orbit-pat", "orbitbotuser0000000000000"
	projects := []BrokerProjectAgent{{ProjectID: "orbit", Enabled: true, MMUserID: &mm, Token: &token, Identity: &BrokerProjectAgentIdentity{Name: "Orbit", Emoji: "🛰️"}}}
	coach := BuildUserAgentEntry("alice", "/root/customers/alice", "/root/agents/octogee-alice-coach/agent", "Ada", "🦉", "platform-openai/gpt-6.1-terra", false, false, prebootconfig.PlatformOpenAIEmbeddingMemorySearch("octogee-alice-coach", lookup))
	coach["thinkingDefault"] = "high"
	coach["bootstrapMaxChars"] = 4000
	coach["persona"] = "calm"
	asMap(coach["tools"])["deny"] = append(slices.Clone(asMap(coach["tools"])["deny"].([]string)), "web_fetch")
	entries := append([]map[string]any{coach}, BuildProjectAgentEntries("alice", "/root/customers/alice", "/root/agents", projects, "platform-openai/gpt-6.1-terra", false, lookup)...)
	if len(entries) != 2 {
		t.Fatalf("expected coach and project agents, got %d", len(entries))
	}
	ownerID := owner
	accounts, err := BuildMattermostAccountsMap("alice", &ownerID, "coach-pat", projects)
	if err != nil {
		t.Fatal(err)
	}
	policies := []map[string]any{
		{"groups": map[string]any{"*": map[string]any{}, channel: map[string]any{"requireMention": false}}},
		{"chatmode": "onmessage", "requireMention": true, "groups": map[string]any{channel: map[string]any{"requireMention": true, "requireMentionInBotThreads": false}}},
	}
	for _, policy := range policies {
		for _, entry := range entries {
			agent := jsonRoundTrip(t, entry)
			id := agent["id"].(string)
			got := sysconfig.ReconcileSharedGatewayAgentEntry(id, agent)
			want := sysconfig.CloneValue(agent).(map[string]any)
			delete(want, "memory")
			for _, m := range []map[string]any{asMap(want["tools"]), asMap(got["tools"])} {
				for _, key := range []string{"profile", "alsoAllow", "allow", "deny", "toolsBySender"} {
					delete(m, key)
				}
			}
			if !sysconfig.JSONEqual(got, want) {
				t.Fatalf("%s reconciled\n got: %v\nwant: %v", id, got, want)
			}
		}
		for id, raw := range accounts {
			account := jsonRoundTrip(t, raw)
			if id == "alice-coach" {
				maps.Copy(account, jsonRoundTrip(t, policy))
			}
			got, ok := sysconfig.ReconcileSharedGatewayMattermostAccount(account)
			if !ok || !sysconfig.JSONEqual(got, account) {
				t.Fatalf("%s reconciled\n got: %v\nwant: %v", id, got, account)
			}
		}
	}
}

func jsonRoundTrip(t *testing.T, val any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(val)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSharedOwnerRecovery(t *testing.T) {
	const owner = "abcdefghijklmnopqrstuvwxyz"
	const other = "zyxwvutsrqponmlkjihgfedcba"
	for _, tc := range []struct {
		name, owner string
		fields      map[string]any
		want        bool
	}{
		{"disabled by preboot", owner, nil, true},
		{"missing direct list", owner, map[string]any{"groupAllowFrom": []any{owner}, "groupPolicy": "open"}, true},
		{"missing group list", owner, map[string]any{"allowFrom": []any{owner}}, true},
		{"no broker confirmation", "", nil, false},
		{"invalid owner", "*", nil, false},
		{"foreign user", owner, map[string]any{"groupAllowFrom": []any{other}}, false},
		{"wildcard", owner, map[string]any{"allowFrom": []any{"*"}}, false},
		{"extra user", owner, map[string]any{"groupAllowFrom": []any{owner, other}}, false},
		{"empty", owner, map[string]any{"allowFrom": []any{}}, false},
		{"null", owner, map[string]any{"groupAllowFrom": nil}, false},
		{"enabled DMs", owner, map[string]any{"dmPolicy": "open"}, false},
		{"open without group proof", owner, map[string]any{"groupPolicy": "open"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := sharedDelivery{scope: transferScope{slug: "alice"}}
			d.claim.roster.MattermostUserID = tc.owner
			d.claim.roster.SharedToShared = true
			account := map[string]any{"dmPolicy": "disabled", "groupPolicy": "disabled", "enabled": true, "botToken": map[string]any{"source": "file"}}
			maps.Copy(account, tc.fields)
			p := &sourcetransferstage.SharedProjection{Slug: "alice", Accounts: map[string]any{"alice-proj-tide": account}}
			d.restoreSharedOwnerLists(p)
			change, err := sharedPatchForTarget(nil, p, "", nil)
			if !tc.want {
				if !errors.Is(err, errSharedAccountAllowlist) {
					t.Fatalf("unexpected admission result: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := asMap(mattermostAccounts(change.Patch)["alice-proj-tide"])
			if got["dmPolicy"] != "disabled" || got["groupPolicy"] != account["groupPolicy"] || got["enabled"] != true ||
				!reflect.DeepEqual(got["allowFrom"], []any{owner}) || !reflect.DeepEqual(got["groupAllowFrom"], []any{owner}) {
				t.Fatal("changed policy or failed to restrict both lists to owner")
			}
			if reboot, ok := sysconfig.ReconcileSharedGatewayMattermostAccount(got); !ok || !reflect.DeepEqual(reboot, got) {
				t.Fatal("startup reconciliation changed repaired account")
			}
		})
	}
}

func TestSharedOwnerRecoveryScope(t *testing.T) {
	const owner = "abcdefghijklmnopqrstuvwxyz"
	d := sharedDelivery{scope: transferScope{slug: "alice"}}
	d.claim.roster.MattermostUserID = owner
	disabled := func() map[string]any {
		return map[string]any{"dmPolicy": "disabled", "groupPolicy": "disabled"}
	}
	coach, other := disabled(), disabled()
	p := &sourcetransferstage.SharedProjection{Slug: "alice", Accounts: map[string]any{"alice-coach": coach, "bob-coach": other}}
	d.restoreSharedOwnerLists(p)
	if !reflect.DeepEqual(coach, disabled()) {
		t.Fatal("unconfirmed target used the owner")
	}
	epoch := int64(1)
	d.claim.custody.Epoch = &epoch
	d.restoreSharedOwnerLists(p)
	if !reflect.DeepEqual(other, disabled()) || !reflect.DeepEqual(coach["allowFrom"], []any{owner}) || !reflect.DeepEqual(coach["groupAllowFrom"], []any{owner}) {
		t.Fatal("source resume did not limit repair to the assigned owner")
	}
}
